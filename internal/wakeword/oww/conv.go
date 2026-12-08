package oww

import "math"

// The embedding network spends almost all of its time in two convolution
// shapes: 3x1 over time (kh=3, kw=1, no padding) and 1x3 over frequency (kh=1,
// kw=3, one padded bin on each side). Both are evaluated by one packed kernel
// that vectorises across OUTPUT CHANNELS: channel counts are 24..96, while the
// frequency axis shrinks to 4 and 2 bins in the deep layers, so a kernel that
// vectorises across frequency degenerates to scalar code exactly where most of
// the multiply-adds are.
//
// Packed weight layout: [ocBlock][ic][tap][convBlock]. A block covers convBlock
// output channels (zero-padded past outC), and for one (ic, tap) the block's
// weights are contiguous, so a kernel streams them with sequential loads and
// keeps one accumulator per (bin, four channels): many independent dependency
// chains instead of one.
//
// Accumulation order. For every output value the kernels compute
//
//	acc = bias[oc]
//	for ic: for tap 0..2: acc += w[oc][ic][tap] * in(ic, tap, x)
//
// which is the order of the original per-channel kernels (bias, then input
// channel, then tap). Only the loop nest around independent outputs changes,
// so each output sees the same operations in the same order; with the same
// fused/unfused choice (see conv_arm64.go and conv_other.go) the results are
// bit-identical to the previous implementation.
//
// Frequency padding. The original kernels skip the taps that fall outside the
// row. The packed kernel instead reads an explicit zero, i.e. it adds w*0. That
// is exact: w is finite, so w*0 is ±0 and acc+(±0) == acc for every acc except
// acc == -0, where -0 + +0 gives +0. A running sum that starts from a bias that
// is not -0 can never become -0 (an exact zero sum rounds to +0, and +0 + -0 is
// +0), so packing a frequency layer requires a bias without -0 entries and
// finite weights; packConv checks both, and a layer that fails stays on the
// generic path.

// convBlock is the number of output channels in one packed weight block.
const convBlock = 8

// packedKind identifies which packed kernel a convolution layer uses.
type packedKind uint8

const (
	packedNone packedKind = iota
	packedTime            // kh=3, kw=1, no padding
	packedFreq            // kh=1, kw=3, one padded bin each side
)

// packableShape reports which packed kernel, if any, handles a convolution of
// this geometry. The bias must be present: the kernels start from it.
func packableShape(kh, kw, pt, pb, pl, pr, in, out int, hasBias bool) packedKind {
	if !hasBias || pt != 0 || pb != 0 || in <= 0 || out <= 0 {
		return packedNone
	}
	switch {
	case kh == 3 && kw == 1 && pl == 0 && pr == 0:
		return packedTime
	case kh == 1 && kw == 3 && pl == 1 && pr == 1:
		return packedFreq
	}
	return packedNone
}

// packConv repacks [oc][ic][3] weights into the blocked layout. It returns nil
// when the exactness conditions above do not hold for this layer.
func packConv(kind packedKind, weights, bias []float32, in, out int) []float32 {
	if kind == packedNone || len(weights) != out*in*3 || len(bias) != out {
		return nil
	}
	for _, w := range weights {
		if math.IsInf(float64(w), 0) || math.IsNaN(float64(w)) {
			return nil
		}
	}
	if kind == packedFreq {
		for _, b := range bias {
			if math.Float32bits(b) == 0x80000000 { // -0
				return nil
			}
		}
	}
	blocks := (out + convBlock - 1) / convBlock
	p := make([]float32, blocks*in*3*convBlock)
	for oc := range out {
		b, j := oc/convBlock, oc%convBlock
		for ic := range in {
			for t := range 3 {
				p[((b*in+ic)*3+t)*convBlock+j] = weights[(oc*in+ic)*3+t]
			}
		}
	}
	return p
}

// convTimePacked computes every output channel of one output position of a
// time convolution. src starts at the first of the three source positions;
// each position holds inC rows of w bins.
func convTimePacked(dst, src, packed, bias []float32, inC, outC, w int) {
	convPacked(dst, src, packed, bias, inC, outC, w, w, inC*w)
}

