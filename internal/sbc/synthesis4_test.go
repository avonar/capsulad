package sbc

import (
	"math"
	"testing"
)

// TestSynth4Tables checks the transcribed prototype against the structure it
// must have, so a typo cannot hide inside the FFmpeg tolerance: with the
// sign of every other 2M-group undone, Proto_4_40 is a symmetric low-pass
// window (h[i] = h[40-i]) peaking at the centre tap, its taps summing to 2. It
// also pins the integer tables, which are derived from float64 at start-up,
// against any platform difference in that derivation.
func TestSynth4Tables(t *testing.T) {
	h := func(i int) float64 {
		if (i/8)%2 == 1 {
			return -proto4[i]
		}
		return proto4[i]
	}
	sum := h(0)
	for i := 1; i < 40; i++ {
		if h(i) != h(40-i) {
			t.Errorf("prototype not symmetric: h[%d] = %g, h[%d] = %g", i, h(i), 40-i, h(40-i))
		}
		if h(i) > h(20) {
			t.Errorf("h[%d] = %g exceeds the centre tap", i, h(i))
		}
		sum += h(i)
	}
	if math.Abs(sum-2) > 0.01 {
		t.Errorf("prototype tap sum %g, want about 2 (the specification normalisation)", sum)
	}
	var digest uint64
	for k := range synth4Matrix {
		for i := range synth4Matrix[k] {
			digest = digest*31 + uint64(synth4Matrix[k][i])
		}
	}
	for j := range synth4Window {
		for i := range synth4Window[j] {
			digest = digest*31 + uint64(synth4Window[j][i])
			digest = digest*31 + uint64(synth4Index[j][i])
		}
	}
	const want = 10457440781898312023
	if digest != want {
		t.Errorf("synthesis table digest = %d, want %d", digest, uint64(want))
	}
}
