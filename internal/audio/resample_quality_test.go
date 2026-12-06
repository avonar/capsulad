package audio

import (
	"math"
	"testing"
	"time"

	"capsulad/internal/backend"
)

// A live resampled stream that runs dry writes nothing to the sink during
// the gap, as with linear interpolation: frames still waiting for the
// kernel's lookahead do not count as audio to play.
func TestStarvedResampledStreamStopsSinkWrites(t *testing.T) {
	sink := &levelSink{}
	m := newLevelManager(t, sink)
	format := backend.AudioFormat{Format: backend.S16LE, RateHz: 44100, Channels: 2}
	p, err := m.OpenPlayback("test.audio", "run", "", format, "")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Write(s16FullScale(44100, 4410)); err != nil { // 100 ms
		t.Fatal(err)
	}
	written := func() int {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		return len(sink.buf)
	}
	deadline := time.Now().Add(2 * time.Second)
	for written() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the stream never reached the sink")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Well after the 100 ms of audio played, the sink must have stopped
	// receiving writes although the stream is still open.
	time.Sleep(300 * time.Millisecond)
	settled := written()
	time.Sleep(200 * time.Millisecond)
	if got := written(); got != settled {
		t.Fatalf("a starved stream kept writing: %d more bytes in 200 ms", got-settled)
	}
	// About 100 ms of output went out, give or take a mixer quantum.
	if frames := settled / 4; frames < 4800-480 || frames > 4800+480 {
		t.Fatalf("%d output frames for 100 ms of input", frames)
	}
}

// linearResampleReference is the linear interpolator the mixer used before
// the polyphase kernel (float64 position stepping, two-tap interpolation),
// kept as the baseline for the measured comparison.
func linearResampleReference(in []float32, inRate, outRate int) []float32 {
	ratio := float64(inRate) / float64(outRate)
	var out []float32
	for pos := 0.0; int(pos) < len(in); pos += ratio {
		i0 := int(pos)
		frac := pos - float64(i0)
		if i0+1 >= len(in) {
			out = append(out, in[i0])
			continue
		}
		out = append(out, float32(float64(in[i0])*(1-frac)+float64(in[i0+1])*frac))
	}
	return out
}

func s16Mono(samples []float32) []byte {
	pcm := make([]byte, len(samples)*2)
	for i, v := range samples {
		x := int16(math.Round(float64(v) * 32767))
		pcm[i*2], pcm[i*2+1] = byte(x), byte(uint16(x)>>8)
	}
	return pcm
}

func f32Mono(samples []float32) []byte {
	pcm := make([]byte, len(samples)*4)
	for i, v := range samples {
		b := math.Float32bits(v)
		pcm[i*4], pcm[i*4+1], pcm[i*4+2], pcm[i*4+3] = byte(b), byte(b>>8), byte(b>>16), byte(b>>24)
	}
	return pcm
}

// runResampler streams pcm through a resampler the way the mixer does: before
// each pull it feeds what the mixer's feed bound asks for, in pieces of at
// most piece frames (0 = as needed), then the input is finished and drained.
// It returns the left channel.
func runResampler(t testing.TB, format backend.AudioFormat, pcm []byte, piece, pullFrames int) []float32 {
	r := newResampler(format, backend.AudioFormat{Format: backend.S16LE, RateHz: 48000, Channels: 2})
	fb := format.BytesPerFrame()
	feedFrames := (pullFrames*format.RateHz+47999)/48000 + 2 + r.margin()
	var out []float32
	dst := make([]float32, pullFrames*2)
	limit := 2*(len(pcm)/fb+1)*48000/format.RateHz + 1000
	for guard := 0; ; guard++ {
		if guard > limit {
			t.Fatalf("%d Hz: resampler did not drain", format.RateHz)
		}
		for r.srcFrames() < feedFrames && len(pcm) >= fb {
			take := min(feedFrames-r.srcFrames(), len(pcm)/fb)
			if piece > 0 {
				take = min(take, piece)
			}
			r.feed(pcm[:take*fb])
			pcm = pcm[take*fb:]
		}
		if len(pcm) < fb {
			r.finish()
		}
		if r.drained() {
			return out
		}
		r.pull(dst)
		for i := 0; i < len(dst); i += 2 {
			out = append(out, dst[i])
		}
	}
}

