package audio

import (
	"encoding/binary"
	"math"
	"slices"
	"sync"

	"capsulad/internal/backend"
)

// resampler converts an arbitrary PCM stream to interleaved stereo float32 at
// the mixer rate. Input at the mixer rate is a passthrough. Other rates go
// through a polyphase windowed-sinc kernel (see polyphaseKernel), whose
// images and passband droop are far below the linear interpolation it
// replaces.
//
// The input timeline is exact rational arithmetic: output frame k sits at
// input position k*in/out, kept as an integer frame index plus a numerator
// over den = out/gcd(in, out), so no drift accumulates and the output does
// not depend on how the input was chunked. The kernel is centred on the
// output position, so the timeline has no delay; it reads half-1 frames of
// history (silence before the first frame) and half frames ahead. finish
// supplies that lookahead as silence once the input has ended, so a
// half-closed stream plays every frame.
type resampler struct {
	in      backend.AudioFormat
	outRate int
	src     []float32 // interleaved stereo at the input rate

	// Kernel path only (kernel != nil).
	kernel            *polyphaseKernel
	half              int
	den               int
	stepInt, stepFrac int
	phaseMul          uint64
	cur, q            int // position of the next output: src frame cur + q/den
	// end is the number of real frames in src after finish (the rest is the
	// silent lookahead), or -1 while input may still arrive.
	end int
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func newResampler(in, out backend.AudioFormat) *resampler {
	r := &resampler{in: in, outRate: out.RateHz, end: -1}
	if in.RateHz > 0 && out.RateHz > 0 && in.RateHz != out.RateHz {
		g := gcd(in.RateHz, out.RateHz)
		num := in.RateHz / g
		r.den = out.RateHz / g
		r.stepInt, r.stepFrac = num/r.den, num%r.den
		r.kernel = kernelFor(in.RateHz, out.RateHz)
		r.half = r.kernel.taps / 2
		// phase = q*phases/den, as a multiply and shift: exact when the
		// table has one phase per timeline position (den <= maxPhases).
		r.phaseMul = (uint64(r.kernel.phases) << 32) / uint64(r.den)
	}
	return r
}

func (r *resampler) srcFrames() int { return len(r.src) / 2 }

// margin is how many input frames beyond one quantum the kernel keeps around
// the read position (history and lookahead); the feeder adds it to the
// frames it supplies per tick.
func (r *resampler) margin() int {
	if r.kernel == nil {
		return 0
	}
	return 2 * r.half
}

// pending reports the input frames the next pull can play: zero means it
// has no audio, only kernel history, padding, or frames still waiting for
// their lookahead (a starved live stream), so the mixer writes nothing.
func (r *resampler) pending() int {
	if r.kernel == nil {
		return r.srcFrames()
	}
	if r.end >= 0 {
		return max(r.end-r.cur, 0)
	}
	return max(r.srcFrames()-r.half-r.cur, 0)
}

// finish marks the end of input: the kernel's lookahead past the last frame
// is supplied as silence, so the tail plays out. It is idempotent.
func (r *resampler) finish() {
	if r.kernel == nil || r.end >= 0 {
		return
	}
	r.end = r.srcFrames()
	if r.end > 0 {
		n := len(r.src)
		r.src = slices.Grow(r.src, 2*r.half)[:n+2*r.half]
		clear(r.src[n:])
	}
}

// drained reports that every input frame has been played.
func (r *resampler) drained() bool {
	if r.kernel == nil {
		return r.srcFrames() == 0
	}
	return r.end >= 0 && r.cur >= r.end
}

func (r *resampler) reset() {
	r.src = r.src[:0]
	r.cur, r.q, r.end = 0, 0, -1
}

func (r *resampler) feed(pcm []byte) {
	if len(pcm) == 0 || r.in.RateHz <= 0 || r.outRate <= 0 {
		return
	}
	if r.end >= 0 {
		// Input resumed after finish: drop the silent lookahead.
		r.src, r.end = r.src[:r.end*2], -1
	}
	r.src = appendStereo(r.src, pcm, r.in)
}

func (r *resampler) pull(out []float32) {
	n := len(out) / 2
	clear(out)
	if r.kernel == nil {
		avail := n
		if avail > r.srcFrames() {
			avail = r.srcFrames()
		}
		copy(out, r.src[:avail*2])
		copy(r.src, r.src[avail*2:])
		r.src = r.src[:(r.srcFrames()-avail)*2]
		return
	}
	frames := r.srcFrames()
	taps := r.kernel.taps
	for i := 0; i < n; i++ {
		// An output needs its whole lookahead; a starved live stream waits
		// with its position and history intact instead of guessing.
		if r.cur+r.half >= frames || (r.end >= 0 && r.cur >= r.end) {
			break
		}
		phase := int((uint64(r.q) * r.phaseMul) >> 32)
		coef := r.kernel.coef[phase*taps : phase*taps+taps]
		first := r.cur - r.half + 1
		var left, right float32
		if first >= 0 {
			a := r.src[first*2 : (r.cur+r.half+1)*2]
			// Two partial sums per channel halve the serial multiply-add
			// chain; the order is fixed, so output stays deterministic.
			var l0, l1, r0, r1 float32
			for k := 0; k+1 < len(coef); k += 2 {
				c0, c1 := coef[k], coef[k+1]
				x := a[2*k : 2*k+4 : 2*k+4]
				l0 += c0 * x[0]
				r0 += c0 * x[1]
				l1 += c1 * x[2]
				r1 += c1 * x[3]
			}
			left, right = l0+l1, r0+r1
		} else {
			// The first outputs of a stream: history before frame 0 is
			// silence. Same summation order as the fast path.
			var l0, l1, r0, r1 float32
			for k := 0; k+1 < len(coef); k += 2 {
				var x0, x1, x2, x3 float32
				if j := first + k; j >= 0 {
					x0, x1 = r.src[2*j], r.src[2*j+1]
				}
				if j := first + k + 1; j >= 0 {
					x2, x3 = r.src[2*j], r.src[2*j+1]
				}
				l0 += coef[k] * x0
				r0 += coef[k] * x1
				l1 += coef[k+1] * x2
				r1 += coef[k+1] * x3
			}
			left, right = l0+l1, r0+r1
		}
		out[i*2], out[i*2+1] = left, right
		r.q += r.stepFrac
		r.cur += r.stepInt
		if r.q >= r.den {
			r.q -= r.den
			r.cur++
		}
	}
	// Keep the kernel's history before the read position, drop the rest.
	if drop := min(r.cur-(r.half-1), frames); drop > 0 {
		copy(r.src, r.src[drop*2:])
		r.src = r.src[:(frames-drop)*2]
		r.cur -= drop
		if r.end >= 0 {
			r.end = max(r.end-drop, 0)
		}
	}
}

// Polyphase windowed-sinc kernel. Every non-48 kHz source (44.1 kHz A2DP,
// most radio, AirPlay) passes through it, so it replaces the linear
// interpolation whose images and high-frequency droop were audible. The
// parameters are fixed: they define the playback sound, not a tuning knob.
const (
	// resampleTaps is the kernel length when upsampling; downsampling widens
	// it in proportion to the ratio (up to resampleMaxTaps) so the transition
	// band stays the same fraction of the output band.
	resampleTaps    = 16
	resampleMaxTaps = 64
	// resampleCutoff is the -6 dB point as a fraction of the lower Nyquist
	// rate, and resampleBeta the Kaiser window shape; see the measured
	// comparison in resample_quality_test.go.
	resampleCutoff = 0.90
	resampleBeta   = 7.0
	// resampleMaxPhases bounds the table. A ratio whose timeline needs more
	// positions (an unusual rate such as 44101 Hz) uses the nearest-lower of
	// this many phases, a timing error below 1/1024 frame.
	resampleMaxPhases = 1024
	// resampleCacheSize bounds the shared tables; streams at other rate pairs
	// get a private table.
	resampleCacheSize = 8
)

// polyphaseKernel holds phases x taps float32 coefficients, one contiguous
// row per fractional position, each row normalized to unity DC gain.
type polyphaseKernel struct {
	taps, phases int
	coef         []float32
}

var kernelCache struct {
	sync.Mutex
	tables map[[2]int]*polyphaseKernel
}

// kernelFor returns the read-only table for one rate pair, shared between
// streams so a cue does not rebuild it on every open.
func kernelFor(in, out int) *polyphaseKernel {
	key := [2]int{in, out}
	kernelCache.Lock()
	k := kernelCache.tables[key]
	kernelCache.Unlock()
	if k != nil {
		return k
	}
	k = buildKernel(in, out, resampleTaps, resampleCutoff, resampleBeta)
	kernelCache.Lock()
	defer kernelCache.Unlock()
	if kernelCache.tables == nil {
		kernelCache.tables = map[[2]int]*polyphaseKernel{}
	}
	if existing := kernelCache.tables[key]; existing != nil {
		return existing
	}
	if len(kernelCache.tables) < resampleCacheSize {
		kernelCache.tables[key] = k
	}
	return k
}

func buildKernel(in, out, baseTaps int, cutoff, beta float64) *polyphaseKernel {
	ratio := float64(in) / float64(out)
	taps := baseTaps
	fc := cutoff * 0.5 // cycles per input sample
	if ratio > 1 {
		taps = int(math.Ceil(float64(baseTaps)*ratio/2)) * 2
		fc /= ratio
	}
	taps = min(taps, resampleMaxTaps)
	phases := out / gcd(in, out)
	phases = min(phases, resampleMaxPhases)
	k := &polyphaseKernel{taps: taps, phases: phases, coef: make([]float32, phases*taps)}
	half := taps / 2
	i0beta := besselI0(beta)
	row := make([]float64, taps)
	for p := range phases {
		frac := float64(p) / float64(phases)
		var sum float64
		for j := range taps {
			// Distance from the output position to input frame cur-(half-1)+j.
			x := float64(j-(half-1)) - frac
			v := 2 * fc * sinc(2*fc*x)
			t := x / float64(half)
			if t <= -1 || t >= 1 {
				v = 0
			} else {
				v *= besselI0(beta*math.Sqrt(1-t*t)) / i0beta
			}
			row[j] = v
			sum += v
		}
		for j := range taps {
			k.coef[p*taps+j] = float32(row[j] / sum)
		}
	}
	return k
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// besselI0 is the zeroth-order modified Bessel function of the first kind,
// by its power series (converges quickly for the window's arguments).
func besselI0(x float64) float64 {
	sum, term := 1.0, 1.0
	for k := 1; k < 64; k++ {
		term *= (x / (2 * float64(k))) * (x / (2 * float64(k)))
		sum += term
		if term < sum*1e-17 {
			break
		}
	}
	return sum
}

// decodeStereo converts one interleaved input frame to float32 stereo. The
// mixer's input domain is bounded: 16-bit samples are in [-1, 1) by
// construction, while float32 samples outside [-1, 1] are silently clamped
// (not rejected, so benign overshoot keeps playing) and non-finite samples
// become silence. The clamp is a contract, not a convenience: the master
// volume is applied after this decode, so without it an app could exceed the
// configured ceiling simply by writing large float samples.
func appendStereo(dst []float32, pcm []byte, format backend.AudioFormat) []float32 {
	channels := format.Channels
	if channels <= 0 {
		return dst
	}
	if format.Format == backend.F32LE {
		frameBytes := 4 * channels
		n := len(pcm) / frameBytes
		start := len(dst)
		dst = slices.Grow(dst, n*2)[:start+n*2]
		out := dst[start:]
		for i := range n {
			base := i * frameBytes
			l := decodeF32Sample(binary.LittleEndian.Uint32(pcm[base:]))
			r := l
			if channels > 1 {
				r = decodeF32Sample(binary.LittleEndian.Uint32(pcm[base+4:]))
			}
			out[i*2] = l
			out[i*2+1] = r
		}
		return dst
	}
	frameBytes := 2 * channels
	n := len(pcm) / frameBytes
	start := len(dst)
	dst = slices.Grow(dst, n*2)[:start+n*2]
	out := dst[start:]
	for i := range n {
		base := i * frameBytes
		l := float32(int16(binary.LittleEndian.Uint16(pcm[base:]))) / 32768
		r := l
		if channels > 1 {
			r = float32(int16(binary.LittleEndian.Uint16(pcm[base+2:]))) / 32768
		}
		out[i*2] = l
		out[i*2+1] = r
	}
	return dst
}

// decodeF32Sample bounds one little-endian float32 sample to the mixer's
// [-1, 1] domain. The exponent test catches NaN and both infinities with one
// mask, before any comparison can observe them.
func decodeF32Sample(bits uint32) float32 {
	if bits&0x7f800000 == 0x7f800000 {
		return 0
	}
	v := math.Float32frombits(bits)
	if v > 1 {
		return 1
	}
	if v < -1 {
		return -1
	}
	return v
}
