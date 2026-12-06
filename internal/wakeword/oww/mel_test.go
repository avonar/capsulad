package oww

import (
	"math"
	"math/rand"
	"testing"
)

// referenceMelFrames is the original dense, allocate-per-frame mel frontend,
// kept verbatim as the oracle for the sparse filterbank and the
// allocation-free frame path.
func referenceMelFrames(t *testing.T, samples []float64) [][]float32 {
	t.Helper()
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMel(a)
	if err != nil {
		t.Fatal(err)
	}
	var frames [][]float32
	for start := 0; start+FFTSize <= len(samples); start += Hop {
		block := samples[start : start+FFTSize]
		for i := 0; i < FFTSize; i++ {
			v := block[i] * m.window[i]
			m.re[m.bitrev[i]] = v
			m.im[m.bitrev[i]] = 0
		}
		for size := 2; size <= FFTSize; size <<= 1 {
			half := size / 2
			step := FFTSize / size
			for start := 0; start < FFTSize; start += size {
				k := 0
				for j := start; j < start+half; j++ {
					wr, wi := m.cosTbl[k], m.sinTbl[k]
					k += step
					ur, ui := m.re[j], m.im[j]
					vr, vi := m.re[j+half], m.im[j+half]
					tr := vr*wr - vi*wi
					ti := vr*wi + vi*wr
					m.re[j], m.im[j] = ur+tr, ui+ti
					m.re[j+half], m.im[j+half] = ur-tr, ui-ti
				}
			}
		}
		power := make([]float32, FFTSize/2+1)
		for i := range power {
			power[i] = float32(m.re[i]*m.re[i] + m.im[i]*m.im[i])
		}
		out := make([]float32, MelBins)
		for j := 0; j < MelBins; j++ {
			var sum float32
			for i := 0; i < len(power); i++ {
				sum += power[i] * m.weights[i*MelBins+j]
			}
			if sum < 1e-10 {
				sum = 1e-10
			}
			db := 10 * math.Log10(float64(sum))
			out[j] = float32(db/10 + 2)
		}
		frames = append(frames, out)
	}
	return frames
}

func melTestSignals() map[string][]float64 {
	const n = FFTSize + 199*Hop // 200 frames
	rng := rand.New(rand.NewSource(3))
	signals := map[string][]float64{}
	add := func(name string, f func(i int) float64) {
		s := make([]float64, n)
		for i := range s {
			s[i] = f(i)
		}
		signals[name] = s
	}
	add("silence", func(int) float64 { return 0 })
	add("full-scale noise", func(int) float64 { return float64(int16(rng.Uint32())) })
	add("quiet noise", func(int) float64 { return float64(rng.Intn(7) - 3) })
	add("full-scale square", func(i int) float64 {
		if i/37%2 == 0 {
			return 32767
		}
		return -32768
	})
	add("chirp", func(i int) float64 {
		t := float64(i) / SampleRate
		return math.Round(12000 * math.Sin(2*math.Pi*(50+2000*t)*t))
	})
	add("impulses", func(i int) float64 {
		if i%311 == 0 {
			return -32768
		}
		return 0
	})
	// Outside the int16 domain: only the public float64 Mel.Feed can see these,
	// and the dense fallback must keep them identical too.
	add("NaN", func(i int) float64 {
		if i == 3000 {
			return math.NaN()
		}
		return float64(int16(rng.Uint32()))
	})
	add("Inf", func(i int) float64 {
		if i == 5000 {
			return math.Inf(-1)
		}
		return 100
	})
	add("huge", func(i int) float64 { return 1e30 * float64(i%5-2) })
	return signals
}

// The sparse filterbank and the in-place frame path are bit-identical to the
// dense original for every frame, including the non-finite fallback.
func TestMelBitIdenticalToDenseReference(t *testing.T) {
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for name, signal := range melTestSignals() {
		want := referenceMelFrames(t, signal)
		m, err := NewMel(a)
		if err != nil {
			t.Fatal(err)
		}
		// Feed in uneven chunks so pending-buffer handling is covered as well.
		var got [][]float32
		for i, step := 0, 1; i < len(signal); i, step = i+step, step*3%997+1 {
			got = append(got, m.Feed(signal[i:min(i+step, len(signal))])...)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d frames, want %d", name, len(got), len(want))
		}
		for f := range want {
			for j := range want[f] {
				if math.Float32bits(got[f][j]) != math.Float32bits(want[f][j]) {
					t.Fatalf("%s: frame %d bin %d = %#08x, want %#08x", name, f, j,
						math.Float32bits(got[f][j]), math.Float32bits(want[f][j]))
				}
			}
		}
	}
}

// Frames returned by one Mel.Feed call share a backing array; appending to
// one must not overwrite the next.
func TestMelFeedFramesDoNotAlias(t *testing.T) {
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMel(a)
	if err != nil {
		t.Fatal(err)
	}
	frames := m.Feed(melTestSignals()["chirp"][:FFTSize+3*Hop])
	if len(frames) != 4 {
		t.Fatalf("%d frames, want 4", len(frames))
	}
	second := append([]float32(nil), frames[1]...)
	_ = append(frames[0], 42)
	for j := range second {
		if frames[1][j] != second[j] {
			t.Fatal("appending to one frame overwrote the next")
		}
	}
}

// TestFrontendAllocationCeiling pins the steady-state garbage of the live
// path: per 80 ms hop, the one embedding vector handed to the caller and the
// slice that carries it. The mel frames, the analysis buffer and every stage
// buffer are reused. The path runs continuously on the speaker, whose daemon
// runs with GOGC=50.
func TestFrontendAllocationCeiling(t *testing.T) {
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	fe, err := NewFrontend(a)
	if err != nil {
		t.Fatal(err)
	}
	pcm := benchmarkPCM(12)
	pos := 0
	hop := func() {
		// One 80 ms hop in the capture's 20 ms chunks.
		for range 4 {
			fe.Feed(pcm[pos : pos+320])
			pos += 320
		}
	}
	// Warm up past the first embedding so every buffer has its steady size.
	for range 40 {
		hop()
	}
	allocs := testing.AllocsPerRun(50, hop)
	if allocs > 2 {
		t.Fatalf("%.1f allocations per 80 ms hop, want at most 2", allocs)
	}
}