func sineF32(rate int, hz, amp float64, n int) []float32 {
	out := make([]float32, n)
	for i := range out {
		out[i] = float32(amp * math.Sin(2*math.Pi*hz*float64(i)/float64(rate)))
	}
	return out
}

// toneFit least-squares fits a sine at hz to the middle of y and returns its
// amplitude and the RMS of everything else (images, aliases, distortion).
func toneFit(y []float32, rate int, hz float64) (amp, residual float64) {
	start, end := len(y)/8, len(y)-len(y)/8
	var ss, cc, sc, ys, yc float64
	w := 2 * math.Pi * hz / float64(rate)
	for i := start; i < end; i++ {
		s, c := math.Sin(w*float64(i)), math.Cos(w*float64(i))
		v := float64(y[i])
		ss += s * s
		cc += c * c
		sc += s * c
		ys += v * s
		yc += v * c
	}
	det := ss*cc - sc*sc
	a := (ys*cc - yc*sc) / det
	b := (yc*ss - ys*sc) / det
	var res float64
	for i := start; i < end; i++ {
		e := float64(y[i]) - a*math.Sin(w*float64(i)) - b*math.Cos(w*float64(i))
		res += e * e
	}
	return math.Hypot(a, b), math.Sqrt(res / float64(end-start))
}

func db(v float64) float64 { return 20 * math.Log10(math.Max(v, 1e-12)) }

type toneResult struct{ gainDB, spurDBc float64 }

func measureTone(t testing.TB, inRate int, hz float64, linear bool) toneResult {
	const amp = 0.5
	in := sineF32(inRate, hz, amp, inRate/2)
	var out []float32
	if linear {
		out = linearResampleReference(in, inRate, 48000)
	} else {
		out = runResampler(t, backend.AudioFormat{Format: backend.F32LE, RateHz: inRate, Channels: 1}, f32Mono(in), 0, 480)
	}
	a, res := toneFit(out, 48000, hz)
	return toneResult{gainDB: db(a / amp), spurDBc: db(res * math.Sqrt2 / a)}
}

// TestResamplerQualityVersusLinear is the measured comparison: passband gain
// (droop) and the level of everything that is not the tone (images and
// aliases, dBc) for sine tones, old linear interpolation versus the
// polyphase kernel. The table is in the test log (-v).
func TestResamplerQualityVersusLinear(t *testing.T) {
	cases := []struct {
		rate  int
		tones []float64
		// passband limits for the kernel
		maxDroopDB, maxSpurDBc float64
		passHz                 float64
	}{
		{44100, []float64{100, 1000, 5000, 10000, 15000, 18000, 20000}, 0.15, -70, 15000},
		{22050, []float64{100, 1000, 5000, 7000, 8000, 10000}, 0.15, -70, 7000},
		{16000, []float64{100, 1000, 3000, 5000, 7000}, 0.15, -65, 5000},
		{96000, []float64{1000, 10000, 15000, 18000}, 0.15, -70, 15000},
	}
	for _, c := range cases {
		t.Logf("%d Hz -> 48000 Hz", c.rate)
		t.Logf("  %8s  %14s %14s  %14s %14s", "tone", "linear gain", "kernel gain", "linear spur", "kernel spur")
		for _, hz := range c.tones {
			lin := measureTone(t, c.rate, hz, true)
			fir := measureTone(t, c.rate, hz, false)
			t.Logf("  %6.0fHz  %11.3f dB %11.3f dB  %10.1f dBc %10.1f dBc", hz, lin.gainDB, fir.gainDB, lin.spurDBc, fir.spurDBc)
			if hz <= c.passHz {
				if math.Abs(fir.gainDB) > c.maxDroopDB {
					t.Errorf("%d Hz input, %v Hz tone: kernel gain %.3f dB, want within %.2f dB", c.rate, hz, fir.gainDB, c.maxDroopDB)
				}
				if fir.spurDBc > c.maxSpurDBc {
					t.Errorf("%d Hz input, %v Hz tone: kernel spurs %.1f dBc, want <= %.0f", c.rate, hz, fir.spurDBc, c.maxSpurDBc)
				}
			}
		}
	}
	// Downsampling: a tone above the output Nyquist must be rejected, not
	// aliased into the audible band.
	const amp = 0.5
	for _, hz := range []float64{30000, 40000} {
		in := sineF32(96000, hz, amp, 48000)
		fir := runResampler(t, backend.AudioFormat{Format: backend.F32LE, RateHz: 96000, Channels: 1}, f32Mono(in), 0, 480)
		lin := linearResampleReference(in, 96000, 48000)
		rms := func(y []float32) float64 {
			var s float64
			for _, v := range y[len(y)/8 : len(y)-len(y)/8] {
				s += float64(v) * float64(v)
			}
			return math.Sqrt(s / float64(len(y)-len(y)/4))
		}
		firDB, linDB := db(rms(fir)*math.Sqrt2/amp), db(rms(lin)*math.Sqrt2/amp)
		t.Logf("96000 Hz -> 48000 Hz, %5.0f Hz tone (above output Nyquist): linear alias %6.1f dB, kernel %6.1f dB", hz, linDB, firDB)
		if firDB > -50 {
			t.Errorf("%v Hz tone aliased at %.1f dB through the kernel", hz, firDB)
		}
	}
}

