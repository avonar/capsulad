//go:build !arm64

package oww

// convPacked is the packed convolution entry point; non-arm64 builds use the
// portable kernel for every block.
func convPacked(dst, src, packed, bias []float32, inC, outC, w, icStride, tStride int) {
	checkPacked(dst, src, packed, bias, inC, outC, w, icStride, tStride)
	convPackedGo(dst, src, packed, bias, inC, outC, w, icStride, tStride, 0)
}

// axpyTail is one step of the generic per-tap path: the portable axpy computes
// dst[i] += w*src[i], so this uses the same expression.
func axpyTail(acc, w, s float32) float32 {
	return acc + w*s
}
