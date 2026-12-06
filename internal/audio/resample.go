package audio

import (
	"encoding/binary"
	"math"

	"capsulad/internal/backend"
)

// resampler converts one playback stream to interleaved stereo float32 at the
// mixer rate. It is a bounded stage, not a second queue: it holds only the
// input frames the next pull needs plus the interpolation history, decoded
// straight from the stream's byte queue into a buffer whose capacity is fixed
// when the stream opens. Nothing on the per-tick path allocates.
//
// The input timeline is exact rational arithmetic: output frame k sits at
// input position k*in/out, kept as an integer frame index plus a numerator
// over den = out/gcd(in, out), so no drift accumulates and no per-sample
// division is needed.
type resampler struct {
	in   backend.AudioFormat
	same bool
	// half is the interpolation lookahead in frames; the kernel reads frames
	// cur-(half-1) .. cur+half around the current position.
	half int

	buf []float32 // interleaved stereo input frames
	n   int       // frames held in buf
	cur int       // buf frame index of the current integer input position
	q   int       // fractional position numerator, [0, den)
	den int
	// The input advance per output frame is stepInt + stepFrac/den.
	stepInt, stepFrac int

	// eof marks a half-closed stream: zero padding stands in for the missing
	// lookahead, and outputs are produced only for positions before end.
	eof bool
	end int
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// newResampler sizes the stage for pulls of at most maxOut output frames.
func newResampler(in, out backend.AudioFormat, maxOut int) *resampler {
	r := &resampler{in: in, same: in.RateHz == out.RateHz}
	capFrames := maxOut
	if !r.same && in.RateHz > 0 && out.RateHz > 0 {
		g := gcd(in.RateHz, out.RateHz)
		num := in.RateHz / g
		r.den = out.RateHz / g
		r.stepInt, r.stepFrac = num/r.den, num%r.den
		r.half = 1
		// History, a skipped frame left over from the previous pull's last
		// step, the advance over one pull, lookahead, and the eof padding.
		capFrames = (r.half - 1) + r.stepInt + 1 + maxOut*num/r.den + 3 + 2*r.half
	}
	r.buf = make([]float32, capFrames*2)
	r.reset()
	return r
}

func (r *resampler) history() int {
	if r.same {
		return 0
	}
	return r.half - 1
}

// reset drops all buffered input and restarts the timeline, as after FLUSH.
func (r *resampler) reset() {
	h := r.history()
	clear(r.buf[:h*2])
	r.n, r.cur, r.q = h, h, 0
	r.eof, r.end = false, 0
}

// need reports how many more input frames are required before a pull of nOut
// frames can be served entirely from real input.
func (r *resampler) need(nOut int) int {
	if r.eof || nOut <= 0 {
		return 0
	}
	if r.same {
		return max(0, nOut-r.n)
	}
	step := int64(r.stepInt)*int64(r.den) + int64(r.stepFrac)
	last := r.cur + int((int64(r.q)+int64(nOut-1)*step)/int64(r.den))
	required := last + r.half + 1
	return max(0, min(required, len(r.buf)/2-r.half)-r.n)
}

// write decodes whole input frames from pcm into the stage and returns how
// many frames it took; it never takes more than the free capacity.
func (r *resampler) write(pcm []byte) int {
	if r.eof {
		return 0
	}
	free := len(r.buf)/2 - r.n
	if !r.same {
		free -= r.half // keep room for the eof padding
	}
	frames := decodeInto(r.buf[r.n*2:(r.n+max(free, 0))*2], pcm, r.in)
	r.n += frames
	return frames
}

// finish marks the end of input: the remaining positions are produced with
// zero padding in place of the missing lookahead, then drained reports true.
func (r *resampler) finish() {
	if r.eof {
		return
	}
	r.eof = true
	r.end = r.n
	if !r.same {
		clear(r.buf[r.n*2 : (r.n+r.half)*2])
		r.n += r.half
	}
}

// drained reports that a finished stream has produced every output frame.
func (r *resampler) drained() bool {
	if !r.eof {
		return false
	}
	if r.same {
		return r.n == 0
	}
	return r.cur >= r.end
}

// pull fills dst (interleaved stereo) with the next output frames. Positions
// whose input has not arrived yet are silence: an underrun inserts a gap and
// the timeline resumes where it stopped, it is never skipped.
func (r *resampler) pull(dst []float32) {
	nOut := len(dst) / 2
	if r.same {
		k := min(r.n, nOut)
		copy(dst, r.buf[:k*2])
		clear(dst[k*2:])
		copy(r.buf, r.buf[k*2:r.n*2])
		r.n -= k
		return
	}
	i := 0
	for ; i < nOut; i++ {
		if r.cur+r.half >= r.n || (r.eof && r.cur >= r.end) {
			break
		}
		frac := float64(r.q) / float64(r.den)
		a := r.buf[r.cur*2:]
		dst[i*2] = float32(float64(a[0])*(1-frac) + float64(a[2])*frac)
		dst[i*2+1] = float32(float64(a[1])*(1-frac) + float64(a[3])*frac)
		r.q += r.stepFrac
		r.cur += r.stepInt
		if r.q >= r.den {
			r.q -= r.den
			r.cur++
		}
	}
	clear(dst[i*2:])
	// Keep only the history the next position needs. The copy is bounded by
	// the stage capacity (one pull plus the kernel), not by the stream queue.
	if drop := min(r.cur-r.history(), r.n); drop > 0 {
		copy(r.buf, r.buf[drop*2:r.n*2])
		r.n -= drop
		r.cur -= drop
		r.end -= drop
	}
}

// decodeInto converts whole interleaved input frames to float32 stereo in
// dst and returns the number of frames written (bounded by both buffers). The
// mixer's input domain is bounded: 16-bit samples are in [-1, 1) by
// construction, while float32 samples outside [-1, 1] are silently clamped
// (not rejected, so benign overshoot keeps playing) and non-finite samples
// become silence. The clamp is a contract, not a convenience: the master
// volume is applied after this decode, so without it an app could exceed the
// configured ceiling simply by writing large float samples.
func decodeInto(dst []float32, pcm []byte, format backend.AudioFormat) int {
	channels := format.Channels
	if channels <= 0 {
		return 0
	}
	if format.Format == backend.F32LE {
		frameBytes := 4 * channels
		n := min(len(pcm)/frameBytes, len(dst)/2)
		for i := range n {
			base := i * frameBytes
			l := decodeF32Sample(binary.LittleEndian.Uint32(pcm[base:]))
			r := l
			if channels > 1 {
				r = decodeF32Sample(binary.LittleEndian.Uint32(pcm[base+4:]))
			}
			dst[i*2] = l
			dst[i*2+1] = r
		}
		return n
	}
	frameBytes := 2 * channels
	n := min(len(pcm)/frameBytes, len(dst)/2)
	for i := range n {
		base := i * frameBytes
		l := float32(int16(binary.LittleEndian.Uint16(pcm[base:]))) / 32768
		r := l
		if channels > 1 {
			r = float32(int16(binary.LittleEndian.Uint16(pcm[base+2:]))) / 32768
		}
		dst[i*2] = l
		dst[i*2+1] = r
	}
	return n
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