// The same input split into different write pieces and pulled in different
// sizes gives bit-identical output: chunk boundaries are not audio boundaries.
func TestResamplerChunkIndependent(t *testing.T) {
	for _, rate := range []int{44100, 22050, 16000, 96000, 44101} {
		format := backend.AudioFormat{Format: backend.S16LE, RateHz: rate, Channels: 1}
		in := sineF32(rate, 997, 0.6, rate/3)
		for i := range in {
			in[i] += float32(0.2 * math.Sin(float64(i)*0.37))
		}
		pcm := s16Mono(in)
		ref := runResampler(t, format, pcm, 0, 480)
		for _, split := range []struct{ piece, pull int }{{1, 480}, {7, 480}, {441, 480}, {0, 1}, {3, 17}, {0, 480}} {
			got := runResampler(t, format, pcm, split.piece, split.pull)
			// A pull size that does not divide the length pads the last
			// pull with silence; compare the common prefix, which covers at
			// least the exact output timeline.
			exact := (len(in)*48000 + rate - 1) / rate
			if len(got) < exact || len(ref) < exact {
				t.Fatalf("%d Hz split %+v: %d frames (reference %d), want at least %d", rate, split, len(got), len(ref), exact)
			}
			for i := range min(len(got), len(ref)) {
				if math.Float32bits(got[i]) != math.Float32bits(ref[i]) {
					t.Fatalf("%d Hz split %+v: frame %d = %v, want %v", rate, split, i, got[i], ref[i])
				}
			}
		}
	}
}

// Same-rate input bypasses the kernel: output is the decoded input, exactly.
func TestResamplerSameRatePassthrough(t *testing.T) {
	format := backend.AudioFormat{Format: backend.S16LE, RateHz: 48000, Channels: 1}
	in := sineF32(48000, 1234, 0.7, 4800)
	pcm := s16Mono(in)
	out := runResampler(t, format, pcm, 13, 480)
	for i := range 4800 {
		want := float32(int16(uint16(pcm[i*2])|uint16(pcm[i*2+1])<<8)) / 32768
		if out[i] != want {
			t.Fatalf("frame %d = %v, want %v", i, out[i], want)
		}
	}
}

