//go:build arm64

package oww

// leakyClampNEON applies the fused activation to the first len(data)&^3
// values, four lanes at a time (see act_arm64.s).
//
//go:noescape
func leakyClampNEON(data []float32, alpha, floor float32)

// leakyClamp applies leaky-relu then the clamp floor in place (see act.go).
// Whole vectors run in assembly; the last len(data)%4 values (none for the
// bundled model, whose activation runs are multiples of 16) run in Go.
func leakyClamp(data []float32, alpha, floor float32) {
	n := len(data) &^ 3
	if n > 0 {
		leakyClampNEON(data[:n], alpha, floor)
	}
	if n < len(data) {
		leakyClampGo(data[n:], alpha, floor)
	}
}
