package daemon

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/presentations"
	"capsulad/internal/routing"
)

// The tables remain on the stock filesystem; capsulad does not ship them.
// Mini's volume table is a 101-frame level palette with per-frame durations;
// Fat's is a 360-frame timeline with absolute timestamps. volume_mute.json is
// a shared 51-frame timed asset on both images. Mini reuses the recovered Fat
// player's 330 ms fill / 270 ms hold / 730 ms fade as a framework
// approximation: the Mini assets encode level frames, not those transitions.
type stockVolumeAnimation struct {
	volume    [][12]backend.RGB
	mute      [][12]backend.RGB
	muteTimes []time.Duration
	// mini selects the 12-entry Mini volume layout and the background ring
	// overlay. Fat keeps its 13-entry volume layout (wrap companion omitted)
	// and full ring capture.
	mini bool
}

type stockVolumeFrame struct {
	Seconds  *float64 `json:"seconds"`
	Duration *float64 `json:"duration"`
	Colors   []string `json:"colors"`
}

// stockVolumeLayout is one recovered vendor table shape. It is explicit so a
// file from another product cannot be accepted by shape alone.
type stockVolumeLayout struct {
	frames    int
	entries   int
	mapping   []int
	durations bool
}

var (
	// Volume and mute tables use asset entries 0-11 in logical pixel order on
	// both images. Entry 12 is the wrap companion of entry 0 and is omitted;
	// it is not the assistant ring's separate-indicator layout.
	stockVolumeRingMapping = [...]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, -1}
	// Mini volume frames have only the 12 ring entries.
	stockVolumeMiniMapping = [...]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
)

func loadStockVolumeFrames(path string, layout stockVolumeLayout) ([][12]backend.RGB, []time.Duration, error) {
	if len(layout.mapping) != layout.entries || layout.frames <= 0 {
		return nil, nil, fmt.Errorf("invalid stock volume layout")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var source []stockVolumeFrame
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(source) != layout.frames {
		return nil, nil, fmt.Errorf("%s: expected %d frames, got %d", path, layout.frames, len(source))
	}
	frames := make([][12]backend.RGB, len(source))
	times := make([]time.Duration, len(source))
	var cadence, previous float64
	for i, frame := range source {
		if len(frame.Colors) != layout.entries {
			return nil, nil, fmt.Errorf("%s: frame %d has %d colors, want %d", path, i, len(frame.Colors), layout.entries)
		}
		if layout.durations {
			// A level palette, not a timeline: the vendor exports one frame
			// per integer percent at a uniform dwell. This file's duration
			// field is in milliseconds (16.6), unlike the assistant assets'
			// seconds, and the player selects by level, so only the uniform
			// cadence is validated here.
			if frame.Duration == nil || frame.Seconds != nil {
				return nil, nil, fmt.Errorf("%s: frame %d is not duration-timed", path, i)
			}
			dwell := *frame.Duration
			if math.IsNaN(dwell) || math.IsInf(dwell, 0) || dwell <= 0 {
				return nil, nil, fmt.Errorf("%s: invalid duration in frame %d", path, i)
			}
			if i == 0 {
				cadence = dwell
			} else if math.Abs(dwell-cadence) > 1e-6 {
				return nil, nil, fmt.Errorf("%s: non-uniform duration in frame %d", path, i)
			}
			times[i] = time.Duration(dwell * float64(time.Millisecond))
		} else {
			if frame.Seconds == nil || frame.Duration != nil {
				return nil, nil, fmt.Errorf("%s: frame %d is not timestamped", path, i)
			}
			seconds := *frame.Seconds
			if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 ||
				(i == 0 && seconds != 0) || (i > 0 && seconds <= previous) {
				return nil, nil, fmt.Errorf("%s: invalid timestamp in frame %d", path, i)
			}
			previous = seconds
			times[i] = time.Duration(seconds * float64(time.Second))
		}
		for j, color := range frame.Colors {
			if len(color) != 7 || color[0] != '#' {
				return nil, nil, fmt.Errorf("%s: invalid color in frame %d", path, i)
			}
			v, err := strconv.ParseUint(color[1:], 16, 24)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: invalid color in frame %d: %w", path, i, err)
			}
			if pixel := layout.mapping[j]; pixel >= 0 {
				frames[i][pixel] = backend.RGB{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v)}
			}
		}
	}
	return frames, times, nil
}

func loadStockVolumeAnimation(volume, mute string, entries int) (*stockVolumeAnimation, error) {
	var volumeLayout, muteLayout stockVolumeLayout
	mini := false
	switch entries {
	case 12:
		mini = true
		volumeLayout = stockVolumeLayout{frames: 101, entries: 12, mapping: stockVolumeMiniMapping[:], durations: true}
		muteLayout = stockVolumeLayout{frames: 51, entries: 13, mapping: stockVolumeRingMapping[:]}
	case 13:
		volumeLayout = stockVolumeLayout{frames: 360, entries: 13, mapping: stockVolumeRingMapping[:]}
		muteLayout = stockVolumeLayout{frames: 51, entries: 13, mapping: stockVolumeRingMapping[:]}
	default:
		return nil, fmt.Errorf("invalid volume frame entries %d", entries)
	}
	v, _, err := loadStockVolumeFrames(volume, volumeLayout)
	if err != nil {
		return nil, fmt.Errorf("volume: %w", err)
	}
	m, times, err := loadStockVolumeFrames(mute, muteLayout)
	if err != nil {
		return nil, fmt.Errorf("mute: %w", err)
	}
	return &stockVolumeAnimation{volume: v, mute: m, muteTimes: times, mini: mini}, nil
}