// convFreqPacked computes every output channel of one output position of a
// frequency convolution. src holds inC rows of w bins; scratch must hold at
// least inC*(w+2) floats and receives the zero-padded rows.
func convFreqPacked(dst, src, packed, bias, scratch []float32, inC, outC, w int) {
	stride := w + 2
	pad := scratch[:inC*stride]
	for ic := range inC {
		row := pad[ic*stride : (ic+1)*stride]
		row[0] = 0
		copy(row[1:], src[ic*w:(ic+1)*w])
		row[w+1] = 0
	}
	convPacked(dst, pad, packed, bias, inC, outC, w, stride, 1)
}

// convPackedGo is the portable packed kernel for output-channel blocks
// [fromBlock, ceil(outC/convBlock)). Output (oc, x) reads in(ic, tap, x) at
// src[ic*icStride + tap*tStride + x]. The arithmetic is written as
// acc += w*s, the same expression the original portable axpy used, so the
// compiler makes the same fused/unfused choice for it on every architecture.
func convPackedGo(dst, src, packed, bias []float32, inC, outC, w, icStride, tStride, fromBlock int) {
	const k = 3 * convBlock
	for b := fromBlock; b*convBlock < outC; b++ {
		wb := packed[b*inC*k : (b+1)*inC*k]
		oc0 := b * convBlock
		n := min(convBlock, outC-oc0)
		for x := range w {
			var acc [convBlock]float32
			copy(acc[:n], bias[oc0:oc0+n])
			for ic := range inC {
				p := src[ic*icStride+x:]
				wic := wb[ic*k : ic*k+k]
				for t := range 3 {
					s := p[t*tStride]
					wt := wic[t*convBlock : t*convBlock+convBlock]
					for j := range acc {
						acc[j] += wt[j] * s
					}
				}
			}
			for j := range n {
				dst[(oc0+j)*w+x] = acc[j]
			}
		}
	}
}

// checkPacked validates the slice bounds the packed kernels rely on. The
// assembly kernel does no bounds checking of its own.
func checkPacked(dst, src, packed, bias []float32, inC, outC, w, icStride, tStride int) {
	blocks := (outC + convBlock - 1) / convBlock
	if inC <= 0 || outC <= 0 || w <= 0 ||
		len(dst) < outC*w || len(bias) < outC ||
		len(packed) < blocks*inC*3*convBlock ||
		len(src) < (inC-1)*icStride+2*tStride+w {
		panic("oww: packed convolution bounds")
	}
}

// convTimeNarrowNoBias evaluates a bias-free time convolution whose output is
// narrower than four bins (the final 96x96x3 layer runs at one bin). The
// original code sent these through the generic per-tap path, one axpy call of
// one to three elements per (oc, ic, tap); this does the same arithmetic in
// the same order — acc starts at 0, then (ic, ky) with zero weights skipped,
// using axpyTail's fused/unfused choice — without the per-tap call, and runs
// four output channels side by side as independent dependency chains.
func convTimeNarrowNoBias(dst, src, weights []float32, inC, outC, w int) {
	k := inC * 3
	for x := range w {
		oc := 0
		for ; oc+4 <= outC; oc += 4 {
			w0 := weights[oc*k : oc*k+k]
			w1 := weights[(oc+1)*k : (oc+1)*k+k]
			w2 := weights[(oc+2)*k : (oc+2)*k+k]
			w3 := weights[(oc+3)*k : (oc+3)*k+k]
			var a0, a1, a2, a3 float32
			for ic := range inC {
				for ky := range 3 {
					s := src[(ky*inC+ic)*w+x]
					i := ic*3 + ky
					if v := w0[i]; v != 0 {
						a0 = axpyTail(a0, v, s)
					}
					if v := w1[i]; v != 0 {
						a1 = axpyTail(a1, v, s)
					}
					if v := w2[i]; v != 0 {
						a2 = axpyTail(a2, v, s)
					}
					if v := w3[i]; v != 0 {
						a3 = axpyTail(a3, v, s)
					}
				}
			}
			dst[oc*w+x] = a0
			dst[(oc+1)*w+x] = a1
			dst[(oc+2)*w+x] = a2
			dst[(oc+3)*w+x] = a3
		}
		for ; oc < outC; oc++ {
			woc := weights[oc*k : oc*k+k]
			var acc float32
			for ic := range inC {
				for ky := range 3 {
					if v := woc[ic*3+ky]; v != 0 {
						acc = axpyTail(acc, v, src[(ky*inC+ic)*w+x])
					}
				}
			}
			dst[oc*w+x] = acc
		}
	}
}
