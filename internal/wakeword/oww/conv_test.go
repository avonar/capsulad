package oww

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

func randomTriple(rng *rand.Rand, n int) []float32 {
	v := make([]float32, n)
	for i := range v {
		v[i] = rng.Float32()*2 - 1
	}
	return v
}

func maxDiff(a, b []float32) float64 {
	d := 0.0
	for i := range a {
		d = max(d, math.Abs(float64(a[i]-b[i])))
	}
	return d
}

// naiveTime is the original time-convolution arithmetic in the exported
// [oc][ic][ky] layout: bias, then (ic, ky), as acc += w*s. Go fuses that
// expression exactly where the original kernels did (fused multiply-add on
// arm64, which is what the old NEON kernel executed lane for lane), so the
// packed kernels must match it bit for bit.
func naiveTime(dst, src, weights, bias []float32, inC, outC, w int) {
	for oc := range outC {
		for x := range w {
			acc := bias[oc]
			for ic := range inC {
				for ky := range 3 {
					acc += weights[(oc*inC+ic)*3+ky] * src[(ky*inC+ic)*w+x]
				}
			}
			dst[oc*w+x] = acc
		}
	}
}

// naiveFreq is the original frequency-convolution arithmetic: taps that fall
// outside the row are skipped, not multiplied by a zero.
func naiveFreq(dst, src, weights, bias []float32, inC, outC, w int) {
	for oc := range outC {
		for x := range w {
			acc := bias[oc]
			for ic := range inC {
				for kx := range 3 {
					sx := x + kx - 1
					if sx < 0 || sx >= w {
						continue
					}
					acc += weights[(oc*inC+ic)*3+kx] * src[ic*w+sx]
				}
			}
			dst[oc*w+x] = acc
		}
	}
}

func requireSameBits(t *testing.T, what string, got, want []float32) {
	t.Helper()
	for i := range want {
		if math.Float32bits(got[i]) != math.Float32bits(want[i]) {
			t.Fatalf("%s: element %d = %v (%08x), want %v (%08x)", what, i,
				got[i], math.Float32bits(got[i]), want[i], math.Float32bits(want[i]))
		}
	}
}

var (
	kernelInC  = []int{1, 2, 3, 5, 24}
	kernelOutC = []int{1, 2, 4, 7, 8, 12, 16, 24}
)

// TestConvTimeKernel checks the packed time kernel (assembly on arm64 for the
// full channel blocks, portable Go for a partial block) against the original
// arithmetic bit for bit, for every vector/tail split of the bin axis, and
// against the generic per-tap path used for other shapes within a tolerance:
// that path's axpy multiplies and adds separately in its scalar tail.
func TestConvTimeKernel(t *testing.T) {
	rng := rand.New(rand.NewPCG(101, 202))
	for _, inC := range kernelInC {
		for _, outC := range kernelOutC {
			for w := 1; w <= 9; w++ {
				src := randomTriple(rng, 3*inC*w)
				weights := randomTriple(rng, outC*inC*3)
				bias := randomTriple(rng, outC)
				packed := packConv(packedTime, weights, bias, inC, outC)
				got := make([]float32, outC*w)
				convTimePacked(got, src, packed, bias, inC, outC, w)

				want := make([]float32, outC*w)
				naiveTime(want, src, weights, bias, inC, outC, w)
				requireSameBits(t, fmt.Sprintf("time inC=%d outC=%d W=%d", inC, outC, w), got, want)

				goOnly := make([]float32, outC*w)
				convPackedGo(goOnly, src, packed, bias, inC, outC, w, w, inC*w, 0)
				requireSameBits(t, fmt.Sprintf("time Go inC=%d outC=%d W=%d", inC, outC, w), goOnly, want)

				l := layerSpec{op: "conv", in: inC, out: outC, kh: 3, kw: 1,
					weights: weights, bias: bias}
				wantGen := make([]float32, outC*w)
				l.convGeneric(wantGen, src, w, w, 0)
				if d := maxDiff(got, wantGen); d > 1e-5 {
					t.Fatalf("time inC=%d outC=%d W=%d: packed vs generic diff %g", inC, outC, w, d)
				}
			}
		}
	}
}

// TestConvFreqKernel checks the packed frequency kernel, including the padded
// first/last output bins and every vector/tail split of the bin axis.
func TestConvFreqKernel(t *testing.T) {
	rng := rand.New(rand.NewPCG(303, 404))
	for _, inC := range kernelInC {
		for _, outC := range kernelOutC {
			for w := 1; w <= 12; w++ {
				src := randomTriple(rng, inC*w)
				weights := randomTriple(rng, outC*inC*3)
				bias := randomTriple(rng, outC)
				packed := packConv(packedFreq, weights, bias, inC, outC)
				scratch := make([]float32, inC*(w+2))
				got := make([]float32, outC*w)
				convFreqPacked(got, src, packed, bias, scratch, inC, outC, w)

				want := make([]float32, outC*w)
				naiveFreq(want, src, weights, bias, inC, outC, w)
				requireSameBits(t, fmt.Sprintf("freq inC=%d outC=%d W=%d", inC, outC, w), got, want)

				goOnly := make([]float32, outC*w)
				convPackedGo(goOnly, scratch, packed, bias, inC, outC, w, w+2, 1, 0)
				requireSameBits(t, fmt.Sprintf("freq Go inC=%d outC=%d W=%d", inC, outC, w), goOnly, want)

				l := layerSpec{op: "conv", in: inC, out: outC, kh: 1, kw: 3,
					pl: 1, pr: 1, weights: weights, bias: bias}
				wantGen := make([]float32, outC*w)
				l.convGeneric(wantGen, src, w, w, 0)
				if d := maxDiff(got, wantGen); d > 1e-5 {
					t.Fatalf("freq inC=%d outC=%d W=%d: packed vs generic diff %g", inC, outC, w, d)
				}
			}
		}
	}
}

