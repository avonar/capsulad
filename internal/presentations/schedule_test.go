package presentations

import (
	"fmt"
	"slices"
	"testing"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/presets"
)

// The schedule is what lets the physical writer sleep. A frame must be the same
// at every instant before the reported change, and a reported change must be a
// real frame boundary; content that never changes on its own reports none.
func TestRenderRingScheduleMatchesRenderedFrames(t *testing.T) {
	caps := backend.RingCaps{PixelCount: 12}
	clock := ids.NewManualClock()
	m := NewManager(clock, nil, nil)

	frames := make([]map[string]any, 3)
	for i := range frames {
		colors := make([]string, 12)
		for pixel := range colors {
			colors[pixel] = fmt.Sprintf("#%02x0000", 10*(i+1))
		}
		frames[i] = map[string]any{"duration": 0.0166 * float64(i+1), "colors": colors}
	}
	timed, err := LoadStockRingAnimation(writeStockFrames(t, "speaking.json", frames), StockRingOptions{Entries: 12})
	if err != nil {
		t.Fatal(err)
	}
	m.SetStockRingAnimations(map[string]*StockRingAnimation{"system.ring.assistant.speaking": timed})

	clock.Set(5_000_000_000)
	for _, tc := range []struct {
		name    string
		content Content
		want    RingSchedule
	}{
		{"raw frame", RingFrame([]backend.RGB{{R: 9}}), RingSchedule{}},
		{"blank", Blank(), RingSchedule{}},
		{"static effect", RingEffect("system.ring.static", nil), RingSchedule{}},
		{"breathe", RingEffect("system.ring.breathe", nil), RingSchedule{Continuous: true}},
		{"invalid effect arguments", RingEffect("system.ring.breathe", presets.Params{"period_s": 999.0}), RingSchedule{}},
	} {
		p := m.Open("light.ring.main", "app", tc.name, Ring)
		if err := m.Update(p, tc.content); err != nil {
			t.Fatal(err)
		}
		if _, ok, got := p.RenderRingScheduled(caps, clock.NowNS()+1); !ok || got != tc.want {
			t.Fatalf("%s: schedule = %+v (rendered %v), want %+v", tc.name, got, ok, tc.want)
		}
	}

	// An indicator fades in, then holds.
	p := m.Open("light.ring.main", "app", "indicator", Ring)
	if err := m.Update(p, RingEffect("system.ring.indicator", presets.Params{"fade_in": 0.2})); err != nil {
		t.Fatal(err)
	}
	if _, _, got := p.RenderRingScheduled(caps, p.effectStart+100_000_000); !got.Continuous {
		t.Fatal("indicator mid-fade not continuous")
	}
	if _, _, got := p.RenderRingScheduled(caps, p.effectStart+200_000_000); got != (RingSchedule{}) {
		t.Fatalf("settled indicator schedule = %+v", got)
	}

	// A timed stock table changes exactly at its frame boundaries, wrapping.
	p = m.Open("light.ring.main", "app", "timed", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.speaking", nil)); err != nil {
		t.Fatal(err)
	}
	now := p.effectStart
	var boundaries []uint64
	for len(boundaries) < 4 {
		px, _, schedule := p.RenderRingScheduled(caps, now)
		if schedule.Continuous || schedule.NextNS <= now {
			t.Fatalf("timed schedule at %d = %+v", now-p.effectStart, schedule)
		}
		// Nothing changes before the boundary…
		if before, _ := p.RenderRing(caps, schedule.NextNS-2_000); !slices.Equal(before, px) {
			t.Fatalf("frame changed before reported boundary %d", schedule.NextNS-p.effectStart)
		}
		// …and the boundary is a real change.
		if after, _ := p.RenderRing(caps, schedule.NextNS+2_000); slices.Equal(after, px) {
			t.Fatalf("no change at reported boundary %d", schedule.NextNS-p.effectStart)
		}
		boundaries = append(boundaries, schedule.NextNS-p.effectStart)
		now = schedule.NextNS + 2_000
	}
	want := []uint64{16_600_000, 49_800_000, 99_600_000, 116_200_000}
	for i, got := range boundaries {
		if diff := int64(got) - int64(want[i]); diff < -5_000 || diff > 5_000 {
			t.Fatalf("boundaries = %v, want about %v", boundaries, want)
		}
	}
}

// A level-indexed palette after its intro changes only on a level update.
func TestRenderRingScheduleLevelPaletteAfterIntro(t *testing.T) {
	colors := func(c string) []string {
		out := make([]string, 12)
		for i := range out {
			out[i] = c
		}
		return out
	}
	intro, err := LoadStockRingAnimation(writeStockFrames(t, "listening_start.json", []map[string]any{
		{"duration": 0.05, "colors": colors("#000100")},
		{"duration": 0.05, "colors": colors("#000200")},
	}), StockRingOptions{Entries: 12})
	if err != nil {
		t.Fatal(err)
	}
	palette := make([]map[string]any, 4)
	for i := range palette {
		palette[i] = map[string]any{"duration": 0, "colors": colors(fmt.Sprintf("#0000%02x", i+1))}
	}
	a, err := LoadStockRingAnimation(writeStockFrames(t, "listening.json", palette), StockRingOptions{Entries: 12, AllowLevelPalette: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetIntro(intro); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(map[string]*StockRingAnimation{"system.ring.assistant.listening": a})
	p := m.Open("light.ring.main", "app", "run", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", presets.Params{"level": 0.5})); err != nil {
		t.Fatal(err)
	}
	caps := backend.RingCaps{PixelCount: 12}
	if _, _, s := p.RenderRingScheduled(caps, p.effectStart+60_000_000); s.NextNS < p.effectStart+99_999_000 || s.NextNS > p.effectStart+100_001_000 {
		t.Fatalf("intro hand-over schedule = %d", s.NextNS-p.effectStart)
	}
	if _, _, s := p.RenderRingScheduled(caps, p.effectStart+100_000_001); s != (RingSchedule{}) {
		t.Fatalf("palette schedule = %+v", s)
	}
}

func TestManagerUpdateNotifiesWriter(t *testing.T) {
	var got []string
	m := NewManager(ids.NewClock(), nil, nil)
	m.OnUpdate(func(resourceID string) { got = append(got, resourceID) })
	p := m.Open("light.ring.main", "app", "run", Ring)
	for range 2 {
		if err := m.Update(p, Blank()); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Update(p, SegmentFrame([]uint16{1}, false)); err == nil {
		t.Fatal("invalid content accepted")
	}
	if !slices.Equal(got, []string{"light.ring.main", "light.ring.main"}) {
		t.Fatalf("update notifications = %v", got)
	}
}
