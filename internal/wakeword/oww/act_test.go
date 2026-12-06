package oww

import (
	"math"
	"math/rand"
	"os"
	"testing"
)

// referenceActivation is the two-pass leaky-relu then clamp the network was
// validated with, applied through the original layerSpec code.
func referenceActivation(data []float32, alpha, floor float32) {
	leaky := layerSpec{op: "leakyrelu", alpha: alpha}
	clamp := layerSpec{op: "max", floor: floor}
	leaky.applyElementwise(data)
	clamp.applyElementwise(data)
}

// The bundled model's parameters, plus shapes that exercise every select:
// alpha negative or zero, a floor above zero (so non-negative values clamp)
// and infinite/NaN parameters.
var activationParams = []struct{ alpha, floor float32 }{
	{0.2, -0.4},
	{0.01, -1},
	{1, 0},
	{-0.5, 0.25},
	{0, -0.1},
	{3, float32(math.Inf(-1))},
	{0.2, float32(math.Inf(1))},
	{float32(math.NaN()), -0.4},
	{0.2, float32(math.NaN())},
}

// activationEdges lists bit patterns where a fused or vectorised activation
// could plausibly diverge from the reference.
func activationEdges() []uint32 {
	bits := []uint32{
		0x00000000, 0x80000000, // ±0
		0x00000001, 0x80000001, // smallest denormals
		0x007fffff, 0x807fffff, // largest denormals
		0x00800000, 0x80800000, // smallest normals
		0x3f800000, 0xbf800000, // ±1
		0x7f7fffff, 0xff7fffff, // ±max
		0x7f800000, 0xff800000, // ±Inf
		0x7fc00000, 0xffc00000, // default quiet NaNs
		0x7fc00001, 0xffc12345, // quiet NaNs with payload
		0x7f800001, 0xff800001, // signalling NaNs (quietened by any arithmetic)
		0x7fbfffff, 0xffa5a5a5, // signalling NaNs with payload
	}
	// Values whose product lands on or around the bundled floor -0.4/0.2 = -2,
	// and around the floor itself: a few hundred ulps each way.
	for _, centre := range []float32{-2, -0.4, -2.0000002, 2, 0.4} {
		c := math.Float32bits(centre)
		for d := uint32(0); d < 300; d++ {
			bits = append(bits, c+d, c-d)
		}
	}
	// Negative denormals whose product underflows further (gradual underflow).
	for b := uint32(0x80000000); b < 0x80000400; b++ {
		bits = append(bits, b)
	}
	return bits
}

func checkActivation(t *testing.T, name string, input []uint32, alpha, floor float32, fn func([]float32, float32, float32)) {
	t.Helper()
	want := make([]float32, len(input))
	got := make([]float32, len(input))
	for i, b := range input {
		want[i] = math.Float32frombits(b)
		got[i] = want[i]
	}
	referenceActivation(want, alpha, floor)
	fn(got, alpha, floor)
	for i := range want {
		if math.Float32bits(got[i]) != math.Float32bits(want[i]) {
			t.Fatalf("%s(alpha=%v floor=%v): input %#08x -> %#08x, reference %#08x",
				name, alpha, floor, input[i], math.Float32bits(got[i]), math.Float32bits(want[i]))
		}
	}
}

var activationImpls = []struct {
	name string
	fn   func([]float32, float32, float32)
}{
	{"leakyClamp", leakyClamp},
	{"leakyClampGo", leakyClampGo},
}

func TestLeakyClampMatchesReferenceOnEdgeValues(t *testing.T) {
	edges := activationEdges()
	for _, p := range activationParams {
		for _, impl := range activationImpls {
			checkActivation(t, impl.name, edges, p.alpha, p.floor, impl.fn)
		}
	}
}

func TestLeakyClampMatchesReferenceOnRandomBits(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	input := make([]uint32, 1<<20)
	for i := range input {
		input[i] = rng.Uint32()
	}
	// Plus ordinary pre-activations in the network's range, where nearly all
	// live values are.
	for i := 0; i < len(input)/2; i++ {
		input[i] = math.Float32bits(float32(rng.NormFloat64() * 3))
	}
	for _, p := range activationParams {
		for _, impl := range activationImpls {
			checkActivation(t, impl.name, input, p.alpha, p.floor, impl.fn)
		}
	}
}

