package sbc

import (
	"encoding/binary"
	"math"
)

// Four-subband synthesis (A2DP specification appendix B, "synthesis filter"),
// in fixed point:
//
//	shift V by 2M = 8 (V holds 20M = 80 values)
//	V[k] = sum_i N[k][i]*S[i],  N[k][i] = cos((i+0.5)(k+2)pi/4),  k = 0..7
//	U[8a+b] = V[16a+b], U[8a+4+b] = V[16a+12+b]  (a = 0..4, b = 0..3)
//	x[j] = sum_i D[j+4i]*U[j+4i],  i = 0..9
//
// D is the 40-tap prototype window. The subband samples arrive from dequant
// scaled by dequantScale (K * 2^15, the Android fixed-point convention the
// 8-subband path also uses). V is kept in int32 with the matrix in Q30 and a
// >>32, so V carries dequantScale/4 per unit; the window folds 1/(that
// scale) and the synthesis gain into Q40 coefficients and accumulates in
// int64, which cannot overflow: |V| < 2^31 and 10 * 2^31 * |D_q| < 2^63.

// proto4 is the specification's Proto_4_40 table (the prototype filter with
// the sign of alternate 2M-sample groups folded in). It is symmetric under
// i -> 40-i up to those signs, which TestSynth4Tables checks.
var proto4 = [40]float64{
	0.00000000e+00, 5.36548976e-04, 1.49188357e-03, 2.73370904e-03,
	3.83720193e-03, 3.89205149e-03, 1.86581691e-03, -3.06012286e-03,
	1.09137620e-02, 2.04385087e-02, 2.88757392e-02, 3.21939290e-02,
	2.58767811e-02, 6.13245186e-03, -2.88217274e-02, -7.76463494e-02,
	1.35593274e-01, 1.94987841e-01, 2.46636662e-01, 2.81828203e-01,
	2.94315332e-01, 2.81828203e-01, 2.46636662e-01, 1.94987841e-01,
	-1.35593274e-01, -7.76463494e-02, -2.88217274e-02, 6.13245186e-03,
	2.58767811e-02, 3.21939290e-02, 2.88757392e-02, 2.04385087e-02,
	-1.09137620e-02, -3.06012286e-03, 1.86581691e-03, 3.89205149e-03,
	3.83720193e-03, 2.73370904e-03, 1.49188357e-03, 5.36548976e-04,
}

// synth4Gain is the window gain of the specification's synthesis (D = -M *
// Proto).
const synth4Gain = -4.0

var (
	synth4Matrix [8][4]int32 // N in Q30
	synth4Window [4][10]int32
	synth4Index  [4][10]uint8 // offsets into V for each window tap
)

func init() { buildSynth4Tables() }

func buildSynth4Tables() {
	for k := 0; k < 8; k++ {
		for i := 0; i < 4; i++ {
			synth4Matrix[k][i] = int32(math.Round(math.Cos((float64(i)+0.5)*(float64(k)+2)*math.Pi/4) * (1 << 30)))
		}
	}
	vScale := float64(dequantScaledOffset) / (1 << 31) * (1 << 15) / 4
	for j := 0; j < 4; j++ {
		for i := 0; i < 10; i++ {
			idx := j + 4*i
			a, b := idx/8, idx%8
			v := 16*a + b
			if b >= 4 {
				v = 16*a + 8 + b
			}
			synth4Index[j][i] = uint8(v)
			synth4Window[j][i] = int32(math.Round(proto4[idx] * synth4Gain / vScale * (1 << 40)))
		}
	}
}

// synthesize4 runs the four-subband filterbank over the frame's blocks and
// writes interleaved S16LE PCM into raw.
func (d *Decoder) synthesize4(raw []byte, sub []int32, blocks, ch int) {
	for blk := 0; blk < blocks; blk++ {
		if d.offset == 0 {
			n := len(d.v4[0])
			copy(d.v4[0][n-72:], d.v4[0][0:72])
			if ch == 2 {
				copy(d.v4[1][n-72:], d.v4[1][0:72])
			}
			d.offset = n - 80
		} else {
			d.offset -= 8
		}
		for c := 0; c < ch; c++ {
			s := (*[4]int32)(sub[(blk*ch+c)*4:])
			v := (*[80]int32)(d.v4[c][d.offset:])
			for k := 0; k < 8; k++ {
				m := &synth4Matrix[k]
				acc := int64(m[0])*int64(s[0]) + int64(m[1])*int64(s[1]) +
					int64(m[2])*int64(s[2]) + int64(m[3])*int64(s[3])
				v[k] = int32(acc >> 32)
			}
			for j := 0; j < 4; j++ {
				w, ix := &synth4Window[j], &synth4Index[j]
				var acc int64
				for i := 0; i < 10; i++ {
					acc += int64(w[i]) * int64(v[ix[i]])
				}
				x := int32((acc + 1<<39) >> 40)
				o := 2 * (blk*4*ch + j*ch + c)
				binary.LittleEndian.PutUint16(raw[o:], uint16(int16(clip16(x))))
			}
		}
	}
}