// stockEase is the default CSS ease cubic Bezier (0.25, 0.1, 0.25, 1)
// used by the vendor's volume-in animation.
func stockEase(x float64) float64 {
	lo, hi := 0.0, 1.0
	for range 20 {
		t := (lo + hi) / 2
		xc := 3*(1-t)*(1-t)*t*0.25 + 3*(1-t)*t*t*0.25 + t*t*t
		if xc < x { lo = t } else { hi = t }
	}
	t := (lo + hi) / 2
	return 3*(1-t)*(1-t)*t*0.1 + 3*(1-t)*t*t + t*t*t
}

func (a *stockVolumeAnimation) frame(pct int, elapsed time.Duration) ([12]backend.RGB, bool) {
	if pct <= 0 {
		i := sort.Search(len(a.muteTimes), func(i int) bool { return a.muteTimes[i] > elapsed }) - 1
		if i < 0 { i = 0 }
		if i >= len(a.mute) || elapsed >= a.muteTimes[len(a.muteTimes)-1]+a.muteTimes[len(a.muteTimes)-1]-a.muteTimes[len(a.muteTimes)-2] { return [12]backend.RGB{}, false }
		return a.mute[i], true
	}
	if pct > 100 { pct = 100 }
	const in, still, out = 330 * time.Millisecond, 270 * time.Millisecond, 730 * time.Millisecond
	if elapsed >= in+still+out { return [12]backend.RGB{}, false }
	target := (len(a.volume)-1)*pct/100
	index := target
	if elapsed < in { index = int(float64(target) * stockEase(float64(elapsed)/float64(in))) }
	frame := a.volume[index]
	if elapsed >= in+still {
		level := 1 - float64(elapsed-in-still)/float64(out)
		for i, c := range frame { frame[i] = backend.RGB{R: uint8(float64(c.R)*level), G: uint8(float64(c.G)*level), B: uint8(float64(c.B)*level)} }
	}
	return frame, true
}

// stockVolumeState is guarded by osdMu. The output loop is its sole frame
// writer; no per-step timers or goroutines survive a superseding step.
type stockVolumeState struct {
	active bool
	initial bool
	pct int
	start, holdUntil, muteUntil time.Time
	from, last [12]backend.RGB
}

func (s *stockVolumeState) set(a *stockVolumeAnimation, pct int, now time.Time) {
	if pct < 0 { pct = 0 }
	if pct > 100 { pct = 100 }
	if s.active && s.pct == pct {
		if pct == 0 {
			duration := a.muteTimes[len(a.muteTimes)-1] + a.muteTimes[len(a.muteTimes)-1] - a.muteTimes[len(a.muteTimes)-2]
			s.muteUntil = now.Add(duration)
		} else if now.After(s.holdUntil) {
			s.from, s.start = s.last, now
			s.initial = false
			s.holdUntil = now.Add(600 * time.Millisecond)
		} else if until := now.Add(270 * time.Millisecond); until.After(s.holdUntil) {
			s.holdUntil = until
		}
		return
	}
	initial := !s.active
	from := s.last
	if initial { from = [12]backend.RGB{} }
	*s = stockVolumeState{active: true, initial: initial, pct: pct, start: now, from: from, last: from}
	s.holdUntil = now.Add(600 * time.Millisecond)
	if pct == 0 {
		duration := a.muteTimes[len(a.muteTimes)-1] + a.muteTimes[len(a.muteTimes)-1] - a.muteTimes[len(a.muteTimes)-2]
		s.muteUntil = now.Add(duration)
	}
}

func (s *stockVolumeState) sample(a *stockVolumeAnimation, now time.Time) ([12]backend.RGB, bool) {
	if !s.active { return [12]backend.RGB{}, false }
	elapsed := now.Sub(s.start)
	if elapsed < 0 { elapsed = 0 }
	if s.pct == 0 {
		if !now.Before(s.muteUntil) { return [12]backend.RGB{}, false }
		frame, ok := a.frame(0, elapsed)
		if !ok { frame = a.mute[len(a.mute)-1] }
		s.last = frame
		return frame, true
	}
	if !now.Before(s.holdUntil.Add(730 * time.Millisecond)) { return [12]backend.RGB{}, false }
	target := a.volume[(len(a.volume)-1)*s.pct/100]
	frame := target
	if elapsed < 330*time.Millisecond {
		mix := stockEase(float64(elapsed) / float64(330*time.Millisecond))
		if s.initial {
			frame = a.volume[int(float64((len(a.volume)-1)*s.pct/100)*mix)]
		} else {
		for i, to := range target {
			from := s.from[i]
			frame[i] = backend.RGB{
				R: uint8(float64(from.R) + (float64(to.R)-float64(from.R))*mix),
				G: uint8(float64(from.G) + (float64(to.G)-float64(from.G))*mix),
				B: uint8(float64(from.B) + (float64(to.B)-float64(from.B))*mix),
			}
		}
		}
	} else if now.After(s.holdUntil) {
		level := 1 - float64(now.Sub(s.holdUntil))/float64(730*time.Millisecond)
		for i, c := range frame {
			frame[i] = backend.RGB{R: uint8(float64(c.R)*level), G: uint8(float64(c.G)*level), B: uint8(float64(c.B)*level)}
		}
	}
	s.last = frame
	return frame, true
}