// Every length and offset, so the vector groups, the four-lane tail and the
// scalar remainder each touch exactly their own elements.
func TestLeakyClampLengthsAndOffsets(t *testing.T) {
	edges := activationEdges()
	for n := 0; n <= 70; n++ {
		for off := 0; off < 4; off++ {
			buf := make([]float32, off+n+8)
			want := make([]float32, len(buf))
			for i := range buf {
				buf[i] = math.Float32frombits(edges[(i*7+n)%len(edges)])
				want[i] = buf[i]
			}
			referenceActivation(want[off:off+n], 0.2, -0.4)
			leakyClamp(buf[off:off+n], 0.2, -0.4)
			for i := range buf {
				if math.Float32bits(buf[i]) != math.Float32bits(want[i]) {
					t.Fatalf("n=%d off=%d: element %d = %#08x, want %#08x",
						n, off, i, math.Float32bits(buf[i]), math.Float32bits(want[i]))
				}
			}
		}
	}
}

// TestLeakyClampExhaustive compares every float32 bit pattern with the
// bundled model's parameters. It takes tens of seconds, so it runs only with
// OWW_EXHAUSTIVE=1.
func TestLeakyClampExhaustive(t *testing.T) {
	if os.Getenv("OWW_EXHAUSTIVE") == "" {
		t.Skip("set OWW_EXHAUSTIVE=1 to compare all 2^32 inputs")
	}
	const chunk = 1 << 20
	want := make([]float32, chunk)
	got := make([]float32, chunk)
	for base := uint64(0); base < 1<<32; base += chunk {
		for i := range want {
			want[i] = math.Float32frombits(uint32(base) + uint32(i))
			got[i] = want[i]
		}
		referenceActivation(want, 0.2, -0.4)
		leakyClamp(got, 0.2, -0.4)
		for i := range want {
			if math.Float32bits(got[i]) != math.Float32bits(want[i]) {
				t.Fatalf("input %#08x -> %#08x, reference %#08x", uint32(base)+uint32(i),
					math.Float32bits(got[i]), math.Float32bits(want[i]))
			}
		}
	}
}

// Every convolution stage of the bundled model takes the fused path, so the
// golden stream test covers it on real activations.
func TestBundledStagesUseFusedActivation(t *testing.T) {
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	n, err := newStreamNet(a)
	if err != nil {
		t.Fatal(err)
	}
	convs := 0
	for i, st := range n.stages {
		if st.spec.op != "conv" || len(st.post) == 0 { // the final conv has no activation
			continue
		}
		convs++
		if !st.fused || st.alpha != float32(0.2) || st.floor != float32(-0.4) {
			t.Errorf("stage %d: fused=%t alpha=%v floor=%v", i, st.fused, st.alpha, st.floor)
		}
	}
	if convs != 19 {
		t.Fatalf("%d activated convolution stages, want the bundled model's 19", convs)
	}
}

func BenchmarkActivationReference(b *testing.B) {
	data := activationBenchData()
	work := make([]float32, len(data))
	b.SetBytes(int64(len(data) * 4))
	for range b.N {
		copy(work, data)
		referenceActivation(work, 0.2, -0.4)
	}
}

func BenchmarkActivationFused(b *testing.B) {
	data := activationBenchData()
	work := make([]float32, len(data))
	b.SetBytes(int64(len(data) * 4))
	for range b.N {
		copy(work, data)
		leakyClamp(work, 0.2, -0.4)
	}
}

// activationBenchData is one 24x32 activation block with random signs, the
// shape of the first layers.
func activationBenchData() []float32 {
	rng := rand.New(rand.NewSource(2))
	data := make([]float32, 24*32)
	for i := range data {
		data[i] = float32(rng.NormFloat64())
	}
	return data
}
