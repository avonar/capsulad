package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/presentations"
	"capsulad/internal/presets"
	"capsulad/internal/routing"
	"capsulad/internal/settings"
)

const (
	pacingRing    = "light.ring.main"
	pacingSegment = "display.segment.front"
)

// recordingBackend records every frame the writer submits to the simulator,
// and can fail ring writes on demand.
type recordingBackend struct {
	*backend.Simulator
	mu       sync.Mutex
	rings    []backend.RingFrame
	segments []backend.SegmentFrame
	failRing int
}

type recordingRing struct {
	backend.RingDevice
	b *recordingBackend
}

func (r recordingRing) WriteRing(f backend.RingFrame) error {
	r.b.mu.Lock()
	if r.b.failRing > 0 {
		r.b.failRing--
		r.b.mu.Unlock()
		return errors.New("injected ring failure")
	}
	r.b.rings = append(r.b.rings, backend.RingFrame{Pixels: slices.Clone(f.Pixels), Brightness: f.Brightness})
	r.b.mu.Unlock()
	return r.RingDevice.WriteRing(f)
}

type recordingSegment struct {
	backend.SegmentDevice
	b *recordingBackend
}

func (s recordingSegment) WriteSegment(f backend.SegmentFrame) error {
	s.b.mu.Lock()
	f.Cells = slices.Clone(f.Cells)
	s.b.segments = append(s.b.segments, f)
	s.b.mu.Unlock()
	return s.SegmentDevice.WriteSegment(f)
}

func (b *recordingBackend) Ring() backend.RingDevice { return recordingRing{b.Simulator.Ring(), b} }
func (b *recordingBackend) Segment() backend.SegmentDevice {
	return recordingSegment{b.Simulator.Segment(), b}
}

func (b *recordingBackend) ringWrites() []backend.RingFrame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.rings)
}

func (b *recordingBackend) segmentWrites() []backend.SegmentFrame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.segments)
}