// showStockVolumeRingOSD starts or advances the stock volume indication. osdMu
// is held. Mini and Fat keep their own vendor layouts but share one state
// machine; the presentation is only the carrier the output loop samples.
func (d *Daemon) showStockVolumeRingOSD(pct int, ringID string, ringBusy bool) {
	if ringID == "" || d.ctx.Err() != nil {
		return
	}
	select {
	case <-d.closing:
		return
	default:
	}
	if d.stockVolume.mini {
		// Mini's volume overlay is a background ring capture. During
		// microphone admission or an active input stream the ring keeps its
		// indication/baseline and only the segment percentage changes.
		if ringBusy {
			d.stockVolumeState = stockVolumeState{}
			d.closeVolumeRingOSD()
			return
		}
		if d.osdRingPres == nil {
			pres, err := d.openAppPresentation(routing.SystemAppID, "", ringID)
			if err != nil {
				return
			}
			d.osdRingPres = pres
			var blank [12]backend.RGB
			if err := d.updateAppPresentation(routing.SystemAppID, "", pres, presentations.RingFrame(blank[:])); err != nil {
				d.closeAppPresentation(routing.SystemAppID, "", pres)
				d.osdRingPres = nil
				return
			}
		}
		if d.osdRingCapture == "" {
			if cap, err := d.router.AcquireBackgroundRing(ringID, d.osdRingPres.ID); err == nil {
				d.osdRingCapture = cap.ID
			}
		}
		d.stockVolumeState.set(d.stockVolume, pct, time.Now())
		// A repeated step keeps the same capture, so no routing change wakes
		// the writer; the new step must start advancing now.
		d.output.kick()
		return
	}
	// Fat keeps its existing full ring capture; it has no segment display, so
	// the volume indication is not composed with another overlay.
	if d.osdPres == nil {
		pres, err := d.openAppPresentation(routing.SystemAppID, "", ringID)
		if err != nil {
			return
		}
		d.osdPres = pres
		var blank [12]backend.RGB
		if err := d.updateAppPresentation(routing.SystemAppID, "", pres, presentations.RingFrame(blank[:])); err != nil {
			d.closeAppPresentation(routing.SystemAppID, "", pres)
			d.osdPres = nil
			return
		}
	}
	if d.osdCapture == "" {
		if cap, err := d.acquireAppCapture(routing.SystemAppID, "", ringID, d.osdPres.ID, routing.TouchNone, false); err == nil {
			d.osdCapture = cap.ID
		}
	}
	d.stockVolumeState.set(d.stockVolume, pct, time.Now())
	d.output.kick()
}

// advanceStockVolume runs once per physical output step, including while
// another capture obscures the volume indication, so its ownership expires.
// It reports whether the indication is still active: the output loop steps at
// the tables' 16.6 ms cadence only while it is.
func (d *Daemon) advanceStockVolume(now time.Time) bool {
	d.osdMu.Lock()
	defer d.osdMu.Unlock()
	if d.stockVolume == nil || !d.stockVolumeState.active {
		return false
	}
	if _, active := d.stockVolumeState.sample(d.stockVolume, now); active {
		return true
	}
	d.stockVolumeState = stockVolumeState{}
	if d.stockVolume.mini {
		d.closeVolumeRingOSD()
		return false
	}
	if d.osdCapture != "" {
		d.releaseAppCapture(routing.SystemAppID, "", d.osdCapture)
		d.osdCapture = ""
	}
	if d.osdPres != nil {
		_ = d.updateAppPresentation(routing.SystemAppID, "", d.osdPres, presentations.Blank())
		d.closeAppPresentation(routing.SystemAppID, "", d.osdPres)
		d.osdPres = nil
	}
	return false
}

func (d *Daemon) stockVolumePixels(presentation string, out *[12]backend.RGB) bool {
	d.osdMu.Lock()
	defer d.osdMu.Unlock()
	if d.stockVolume == nil || !d.stockVolumeState.active {
		return false
	}
	pres := d.osdPres
	if d.stockVolume.mini {
		pres = d.osdRingPres
	}
	if pres == nil || pres.ID != presentation {
		return false
	}
	*out = d.stockVolumeState.last
	return true
}
