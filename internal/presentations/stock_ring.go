package presentations

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"

	"capsulad/internal/backend"
)

// StockRingAnimation is an optional, read-only stock frame table. The separate
// top indicator is deliberately omitted; the framework owns only the ring.
//
// Two table shapes occur on the supported stock images:
//
//   - 12-entry Mini frames are already in logical pixel order. The backend
//     channel map applies the physical wiring permutation.
//   - 13-entry Fat frames carry the separate indicator at entry 8 and use the
//     recovered Fat asset-to-pixel table.
//
// A table whose frame durations are all zero is a level-indexed palette, not a
// timeline, when the caller opts into that shape: Mini listening.json has 51
// entries and the framework selects one from the measured input level. A timed
// table may optionally carry a one-shot intro (listening_start.json) played
// before its own frames.
type StockRingAnimation struct {
	frames       [][12]backend.RGB
	times        []float64
	period       float64
	levelIndexed bool
	intro        *StockRingAnimation
}

// StockRingOptions selects the vendor layout for one profile effect. Entries is
// the colour count of the recovered table (12 Mini, 13 Fat). AllowLevelPalette
// permits the all-zero-duration palette shape used only by the Mini listening
// asset; without it, zero durations remain invalid.
type StockRingOptions struct {
	Entries           int
	AllowLevelPalette bool
}

// LoadStockRingAnimation loads one profile-configured stock asset with the
// explicit vendor layout for that profile effect. The layout is required so an
// asset from another profile, or a zero-duration non-listening asset, cannot
// silently change acceptance. Source files are never copied or bundled.
func LoadStockRingAnimation(path string, opts StockRingOptions) (*StockRingAnimation, error) {
	if opts.Entries != 12 && opts.Entries != 13 {
		return nil, fmt.Errorf("invalid entry count %d", opts.Entries)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4<<20+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 4<<20 {
		return nil, fmt.Errorf("animation exceeds 4 MiB")
	}
	var source []struct {
		Seconds  *float64 `json:"seconds"`
		Duration *float64 `json:"duration"`
		Colors   []string `json:"colors"`
	}
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, err
	}
	if len(source) < 2 || len(source) > 4096 {
		return nil, fmt.Errorf("invalid frame count %d", len(source))
	}
	entries := len(source[0].Colors)
	if entries != opts.Entries {
		return nil, fmt.Errorf("invalid colour count %d, want %d", entries, opts.Entries)
	}
	// Mini assets are 12 ring pixels in logical order. Fat assets carry a
	// separate indicator in entry 8; that entry is omitted.
	var mapping []int
	switch opts.Entries {
	case 12:
		mapping = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	case 13:
		// Vendor channel table combined with the measured Fat ring
		// calibration: entry 8 is the separate indicator, not a ring pixel.
		mapping = []int{1, 2, 3, 4, 5, 6, 7, 8, -1, 10, 11, 0, 9}
	}
	a := &StockRingAnimation{frames: make([][12]backend.RGB, len(source)), times: make([]float64, len(source))}
	durationMode := source[0].Duration != nil
	elapsed := 0.0
	zeroDurations := 0
	zeroDurationAt := -1
	for i, frame := range source {
		if len(frame.Colors) != len(mapping) {
			return nil, fmt.Errorf("invalid frame %d", i)
		}
		if durationMode {
			if frame.Duration == nil || frame.Seconds != nil || math.IsNaN(*frame.Duration) || math.IsInf(*frame.Duration, 0) || *frame.Duration < 0 {
				return nil, fmt.Errorf("invalid duration in frame %d", i)
			}
			if *frame.Duration == 0 {
				zeroDurations++
				zeroDurationAt = i
			}
			a.times[i] = elapsed
			elapsed += *frame.Duration
		} else {
			if frame.Seconds == nil || frame.Duration != nil || math.IsNaN(*frame.Seconds) || math.IsInf(*frame.Seconds, 0) || *frame.Seconds < 0 || (i == 0 && *frame.Seconds != 0) || (i > 0 && *frame.Seconds <= a.times[i-1]) {
				return nil, fmt.Errorf("invalid timestamp in frame %d", i)
			}
			a.times[i] = *frame.Seconds
			elapsed = *frame.Seconds
		}
		if elapsed > 300 {
			return nil, fmt.Errorf("animation exceeds 300 seconds")
		}
		for j, color := range frame.Colors {
			if len(color) != 7 || color[0] != '#' {
				return nil, fmt.Errorf("invalid color in frame %d", i)
			}
			v, err := strconv.ParseUint(color[1:], 16, 24)
			if err != nil {
				return nil, fmt.Errorf("invalid color in frame %d: %w", i, err)
			}
			if pixel := mapping[j]; pixel >= 0 {
				r, g := uint8(v>>16), uint8(v>>8)
				// The final Fat vendor triplet uses physical G/R/B channel
				// order instead of the usual red/green-swapped order.
				if entries == 13 && j == 12 {
					r, g = g, r
				}
				a.frames[i][pixel] = backend.RGB{R: r, G: g, B: uint8(v)}
			}
		}
	}
	if durationMode {
		switch {
		case zeroDurations == len(source):
			if !opts.AllowLevelPalette {
				return nil, fmt.Errorf("zero duration in frame %d", zeroDurationAt)
			}
			// Stock listening palettes use duration zero on every frame to
			// mean "selected by level", not "zero-length timeline".
			a.levelIndexed = true
		case zeroDurations != 0:
			return nil, fmt.Errorf("invalid duration in frame %d", zeroDurationAt)
		default:
			a.period = elapsed
		}
	} else {
		n := len(a.times)
		a.period = a.times[n-1] + (a.times[n-1] - a.times[n-2])
	}
	return a, nil
}