// pacingDaemon wires exactly what the writer reads: resources, routing with
// its change callback, presentations with their update callback, a settings
// store for brightness, and a recording simulator.
func pacingDaemon(t *testing.T, clock *ids.Clock) (*Daemon, *recordingBackend, context.CancelFunc) {
	t.Helper()
	logs, err := logbus.New(clock, 1000, "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := settings.OpenUser(filepath.Join(t.TempDir(), "settings.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rec := &recordingBackend{Simulator: backend.NewSimulator(backend.SimulatorOptions{})}
	d := &Daemon{
		ctx: ctx, clock: clock, logs: logs, user: store, dev: rec, live: newLiveness(),
		lastSel: map[string]string{},
		resources: map[string]*frameworkv1.ResourceInfo{
			pacingRing:    {ResourceId: pacingRing, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
			pacingSegment: {ResourceId: pacingSegment, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY},
		},
	}
	d.pres = presentations.NewManager(clock, logs, func(resourceID string) {
		d.router.Recompute(resourceID, "presentation changed")
	})
	d.pres.OnUpdate(func(string) { d.output.kick() })
	d.router = routing.New(clock, logs, d.pres)
	d.router.SetOnChange(d.applyRouting)
	d.router.SetResourceClass(pacingRing, "ring")
	d.router.SetResourceClass(pacingSegment, "display")
	return d, rec, cancel
}

func captureWith(t *testing.T, d *Daemon, resourceID string, kind presentations.Kind, c presentations.Content) *presentations.Presentation {
	t.Helper()
	p := d.pres.Open(resourceID, "test.pacing", "pacing-run", kind)
	if err := d.pres.Update(p, c); err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Acquire(resourceID, p.AppID, p.RunID, p.ID, routing.TouchNone); err != nil {
		t.Fatal(err)
	}
	return p
}

func fillRGB(c backend.RGB, n int) []backend.RGB {
	out := make([]backend.RGB, n)
	for i := range out {
		out[i] = c
	}
	return out
}

func lastRing(t *testing.T, rec *recordingBackend) backend.RingFrame {
	t.Helper()
	writes := rec.ringWrites()
	if len(writes) == 0 {
		t.Fatal("no ring write")
	}
	return writes[len(writes)-1]
}

// A scripted sequence driven step by step on a manual clock writes exactly
// the frames the writer always wrote: the render of the selected presentation
// at the current time with the current brightness, an explicit blank with no
// selection, and nothing when nothing changed. The plan says when the result
// can next change by itself.
func TestOutputStepWritesScriptedFrames(t *testing.T) {
	clock := ids.NewManualClock()
	clock.Set(10_000_000_000)
	d, rec, _ := pacingDaemon(t, clock)
	st := &outputState{last: map[string]*lastWrite{}}
	step := func() outputPlan { return d.outputStep(st, time.Now()) }
	blankRing := make([]backend.RGB, rec.Simulator.Ring().Caps().PixelCount)

	// No selection: explicit blank frames on both resources, then silence.
	if plan := step(); plan != (outputPlan{}) {
		t.Fatalf("idle plan = %+v", plan)
	}
	if got := lastRing(t, rec); !slices.Equal(got.Pixels, blankRing) || got.Brightness != 0.8 {
		t.Fatalf("unowned ring = %+v", got)
	}
	if segs := rec.segmentWrites(); len(segs) != 1 || !slices.Equal(segs[0].Cells, []uint16{0, 0, 0, 0}) || segs[0].Colon {
		t.Fatalf("unowned segment = %+v", segs)
	}
	step()
	if n := len(rec.ringWrites()); n != 1 {
		t.Fatalf("unchanged blank rewritten: %d ring writes", n)
	}

	// A static frame is written once and plans no wake.
	pixels := fillRGB(backend.RGB{R: 120, G: 40}, len(blankRing))
	ring := captureWith(t, d, pacingRing, presentations.Ring, presentations.RingFrame(pixels))
	if plan := step(); plan != (outputPlan{}) {
		t.Fatalf("static plan = %+v", plan)
	}
	if got := lastRing(t, rec); !slices.Equal(got.Pixels, pixels) {
		t.Fatalf("static ring = %+v", got)
	}

	// Brightness is part of the write identity for static content.
	if err := d.writeUserSettings([]string{"display_brightness"}, func(v *settings.UserSettings) {
		v.DisplayBrightness[pacingRing] = 0.25
	}); err != nil {
		t.Fatal(err)
	}
	step()
	if got := lastRing(t, rec); !slices.Equal(got.Pixels, pixels) || got.Brightness != 0.25 {
		t.Fatalf("dimmed ring = %+v", got)
	}

	// An effect is sampled at the clock, plans continuous frames, and each
	// sample is exactly the effect's frame at its own elapsed time.
	params := presets.Params{"period_s": 2.0}
	if err := d.pres.Update(ring, presentations.RingEffect("system.ring.breathe", params)); err != nil {
		t.Fatal(err)
	}
	start := clock.NowNS()
	for _, at := range []uint64{0, 16_600_000, 49_800_000, 500_000_000, 1_250_000_000} {
		clock.Set(start + at)
		if plan := step(); !plan.continuous || plan.nextNS != 0 {
			t.Fatalf("effect plan = %+v", plan)
		}
		want, err := presets.RingFrame("system.ring.breathe", params, len(blankRing), float64(at)/1e9)
		if err != nil {
			t.Fatal(err)
		}
		if got := lastRing(t, rec); !slices.Equal(got.Pixels, want) || got.Brightness != 0.25 {
			t.Fatalf("breathe at %d = %+v, want %v", at, got, want)
		}
	}

	// A segment frame on top; ring unaffected.
	cells := []uint16{0x3f, 0x06, 0x5b, 0x4f}
	segment := captureWith(t, d, pacingSegment, presentations.Segment, presentations.SegmentFrame(cells, true))
	step()
	if segs := rec.segmentWrites(); !slices.Equal(segs[len(segs)-1].Cells, cells) || !segs[len(segs)-1].Colon {
		t.Fatalf("segment = %+v", segs[len(segs)-1])
	}

	// Release: both resources return to an explicit blank before the writer
	// may sleep, and the plan has nothing left to wake for.
	d.pres.Close(ring)
	d.pres.Close(segment)
	if plan := step(); plan != (outputPlan{}) {
		t.Fatalf("released plan = %+v", plan)
	}
	if got := lastRing(t, rec); !slices.Equal(got.Pixels, blankRing) || got.Brightness != 0.25 {
		t.Fatalf("released ring = %+v", got)
	}
	if segs := rec.segmentWrites(); !slices.Equal(segs[len(segs)-1].Cells, []uint16{0, 0, 0, 0}) || segs[len(segs)-1].Colon {
		t.Fatalf("released segment = %+v", segs[len(segs)-1])
	}
}

// Rendering is a function of the effect's elapsed time, never of how many
// steps ran: switching between the 16.6 ms stock-volume cadence, the 33 ms
// frame cadence and an idle second does not move an effect's phase.
func TestOutputRateSwitchKeepsEffectPhase(t *testing.T) {
	clock := ids.NewManualClock()
	clock.Set(1_000_000_000)
	d, rec, _ := pacingDaemon(t, clock)
	st := &outputState{last: map[string]*lastWrite{}}
	pixels := rec.Simulator.Ring().Caps().PixelCount
	captureWith(t, d, pacingRing, presentations.Ring, presentations.RingEffect("system.ring.breathe", nil))
	start := clock.NowNS()
	at := uint64(0)
	for _, gap := range []time.Duration{16600 * time.Microsecond, 16600 * time.Microsecond, 33 * time.Millisecond, time.Second, 16600 * time.Microsecond, 33 * time.Millisecond} {
		at += uint64(gap)
		clock.Set(start + at)
		d.outputStep(st, time.Now())
		want, _ := presets.RingFrame("system.ring.breathe", nil, pixels, float64(at)/1e9)
		if got := lastRing(t, rec); !slices.Equal(got.Pixels, want) {
			t.Fatalf("after gap %v: %v, want %v", gap, got.Pixels, want)
		}
	}

	// The pacing itself: a stock-volume plan steps at 16.6 ms, continuous
	// content at 33 ms on the same grid without bunching, static content
	// sleeps to the beat, and a failed write retries at the frame interval.
	d.stockVolume = &stockVolumeAnimation{}
	now := time.Now()
	if got := d.outputDelay(st, outputPlan{stockVolume: true}, now); got != outputStockVolumeInterval {
		t.Fatalf("stock volume delay = %v", got)
	}
	if got := d.outputDelay(st, outputPlan{continuous: true}, now.Add(5*time.Millisecond)); got != outputStockVolumeInterval {
		// The pending 16.6 ms grid point (11.6 ms away) is kept, then
		// floored at the platform's minimum interval.
		t.Fatalf("continuous delay after switch = %v", got)
	}
	if got := d.outputDelay(st, outputPlan{}, now); got != outputBeat {
		t.Fatalf("static delay = %v", got)
	}
	if !st.frameAt.IsZero() {
		t.Fatal("frame grid survived static content")
	}
	if got := d.outputDelay(st, outputPlan{retry: true}, now); got != outputFrameInterval {
		t.Fatalf("retry delay = %v", got)
	}
	d.stockVolume = nil
	if got := d.outputDelay(st, outputPlan{continuous: true}, now); got != outputFrameInterval {
		t.Fatalf("continuous delay = %v", got)
	}
}

// startPacedLoop runs the real writer loop.
func startPacedLoop(t *testing.T, d *Daemon) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.outputLoop()
	}()
	t.Cleanup(func() {
		d.cancel()
		<-done
	})
}

