//go:build !arm64

package oww

// leakyClamp applies leaky-relu then the clamp floor in place (see act.go).
func leakyClamp(data []float32, alpha, floor float32) {
	leakyClampGo(data, alpha, floor)
}