// Every phase has unity DC gain, so a constant passes at its level, and the
// output length is the exact input timeline: no tail lost or duplicated.
func TestResamplerUnityDCAndExactLength(t *testing.T) {
	for _, rate := range []int{44100, 22050, 16000, 8000, 96000, 44101, 11025} {
		k := kernelFor(rate, 48000)
		worst := 0.0
		for p := range k.phases {
			var sum, abs float64
			for _, c := range k.coef[p*k.taps : (p+1)*k.taps] {
				sum += float64(c)
				abs += math.Abs(float64(c))
			}
			if math.Abs(sum-1) > 1e-6 {
				t.Fatalf("%d Hz phase %d DC gain %v", rate, p, sum)
			}
			worst = max(worst, abs)
		}
		// The adversarial bound (sum of |h|) on how far a full-scale input
		// can overshoot; real signals stay far below it (see
		// TestResamplerOvershoot).
		t.Logf("%d Hz: %d taps x %d phases, adversarial peak bound %.3f (%.2f dB)", rate, k.taps, k.phases, worst, db(worst))
		const level = 0.5
		inFrames := rate / 5
		in := make([]float32, inFrames)
		for i := range in {
			in[i] = level
		}
		out := runResampler(t, backend.AudioFormat{Format: backend.F32LE, RateHz: rate, Channels: 1}, f32Mono(in), 0, 1)
		want := (inFrames*48000 + rate - 1) / rate
		if len(out) != want {
			t.Fatalf("%d Hz: %d output frames for %d input frames, want %d", rate, len(out), inFrames, want)
		}
		// Skip the kernel's edges (taps input frames at the output rate).
		edge := k.taps*48000/rate + k.taps
		for i := edge; i < len(out)-edge; i++ {
			if math.Abs(float64(out[i])-level) > 5e-5 { // float32 coefficients: below -86 dB
				t.Fatalf("%d Hz: steady frame %d = %v, want %v", rate, i, out[i], level)
			}
		}
	}
}

// Linear interpolation never exceeded its input range; a band-limited kernel
// reconstructs intersample peaks, so full-scale input with sharp edges can
// exceed full scale slightly. The per-app clamp and the master limiter bound
// it, as they bound any app's own overshoot. This pins how large it gets for
// full-scale square waves and clipped noise at 44.1 kHz.
func TestResamplerOvershoot(t *testing.T) {
	format := backend.AudioFormat{Format: backend.F32LE, RateHz: 44100, Channels: 1}
	peak := func(in []float32) float64 {
		out := runResampler(t, format, f32Mono(in), 0, 480)
		p := 0.0
		for _, v := range out {
			p = max(p, math.Abs(float64(v)))
		}
		return p
	}
	for _, hz := range []float64{100, 1000, 5000} {
		in := sineF32(44100, hz, 1, 44100/2)
		for i, v := range in {
			if v >= 0 {
				in[i] = 1
			} else {
				in[i] = -1
			}
		}
		p := peak(in)
		t.Logf("full-scale %5.0f Hz square: output peak %.3f (%+.2f dBFS)", hz, p, db(p))
		if p > 1.3 {
			t.Errorf("%v Hz square overshoots to %.3f", hz, p)
		}
	}
	clipped := make([]float32, 44100/2)
	rng := testLCG(5)
	for i := range clipped {
		clipped[i] = float32(max(-1, min(1, 3*(rng.uniform()*2-1))))
	}
	p := peak(clipped)
	t.Logf("clipped full-scale noise: output peak %.3f (%+.2f dBFS)", p, db(p))
	if bound := 1.767; p > bound {
		t.Errorf("clipped noise peak %.3f exceeds the kernel's adversarial bound %.3f", p, bound)
	}
}

// BenchmarkResample44k is per second of 44.1 kHz stereo input resampled to
// 48 kHz (100 pulls of 480 frames).
func BenchmarkResample44k(b *testing.B) {
	format := backend.AudioFormat{Format: backend.S16LE, RateHz: 44100, Channels: 2}
	pcm := make([]byte, 44100*4)
	for i := range pcm {
		pcm[i] = byte(i * 31)
	}
	r := newResampler(format, backend.AudioFormat{Format: backend.S16LE, RateHz: 48000, Channels: 2})
	feedFrames := 441 + 2 + r.margin()
	dst := make([]float32, 960)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		src := pcm
		for range 100 {
			need := feedFrames - r.srcFrames()
			if need*4 > len(src) {
				src = pcm
			}
			r.feed(src[:need*4])
			src = src[need*4:]
			r.pull(dst)
		}
	}
}

// BenchmarkResample44kLinear is the old linear interpolation on the same
// second of audio, for the cost comparison.
func BenchmarkResample44kLinear(b *testing.B) {
	in := sineF32(44100, 1000, 0.5, 44100)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Two channels, as the mixer interpolated both.
		linearResampleReference(in, 44100, 48000)
		linearResampleReference(in, 44100, 48000)
	}
}
