//go:build arm64

package oww

// convPackedNEON computes the full eight-channel blocks of one output position
// with the packed kernel (see conv_arm64.s). It does no bounds checking.
//
//go:noescape
func convPackedNEON(dst, src, packed, bias []float32, inC, blocks, w, icStride, tStride int)

// convPacked is the packed convolution entry point. Full channel blocks run in
// assembly; a partial final block (outC not a multiple of convBlock, which the
// bundled model never has) runs in the portable kernel, which Go compiles to
// the same fused multiply-add.
func convPacked(dst, src, packed, bias []float32, inC, outC, w, icStride, tStride int) {
	checkPacked(dst, src, packed, bias, inC, outC, w, icStride, tStride)
	full := outC / convBlock
	if full > 0 {
		convPackedNEON(dst, src, packed, bias, inC, full, w, icStride, tStride)
	}
	if full*convBlock < outC {
		convPackedGo(dst, src, packed, bias, inC, outC, w, icStride, tStride, full)
	}
}

// axpyTail is one step of the generic per-tap path for rows shorter than four
// elements: axpyNEON's scalar tail multiplies and adds separately (FMULS then
// FADDS), so the conversion keeps the product rounded and prevents fusion.
func axpyTail(acc, w, s float32) float32 {
	return acc + float32(w*s)
}