func waitUntil(t *testing.T, within time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %v: %s", within, what)
		}
		time.Sleep(time.Millisecond)
	}
}

// The real loop sleeps while output is static, wakes within a frame of a state
// change rather than at the beat, keeps sampling an animation at its frame
// rate, and writes the explicit blank on release before sleeping again.
func TestOutputLoopSleepsWhileStaticAndWakesOnChange(t *testing.T) {
	d, rec, cancel := pacingDaemon(t, ids.NewClock())
	d.cancel = cancel
	startPacedLoop(t, d)
	blank := make([]backend.RGB, rec.Simulator.Ring().Caps().PixelCount)
	waitUntil(t, time.Second, "initial blank", func() bool { return len(rec.ringWrites()) == 1 })

	// Static: no steps at all while nothing can change (the beat is 1 s).
	steps := d.output.steps.Load()
	time.Sleep(300 * time.Millisecond)
	if n := d.output.steps.Load() - steps; n != 0 {
		t.Fatalf("static output stepped %d times in 300 ms", n)
	}

	// A content change wakes the writer well inside the beat.
	pixels := fillRGB(backend.RGB{B: 90}, len(blank))
	ring := captureWith(t, d, pacingRing, presentations.Ring, presentations.RingFrame(pixels))
	waitUntil(t, 250*time.Millisecond, "captured frame", func() bool {
		w := rec.ringWrites()
		return slices.Equal(w[len(w)-1].Pixels, pixels)
	})
	pixels2 := fillRGB(backend.RGB{G: 70}, len(blank))
	if err := d.pres.Update(ring, presentations.RingFrame(pixels2)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 250*time.Millisecond, "updated frame", func() bool {
		w := rec.ringWrites()
		return slices.Equal(w[len(w)-1].Pixels, pixels2)
	})
	// A brightness change made only in the settings store wakes it too.
	if err := d.writeUserSettings([]string{"display_brightness"}, func(v *settings.UserSettings) {
		v.DisplayBrightness[pacingRing] = 0.5
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 250*time.Millisecond, "brightness", func() bool {
		w := rec.ringWrites()
		return w[len(w)-1].Brightness == 0.5
	})

	// An animation is sampled continuously: about 30 steps a second.
	if err := d.pres.Update(ring, presentations.RingEffect("system.ring.breathe", presets.Params{"period_s": 0.5})); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	steps = d.output.steps.Load()
	time.Sleep(300 * time.Millisecond)
	if n := d.output.steps.Load() - steps; n < 5 || n > 11 {
		t.Fatalf("animation stepped %d times in 300 ms, want about 9", n)
	}

	// Release returns the explicit blank, then the writer goes quiet again.
	d.pres.Close(ring)
	waitUntil(t, 250*time.Millisecond, "blank after release", func() bool {
		w := rec.ringWrites()
		return slices.Equal(w[len(w)-1].Pixels, blank)
	})
	time.Sleep(50 * time.Millisecond)
	steps, writes := d.output.steps.Load(), len(rec.ringWrites())
	time.Sleep(300 * time.Millisecond)
	if n := d.output.steps.Load() - steps; n != 0 {
		t.Fatalf("released output stepped %d times in 300 ms", n)
	}
	if w := rec.ringWrites(); len(w) != writes || !slices.Equal(w[len(w)-1].Pixels, blank) {
		t.Fatalf("last written frame is not the blank: %+v", w[len(w)-1])
	}
}

// A failed write is retried at the frame interval without any further event,
// so the last frame written before the writer sleeps is the correct one.
func TestOutputLoopRetriesFailedWrite(t *testing.T) {
	d, rec, cancel := pacingDaemon(t, ids.NewClock())
	d.cancel = cancel
	rec.mu.Lock()
	rec.failRing = 3
	rec.mu.Unlock()
	startPacedLoop(t, d)
	waitUntil(t, 500*time.Millisecond, "blank after failed writes", func() bool { return len(rec.ringWrites()) == 1 })
}

// The hardware watchdog feeds only while the writer beats the liveness gauge.
// A fully idle writer — a static frame, or no presentation at all — must keep
// beating at a quarter of the armed stall window.
func TestOutputLoopKeepsLivenessBeatWhenIdle(t *testing.T) {
	for _, withFrame := range []bool{false, true} {
		d, rec, cancel := pacingDaemon(t, ids.NewClock())
		d.cancel = cancel
		const window = 400 * time.Millisecond
		d.wd = &watchdogSupervisor{window: window}
		if got := d.outputBeatInterval(); got != window/4 {
			t.Fatalf("beat interval = %v", got)
		}
		if withFrame {
			captureWith(t, d, pacingRing, presentations.Ring, presentations.RingFrame([]backend.RGB{{R: 1}}))
		}
		startPacedLoop(t, d)
		waitUntil(t, time.Second, "first write", func() bool { return len(rec.ringWrites()) > 0 })
		steps := d.output.steps.Load()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			// The supervisor's gate: stale means it would stop feeding.
			if d.live.stale(window / 2) {
				t.Fatalf("frame=%v: liveness went stale while idle", withFrame)
			}
			time.Sleep(5 * time.Millisecond)
		}
		// About ten beats in one second, and no more: idle is not polling.
		if n := d.output.steps.Load() - steps; n < 7 || n > 12 {
			t.Fatalf("frame=%v: %d idle beats in 1 s, want about 10", withFrame, n)
		}
		if w := rec.ringWrites(); len(w) != 1 {
			t.Fatalf("frame=%v: idle beats rewrote the ring %d times", withFrame, len(w))
		}
		cancel()
	}
	// With no armed supervisor the beat is one second, inside the ceiling.
	if got := (&Daemon{}).outputBeatInterval(); got != outputBeat || outputBeat*4 > watchdogLivenessCeiling {
		t.Fatalf("default beat = %v", got)
	}
}

