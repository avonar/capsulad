package oww

// Every convolution in the exported network is followed by the same pair of
// pointwise layers: leaky-relu (alpha) and a clamp floor ("max"). The reference
// in embed.go applies them as two passes with a data-dependent branch per value
// and per pass; on audio the sign of a pre-activation is close to random, so
// those branches mispredict constantly. leakyClamp applies the pair in one pass,
// on arm64 as NEON compares and bit selects with no branch on the data:
//
//	r = v < 0     ? v*alpha : v
//	r = r < floor ? floor   : r
//
// which is exactly the two reference passes in sequence (the first pass's
// output is the second pass's input). Both comparisons are false for NaN, so a
// NaN keeps its exact bits (payload and sign, signalling or quiet), and v*alpha
// is only selected for values that are negative, so -0 stays -0. Selecting
// instead of multiplying means a NaN is never passed through arithmetic that
// could quieten it. The one multiply is the same single-precision IEEE multiply
// the reference performs (round to nearest, gradual underflow: Go never enables
// flush-to-zero), so denormal products are identical as well.

// leakyClampGo is the portable fused activation: one pass instead of two, but
// Go still compiles the two selects to branches. Non-arm64 builds use it for
// everything, arm64 only for a remainder shorter than one vector.
func leakyClampGo(data []float32, alpha, floor float32) {
	for i, v := range data {
		r := v
		if v < 0 {
			r = v * alpha
		}
		if r < floor {
			r = floor
		}
		data[i] = r
	}
}

// fusesLeakyClamp reports whether a run of pointwise layers is exactly the
// leaky-relu + clamp pair leakyClamp implements, and returns its parameters.
func fusesLeakyClamp(post []layerSpec) (alpha, floor float32, ok bool) {
	if len(post) != 2 || post[0].op != "leakyrelu" || post[1].op != "max" {
		return 0, 0, false
	}
	return post[0].alpha, post[1].floor, true
}
