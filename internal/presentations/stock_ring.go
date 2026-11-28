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
type StockRingAnimation struct {
	frames [][12]backend.RGB
	times  []float64
	period float64
}

// LoadStockRingAnimation accepts 13-colour Fat frames with either cumulative
// seconds or per-frame durations. Source files are never copied or bundled.
func LoadStockRingAnimation(path string) (*StockRingAnimation, error) {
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
	a := &StockRingAnimation{frames: make([][12]backend.RGB, len(source)), times: make([]float64, len(source))}
	// Vendor channel table combined with the measured Fat ring calibration:
	// entry 8 is the separate indicator, not a ring pixel.
	mapping := [...]int{1, 2, 3, 4, 5, 6, 7, 8, -1, 10, 11, 0, 9}
	durationMode := source[0].Duration != nil
	elapsed := 0.0
	for i, frame := range source {
		if len(frame.Colors) != len(mapping) {
			return nil, fmt.Errorf("invalid frame %d", i)
		}
		if durationMode {
			if frame.Duration == nil || frame.Seconds != nil || math.IsNaN(*frame.Duration) || math.IsInf(*frame.Duration, 0) || *frame.Duration <= 0 {
				return nil, fmt.Errorf("invalid duration in frame %d", i)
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
				// The final vendor triplet uses physical G/R/B channel
				// order instead of the usual red/green-swapped order.
				if j == 12 {
					r, g = g, r
				}
				a.frames[i][pixel] = backend.RGB{R: r, G: g, B: uint8(v)}
			}
		}
	}
	n := len(a.times)
	if durationMode {
		a.period = elapsed
	} else {
		a.period = a.times[n-1] + (a.times[n-1] - a.times[n-2])
	}
	return a, nil
}

func (a *StockRingAnimation) frame(pixels int, elapsed float64) ([]backend.RGB, bool) {
	if a == nil || pixels != 12 || elapsed < 0 {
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