// Volume commits publish settings snapshots too. They must neither wake the
// idle writer nor hide a brightness change queued behind a burst of them.
func TestOutputLoopIgnoresVolumeSnapshotsButNotBrightness(t *testing.T) {
	d, rec, cancel := pacingDaemon(t, ids.NewClock())
	d.cancel = cancel
	startPacedLoop(t, d)
	waitUntil(t, time.Second, "initial blank", func() bool { return len(rec.ringWrites()) == 1 })
	time.Sleep(50 * time.Millisecond)
	steps := d.output.steps.Load()
	volumeBurst := func(n int) {
		for i := range n {
			if _, err := d.user.SetMasterVolume(float64(i%10)/10, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	volumeBurst(40)
	time.Sleep(200 * time.Millisecond)
	if n := d.output.steps.Load() - steps; n != 0 {
		t.Fatalf("volume burst stepped the idle writer %d times", n)
	}
	volumeBurst(20)
	if err := d.writeUserSettings([]string{"display_brightness"}, func(v *settings.UserSettings) {
		v.DisplayBrightness[pacingRing] = 0.3
	}); err != nil {
		t.Fatal(err)
	}
	volumeBurst(20)
	waitUntil(t, 250*time.Millisecond, "brightness behind a volume burst", func() bool {
		w := rec.ringWrites()
		return w[len(w)-1].Brightness == 0.3
	})
}