// SetIntro attaches a one-shot timed introduction played once before this
// animation's own frames. It must be called before the animation is published
// to a presentation manager. A level-indexed table cannot serve as an intro.
func (a *StockRingAnimation) SetIntro(intro *StockRingAnimation) error {
	if a == nil || intro == nil {
		return fmt.Errorf("missing stock ring intro")
	}
	if intro.levelIndexed {
		return fmt.Errorf("stock ring intro is level-indexed")
	}
	if intro.period <= 0 {
		return fmt.Errorf("stock ring intro has no duration")
	}
	a.intro = intro
	return nil
}

func (a *StockRingAnimation) frame(pixels int, elapsed float64) ([]backend.RGB, bool) {
	if a == nil || a.levelIndexed || pixels != 12 || elapsed < 0 {
		return nil, false
	}
	position := math.Mod(elapsed, a.period)
	i := sort.Search(len(a.times), func(i int) bool { return a.times[i] > position }) - 1
	if i < 0 {
		i = 0
	}
	out := make([]backend.RGB, pixels)
	copy(out, a.frames[i][:])
	return out, true
}

// frameWait is the time from elapsed to the next frame boundary of a timed
// table; the boundary after the last frame is the loop's wrap to frame 0.
func (a *StockRingAnimation) frameWait(elapsed float64) float64 {
	position := math.Mod(elapsed, a.period)
	i := sort.Search(len(a.times), func(i int) bool { return a.times[i] > position })
	next := a.period
	if i < len(a.times) {
		next = a.times[i]
	}
	return next - position
}

// nextChange reports the seconds from elapsed until render can return a
// different frame, mirroring render's selection exactly: a timed table
// changes at its next frame boundary, an intro hands over at its end, and a
// level-indexed palette changes only when its level argument does, which is
// a content update rather than the passage of time.
func (a *StockRingAnimation) nextChange(elapsed float64) (float64, bool) {
	if a == nil || elapsed < 0 {
		return 0, false
	}
	if a.intro != nil {
		if elapsed < a.intro.period {
			return math.Min(a.intro.frameWait(elapsed), a.intro.period-elapsed), true
		}
		elapsed -= a.intro.period
	}
	if a.levelIndexed {
		return 0, false
	}
	return a.frameWait(elapsed), true
}

// render resolves one frame. A level-indexed palette selects its entry from
// level in [0,1] and otherwise ignores elapsed time, after the optional intro.
func (a *StockRingAnimation) render(pixels int, elapsed, level float64) ([]backend.RGB, bool) {
	if a == nil || pixels != 12 || elapsed < 0 {
		return nil, false
	}
	if a.intro != nil {
		if elapsed < a.intro.period {
			return a.intro.frame(pixels, elapsed)
		}
		elapsed -= a.intro.period
	}
	if a.levelIndexed {
		if math.IsNaN(level) || level < 0 {
			level = 0
		} else if level > 1 {
			level = 1
		}
		index := int(level * float64(len(a.frames)-1))
		if index < 0 {
			index = 0
		} else if index >= len(a.frames) {
			index = len(a.frames) - 1
		}
		out := make([]backend.RGB, pixels)
		copy(out, a.frames[index][:])
		return out, true
	}
	return a.frame(pixels, elapsed)
}