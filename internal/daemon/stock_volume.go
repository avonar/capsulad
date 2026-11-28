package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/presentations"
	"capsulad/internal/routing"
)

// The tables remain on the stock filesystem; capsulad does not ship them.
type stockVolumeAnimation struct {
	volume [][12]backend.RGB
	mute   [][12]backend.RGB
	muteTimes []time.Duration
}

type stockVolumeFrame struct {
	Seconds float64  `json:"seconds"`
	Colors  []string `json:"colors"`
}

func loadStockVolumeFrames(path string, count int) ([][12]backend.RGB, []time.Duration, error) {
	data, err := os.ReadFile(path)
	if err != nil { return nil, nil, err }
	var source []stockVolumeFrame
	if err := json.Unmarshal(data, &source); err != nil { return nil, nil, fmt.Errorf("parse %s: %w", path, err) }
	if len(source) != count { return nil, nil, fmt.Errorf("%s: expected %d frames, got %d", path, count, len(source)) }
	// The volume assets advance through entries 0–11 in order. Entry 12
	// tracks entry 0 as a wrap companion; omit it on the 12-pixel ring.
	// This intentionally differs from the vendor's physical channel table,
	// where entry 8 drives the separate top indicator.
	mapping := [...]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, -1}
	frames := make([][12]backend.RGB, count)
	times := make([]time.Duration, count)
	for i, frame := range source {
		times[i] = time.Duration(frame.Seconds * float64(time.Second))
		if frame.Seconds < 0 || (i == 0 && times[i] != 0) || (i > 0 && times[i] <= times[i-1]) {
			return nil, nil, fmt.Errorf("%s: invalid timestamp in frame %d", path, i)
		}
		if len(frame.Colors) != len(mapping) { return nil, nil, fmt.Errorf("%s: frame %d has %d colors", path, i, len(frame.Colors)) }
		for j, color := range frame.Colors {
			if len(color) != 7 || color[0] != '#' { return nil, nil, fmt.Errorf("%s: invalid color in frame %d", path, i) }
			v, err := strconv.ParseUint(color[1:], 16, 24)
			if err != nil { return nil, nil, fmt.Errorf("%s: invalid color in frame %d: %w", path, i, err) }
			if pixel := mapping[j]; pixel >= 0 { frames[i][pixel] = backend.RGB{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v)} }
		}
	}
	return frames, times, nil
}

func loadStockVolumeAnimation(volume, mute string) (*stockVolumeAnimation, error) {
	v, _, err := loadStockVolumeFrames(volume, 360)
	if err != nil { return nil, err }
	m, times, err := loadStockVolumeFrames(mute, 51)
	if err != nil { return nil, err }
	return &stockVolumeAnimation{volume: v, mute: m, muteTimes: times}, nil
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

func (d *Daemon) showStockVolumeOSD(pct int) {
	resourceID := ""
	for _, info := range d.resources {
		if info.Kind == frameworkv1.ResourceKind_RESOURCE_LED_RING { resourceID = info.ResourceId; break }
	}
	if resourceID == "" { return }
	d.osdMu.Lock()
	defer d.osdMu.Unlock()
	if d.ctx.Err() != nil { return }
	select {
	case <-d.closing:
		return
	default:
	}
	if d.osdPres == nil {
		pres, err := d.openAppPresentation(routing.SystemAppID, "", resourceID)
		if err != nil { return }
		d.osdPres = pres
		var blank [12]backend.RGB
		if err := d.updateAppPresentation(routing.SystemAppID, "", pres, presentations.RingFrame(blank[:])); err != nil {
			d.closeAppPresentation(routing.SystemAppID, "", pres)
			d.osdPres = nil
			return
		}
	}
	if d.osdCapture == "" {
		if cap, err := d.acquireAppCapture(routing.SystemAppID, "", resourceID, d.osdPres.ID, routing.TouchNone, false); err == nil { d.osdCapture = cap.ID }
	}
	d.stockVolumeState.set(d.stockVolume, pct, time.Now())
}

// advanceStockVolume runs once per physical output tick, including while
// another capture obscures the volume indication, so its ownership expires.
func (d *Daemon) advanceStockVolume(now time.Time) {
	d.osdMu.Lock()
	defer d.osdMu.Unlock()
	if !d.stockVolumeState.active { return }
	if _, active := d.stockVolumeState.sample(d.stockVolume, now); active { return }
	d.stockVolumeState = stockVolumeState{}
	if d.osdCapture != "" { d.releaseAppCapture(routing.SystemAppID, "", d.osdCapture); d.osdCapture = "" }
	if d.osdPres != nil {
		_ = d.updateAppPresentation(routing.SystemAppID, "", d.osdPres, presentations.Blank())
		d.closeAppPresentation(routing.SystemAppID, "", d.osdPres)
		d.osdPres = nil
	}
}

func (d *Daemon) stockVolumePixels(presentation string, out *[12]backend.RGB) bool {
	d.osdMu.Lock()
	defer d.osdMu.Unlock()
	if !d.stockVolumeState.active || d.osdPres == nil || d.osdPres.ID != presentation { return false }
	*out = d.stockVolumeState.last
	return true
}
