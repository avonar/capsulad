package audio

import (
	"math"
	"testing"
)

// TestPeriodicityMatchesDirectForm checks every analysis frame the suppressor
// actually sees on the battery: the shared-energy value is bit-identical to
// the direct form, and the early-exit threshold test (with its remembered lag)
// gives the direct form's decision, including at thresholds placed exactly on
// and one ulp above the frame's own value.
func TestPeriodicityMatchesDirectForm(t *testing.T) {
	frames, decisions := 0, 0
	for name, signal := range periodicityBattery() {
		proc := newCaptureProcessor(dspTestFormat(), CaptureDSPOptions{})
		var q, gate periodicity
		for i, x := range signal {
			proc.step(x)
			if (i+1)%captureDSPHop != 0 {
				continue
			}
			frame := &proc.acc
			want := framePeriodicityReference(frame)
			if got := q.value(frame); math.Float64bits(got) != math.Float64bits(want) {
				t.Fatalf("%s hop %d: value %v, direct form %v", name, i/captureDSPHop, got, want)
			}
			for _, thr := range []float64{noiseStartPeriodicity, want, math.Nextafter(want, 2)} {
				if thr <= 0 {
					continue
				}
				if got := gate.atLeast(frame, thr); got != (want >= thr) {
					t.Fatalf("%s hop %d: atLeast(%v)=%v, direct value %v", name, i/captureDSPHop, thr, got, want)
				}
				decisions++
			}
			frames++
		}
	}
	t.Logf("%d frames bit-identical, %d threshold decisions identical", frames, decisions)
}

// periodicityFrames collects the analysis frames one battery input produces.
func periodicityFrames(signal []float64) []*[captureDSPFrame]float64 {
	proc := newCaptureProcessor(dspTestFormat(), CaptureDSPOptions{})
	var out []*[captureDSPFrame]float64
	for i, x := range signal {
		proc.step(x)
		if (i+1)%captureDSPHop == 0 && i > 32*captureDSPHop {
			f := proc.acc
			out = append(out, &f)
		}
	}
	return out
}

// BenchmarkPeriodicity is per analysis hop (125 per second of audio).
func BenchmarkPeriodicity(b *testing.B) {
	battery := periodicityBattery()
	for _, name := range []string{"hum_noise_150", "speech", "white", "music"} {
		frames := periodicityFrames(battery[name])
		b.Run(name+"/direct", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = framePeriodicityReference(frames[i%len(frames)]) < noiseStartPeriodicity
			}
		})
		b.Run(name+"/value", func(b *testing.B) {
			var q periodicity
			for i := 0; i < b.N; i++ {
				_ = q.value(frames[i%len(frames)])
			}
		})
		b.Run(name+"/gate", func(b *testing.B) {
			var q periodicity
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = q.atLeast(frames[i%len(frames)], noiseStartPeriodicity)
			}
		})
	}
}
