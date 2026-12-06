package oww

import "math"

// Frontend constants, matching the reference pipeline.
const (
	SampleRate   = 16000
	FFTSize      = 512
	Hop          = 160
	MelBins      = 32
	WindowLength = 400
	WindowOffset = 56 // centred Hann-400 inside the 512-point frame
)

// Mel computes 32-bin log-mel frames from a 16 kHz mono stream.
type Mel struct {
	weights []float32 // 257 x 32 filterbank, dense: the reference layout
	bands   [MelBins]melBand

	window [FFTSize]float64
	cosTbl [FFTSize / 2]float64
	sinTbl [FFTSize / 2]float64
	bitrev [FFTSize]int

	pending []float64
	re      [FFTSize]float64
	im      [FFTSize]float64
	power   [FFTSize/2 + 1]float32
}

// NewMel builds a frontend from the embedded filterbank.
func NewMel(a *Assets) (*Mel, error) {
	w, ok := a.Tensor("melW")
	if !ok {
		return nil, ErrMissingWeights
	}
	if len(w) != (FFTSize/2+1)*MelBins {
		return nil, ErrMissingWeights
	}
	m := &Mel{weights: w}
	m.bands = melBands(w)
	for i := 0; i < WindowLength; i++ {
		m.window[WindowOffset+i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(WindowLength))
	}
	for i := 0; i < FFTSize/2; i++ {
		theta := -2 * math.Pi * float64(i) / FFTSize
		m.cosTbl[i] = math.Cos(theta)
		m.sinTbl[i] = math.Sin(theta)
	}
	bits := 9 // log2(512)
	for i := 0; i < FFTSize; i++ {
		r := 0
		for b := 0; b < bits; b++ {
			r = (r << 1) | ((i >> b) & 1)
		}
		m.bitrev[i] = r
	}
	return m, nil
}

// Reset clears buffered audio.
func (m *Mel) Reset() { m.pending = m.pending[:0] }

// Feed appends PCM samples as raw int16 magnitudes, matching the reference
// pipeline, and returns the mel frames completed by this call. The frames of
// one call share one backing array; each is capped at MelBins, so appending to
// one cannot overwrite the next.
func (m *Mel) Feed(samples []float64) [][]float32 {
	flat := m.appendFrames(nil, samples)
	if len(flat) == 0 {
		return nil
	}
	frames := make([][]float32, len(flat)/MelBins)
	for i := range frames {
		frames[i] = flat[i*MelBins : (i+1)*MelBins : (i+1)*MelBins]
	}
	return frames
}

// appendFrames appends samples and then every completed frame to dst,
// MelBins values each, without a per-frame allocation.
func (m *Mel) appendFrames(dst []float32, samples []float64) []float32 {
	m.pending = append(m.pending, samples...)
	return m.drain(dst)
}

// appendPCM is appendFrames for 16-bit PCM: the streaming frontend's input
// goes straight into the analysis buffer as raw int16 magnitudes.
func (m *Mel) appendPCM(dst []float32, samples []int16) []float32 {
	for _, s := range samples {
		m.pending = append(m.pending, float64(s))
	}
	return m.drain(dst)
}

// drain appends every complete frame in the analysis buffer to dst and keeps
// the samples a later frame still overlaps.
func (m *Mel) drain(dst []float32) []float32 {
	consumed := 0
	for len(m.pending)-consumed >= FFTSize {
		dst = m.frame(dst, m.pending[consumed:consumed+FFTSize])
		consumed += Hop
	}
	// Retain the backing buffer rather than slicing away its capacity on every
	// 10 ms hop, which otherwise reallocates the capture history each feed.
	m.pending = m.pending[:copy(m.pending, m.pending[consumed:])]
	return dst
}

// frame computes one mel frame (Hann window, real FFT, power, filterbank, dB)
// and appends its MelBins values to dst.
func (m *Mel) frame(dst []float32, block []float64) []float32 {
	for i := 0; i < FFTSize; i++ {
		v := block[i] * m.window[i]
		m.re[m.bitrev[i]] = v
		m.im[m.bitrev[i]] = 0
	}
	// Iterative radix-2 FFT.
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
	power := m.power[:]
	var total float32
	for i := range power {
		p := float32(m.re[i]*m.re[i] + m.im[i]*m.im[i])
		power[i] = p
		total += p
	}
	// Inf-Inf and NaN-NaN are NaN, so this holds exactly when every power is
	// finite (and their sum did not overflow) — always, for int16 input.
	finite := total-total == 0
	for j := 0; j < MelBins; j++ {
		var sum float32
		if finite {
			b := &m.bands[j]
			p := power[b.lo : b.lo+len(b.w)]
			for i, w := range b.w {
				sum += p[i] * w
			}
		} else {
			for i := 0; i < len(power); i++ {
				sum += power[i] * m.weights[i*MelBins+j]
			}
		}
		if sum < 1e-10 {
			sum = 1e-10
		}
		// 10*log10(mel) then the reference melspec_transform: /10 + 2.
		db := 10 * math.Log10(float64(sum))
		dst = append(dst, float32(db/10+2))
	}
	return dst
}

// melBand is one filter's support: the weights from its first to its last
// non-zero bin, contiguous, starting at FFT bin lo.
//
// Summing only the support gives bit-identical results to the dense 257-term
// sum. Both loops add the same products in the same ascending bin order with
// the same expression (so the compiler makes the same fused multiply-add
// choice), and every skipped term is power*0 with a finite, non-negative power
// and a zero weight, i.e. exactly +0 (or -0 for a -0 weight). The sum starts
// at +0 and can never be -0 (an exact zero sum of non-negative products rounds
// to +0), and s + ±0 == s for every s that is not -0, so dropping those terms
// changes no bit — with or without fusion, since fma(p, 0, s) == s + 0. The
// argument needs every power to be finite (Inf*0 and NaN*0 are NaN, which the
// dense sum would propagate); frame checks that and keeps the dense sum for
// any other frame, which int16 input can never produce. 229 of the bundled
// filterbank's 8224 weights are non-zero.
type melBand struct {
	lo int
	w  []float32
}

func melBands(dense []float32) [MelBins]melBand {
	var bands [MelBins]melBand
	const bins = FFTSize/2 + 1
	for j := range bands {
		lo, hi := -1, -1
		for i := 0; i < bins; i++ {
			if dense[i*MelBins+j] != 0 {
				if lo < 0 {
					lo = i
				}
				hi = i
			}
		}
		if lo < 0 {
			continue // an all-zero filter sums to +0, like the dense loop
		}
		w := make([]float32, hi-lo+1)
		for i := range w {
			w[i] = dense[(lo+i)*MelBins+j]
		}
		bands[j] = melBand{lo: lo, w: w}
	}
	return bands
}