// TestConvKernelSignedZeroBias pins the one case where reading a zero for a
// padded tap differs from skipping it: a -0 accumulator. packConv refuses such
// a frequency layer (and non-finite weights), so it stays on the exact
// generic path.
func TestConvKernelSignedZeroBias(t *testing.T) {
	negZero := math.Float32frombits(0x80000000)
	w := []float32{1, 2, 3}
	if packConv(packedFreq, w, []float32{negZero}, 1, 1) != nil {
		t.Fatal("frequency layer with a -0 bias was packed")
	}
	if packConv(packedTime, w, []float32{negZero}, 1, 1) == nil {
		t.Fatal("time layer with a -0 bias was not packed (it has no padded taps)")
	}
	inf := float32(math.Inf(1))
	if packConv(packedTime, []float32{1, inf, 3}, []float32{0}, 1, 1) != nil {
		t.Fatal("layer with a non-finite weight was packed")
	}
	// The case itself: x=0 skips tap 0, so the original result keeps -0.
	src := []float32{0, 0}
	want := make([]float32, 2)
	naiveFreq(want, src, []float32{1, -1, -1}, []float32{negZero}, 1, 1, 2)
	if math.Float32bits(want[0]) != 0x80000000 {
		t.Fatalf("reference lost the -0: %08x", math.Float32bits(want[0]))
	}
}

// TestConvTimeNarrowNoBias checks the bias-free narrow time path against the
// generic per-tap path it replaces, bit for bit.
func TestConvTimeNarrowNoBias(t *testing.T) {
	rng := rand.New(rand.NewPCG(505, 606))
	for _, inC := range []int{1, 3, 96} {
		for _, outC := range []int{1, 5, 96} {
			for w := 1; w < 4; w++ {
				src := randomTriple(rng, 3*inC*w)
				weights := randomTriple(rng, outC*inC*3)
				weights[0] = 0 // exercise the zero-weight skip
				l := layerSpec{op: "conv", in: inC, out: outC, kh: 3, kw: 1, weights: weights}
				got := make([]float32, outC*w)
				l.convPosition(got, src, nil, w, w, 0)
				want := make([]float32, outC*w)
				l.convGeneric(want, src, w, w, 0)
				requireSameBits(t, fmt.Sprintf("narrow inC=%d outC=%d W=%d", inC, outC, w), got, want)
			}
		}
	}
}

// TestBundledLayersPacked checks that every bias-carrying 3x1/1x3 layer of the
// bundled model runs on the packed kernels and that its weights are held once.
func TestBundledLayersPacked(t *testing.T) {
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	layers, err := parseLayers(a)
	if err != nil {
		t.Fatal(err)
	}
	var packed, convs int
	for _, l := range layers {
		if l.op != "conv" {
			continue
		}
		convs++
		want := packableShape(l.kh, l.kw, l.pt, l.pb, l.pl, l.pr, l.in, l.out, l.bias != nil)
		if l.packKind != want {
			t.Errorf("conv %dx%d %d->%d: kernel %d, want %d", l.kh, l.kw, l.in, l.out, l.packKind, want)
		}
		if l.packKind != packedNone {
			packed++
			if l.weights != nil {
				t.Errorf("packed conv %d->%d still holds exported-layout weights", l.in, l.out)
			}
		}
	}
	if convs != 20 || packed != 18 {
		t.Fatalf("%d convolutions, %d packed; want 20 and 18", convs, packed)
	}
	for name := range a.packed {
		if _, ok := a.Tensor(name); ok {
			t.Errorf("%s is held in both layouts", name)
		}
	}
}

// Benchmarks for the hot kernels at representative layer shapes.
func BenchmarkConvTimeKernel(b *testing.B) {
	src := make([]float32, 3*24*32)
	weights := make([]float32, 24*24*3)
	bias := make([]float32, 24)
	packed := packConv(packedTime, weights, bias, 24, 24)
	dst := make([]float32, 24*32)
	b.ResetTimer()
	for range b.N {
		convTimePacked(dst, src, packed, bias, 24, 24, 32)
	}
}

func BenchmarkConvFreqKernel(b *testing.B) {
	src := make([]float32, 48*16)
	weights := make([]float32, 48*48*3)
	bias := make([]float32, 48)
	packed := packConv(packedFreq, weights, bias, 48, 48)
	scratch := make([]float32, 48*18)
	dst := make([]float32, 48*16)
	b.ResetTimer()
	for range b.N {
		convFreqPacked(dst, src, packed, bias, scratch, 48, 48, 16)
	}
}
