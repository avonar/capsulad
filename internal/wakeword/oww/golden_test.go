package oww

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// The golden embedding stream pins the exact output of the frontend and the
// embedding network. It was generated with the original (frequency-vectorised)
// convolution kernels; any kernel rewrite must reproduce every embedding bit
// for bit. Floating-point fusion differs between architectures, so each
// architecture has its own file. Regenerate only for a deliberate numerical
// change:
//
//	go test ./internal/wakeword/oww/ -run TestGoldenEmbeddingStream -update-golden
var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/golden_<arch>.txt from the current kernels")

const (
	goldenSeconds = 24
	goldenChunk   = 320 // 20 ms, like the audio tap
)

// goldenFull lists embeddings whose full bit patterns are stored, so a failure
// reports the size of a deviation and not only that a hash changed.
var goldenFull = []int{0, 1, 57, 140, 233, -1}

// splitmix is a self-contained PRNG so the synthetic signal does not depend on
// the standard library's generator implementations.
type splitmix struct{ s uint64 }

func (r *splitmix) next() uint64 {
	r.s += 0x9e3779b97f4a7c15
	z := r.s
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// float returns a uniform value in [0, 1).
func (r *splitmix) float() float64 { return float64(r.next()>>11) / (1 << 53) }

// signed returns a uniform value in [-1, 1).
func (r *splitmix) signed() float64 { return 2*r.float() - 1 }

// goldenPCM synthesises a deterministic speech-like recording: voiced segments
// built from harmonic stacks with a gliding, vibrato-modulated pitch and three
// sweeping formant resonances under a syllabic amplitude envelope, fricative
// noise bursts, plosive clicks, exact digital silence, low-level room noise,
// and level changes from very quiet to clipping.
func goldenPCM(seconds int) []int16 {
	rng := &splitmix{s: 0x0dd5eed}
	n := seconds * SampleRate
	out := make([]int16, n)
	pos := 0
	seg := 0
	var phase [40]float64
	for pos < n {
		// Segment length 0.15 - 1.4 s.
		length := int((0.15 + 1.25*rng.float()) * SampleRate)
		length = min(length, n-pos)
		kind := seg % 7
		if seg > 6 {
			kind = int(rng.next() % 7)
		}
		seg++
		level := math.Pow(10, -(3+45*rng.float())/20) * 32767 // -3 .. -48 dBFS
		switch kind {
		case 0: // exact digital silence
			pos += length
			continue
		case 1: // low-level room noise
			lp := 0.0
			for i := range length {
				lp += 0.2 * (rng.signed() - lp)
				out[pos+i] = clip16(level * 0.05 * lp * 4)
			}
		case 2, 3, 4: // voiced: harmonic stack, gliding pitch, sweeping formants
			f0a := 85 + 220*rng.float()
			f0b := 85 + 220*rng.float()
			vib := 4 + 3*rng.float()
			syll := 2.5 + 3*rng.float()
			var fa, fb [3]float64
			for k := range 3 {
				base := [3]float64{300, 1100, 2400}[k]
				fa[k] = base * (0.7 + 0.8*rng.float())
				fb[k] = base * (0.7 + 0.8*rng.float())
			}
			gain := level
			if kind == 4 {
				gain = 32767 * 8 // overdriven: exercises clipping
			}
			for i := range length {
				u := float64(i) / float64(length)
				t := float64(i) / SampleRate
				f0 := (f0a + (f0b-f0a)*u) * (1 + 0.02*math.Sin(2*math.Pi*vib*t))
				env := 0.5 - 0.5*math.Cos(2*math.Pi*syll*t)
				env *= math.Min(1, math.Min(u*20, (1-u)*20))
				v := 0.0
				for h := 1; h <= len(phase); h++ {
					fh := f0 * float64(h)
					if fh > 7600 {
						break
					}
					phase[h-1] += 2 * math.Pi * fh / SampleRate
					if phase[h-1] > 2*math.Pi {
						phase[h-1] -= 2 * math.Pi
					}
					amp := 0.0
					for k := range 3 {
						fk := fa[k] + (fb[k]-fa[k])*u
						bw := 60 + 0.08*fk
						d := (fh - fk) / bw
						amp += 1 / (1 + d*d) / float64(k+1)
					}
					v += amp * math.Sin(phase[h-1]) / math.Sqrt(float64(h))
				}
				v += 0.02 * rng.signed() // aspiration
				out[pos+i] = clip16(gain * 0.35 * env * v)
			}
		case 5: // fricative: high-passed noise burst with a decaying envelope
			prev, hp := 0.0, 0.0
			bright := 0.5 + 0.45*rng.float()
			for i := range length {
				u := float64(i) / float64(length)
				x := rng.signed()
				hp = bright * (hp + x - prev)
				prev = x
				env := math.Min(1, u*8) * math.Exp(-2*u)
				out[pos+i] = clip16(level * 0.6 * env * hp)
			}
		case 6: // plosive clicks followed by short ringing tones
			for i := range length {
				out[pos+i] = 0
			}
			for c := 0; c < 1+int(rng.next()%5); c++ {
				at := int(rng.float() * float64(length))
				f := 500 + 3000*rng.float()
				for i := 0; at+i < length && i < 2400; i++ {
					d := math.Exp(-float64(i) / 300)
					v := d * (math.Sin(2*math.Pi*f*float64(i)/SampleRate) + 0.5*rng.signed())
					out[pos+at+i] = clip16(float64(out[pos+at+i]) + level*v)
				}
			}
		}
		pos += length
	}
	return out
}

func clip16(v float64) int16 {
	switch {
	case v > 32767:
		return 32767
	case v < -32768:
		return -32768
	}
	return int16(math.Round(v))
}

func embeddingHash(v []float32) string {
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:8])
}

func goldenPath() string {
	return "testdata/golden_" + runtime.GOARCH + ".txt"
}

type goldenFile struct {
	pcmHash string
	hashes  []string
	full    map[int][]uint32
}

func readGolden(t *testing.T) goldenFile {
	t.Helper()
	f, err := os.Open(goldenPath())
	if err != nil {
		t.Skipf("no golden stream for %s: %v", runtime.GOARCH, err)
	}
	defer f.Close()
	g := goldenFile{full: map[int][]uint32{}}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		switch fields[0] {
		case "pcm":
			g.pcmHash = fields[1]
		case "h":
			g.hashes = append(g.hashes, fields[2])
		case "v":
			idx, _ := strconv.Atoi(fields[1])
			bits := make([]uint32, 0, EmbeddingDim)
			for _, x := range fields[2:] {
				u, err := strconv.ParseUint(x, 16, 32)
				if err != nil {
					t.Fatalf("golden vector %d: %v", idx, err)
				}
				bits = append(bits, uint32(u))
			}
			g.full[idx] = bits
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return g
}

func pcmHash(pcm []int16) string {
	buf := make([]byte, 2*len(pcm))
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(s))
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:16])
}

// TestGoldenEmbeddingStream feeds 24 s of varied synthetic audio through the
// live frontend and requires every embedding to match the checked-in golden
// stream exactly (bit pattern). Every 16th window is also recomputed from
// scratch with the full-window Embedder and must match the same golden.
func TestGoldenEmbeddingStream(t *testing.T) {
	pcm := goldenPCM(goldenSeconds)
	got, _ := loadFixtureFrontend(t, pcm, goldenChunk)
	if want := (len(pcm)-FirstEmbeddingSamples)/StepSamples + 1; len(got) != want {
		t.Fatalf("%d embeddings, want %d", len(got), want)
	}

	if *updateGolden {
		writeGolden(t, pcm, got)
		return
	}
	g := readGolden(t)
	if g.pcmHash != pcmHash(pcm) {
		t.Fatalf("synthetic PCM hash %s, golden was generated from %s: the generator changed",
			pcmHash(pcm), g.pcmHash)
	}
	if len(g.hashes) != len(got) {
		t.Fatalf("%d embeddings, golden has %d", len(got), len(g.hashes))
	}
	for idx, bits := range g.full {
		vec := got[idx]
		worst, at := 0.0, -1
		for i, b := range bits {
			if math.Float32bits(vec[i]) != b {
				if d := math.Abs(float64(vec[i] - math.Float32frombits(b))); d >= worst {
					worst, at = d, i
				}
			}
		}
		if at >= 0 {
			t.Errorf("embedding %d differs from golden: max |diff| %g at dim %d", idx, worst, at)
		}
	}
	mismatches := 0
	for i, vec := range got {
		if h := embeddingHash(vec); h != g.hashes[i] {
			if mismatches < 5 {
				t.Errorf("embedding %d hash %s, golden %s", i, h, g.hashes[i])
			}
			mismatches++
		}
	}
	if mismatches > 0 {
		t.Fatalf("%d of %d embeddings differ from the golden stream", mismatches, len(got))
	}

	// The from-scratch reference must land on the same bits.
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	emb, err := NewEmbedder(a)
	if err != nil {
		t.Fatal(err)
	}
	mel := fixtureMel(t, pcm)
	for w := 0; w < len(got); w += 16 {
		vec := emb.Embed(mel[w*WindowStep : w*WindowStep+WindowFrames])
		if h := embeddingHash(vec); h != g.hashes[w] {
			t.Fatalf("full-window embedding %d hash %s, golden %s", w, h, g.hashes[w])
		}
	}
}

func writeGolden(t *testing.T, pcm []int16, got [][]float32) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "# Golden embedding stream for TestGoldenEmbeddingStream (%s).\n", runtime.GOARCH)
	fmt.Fprintf(&b, "# %d s synthetic PCM in %d-sample chunks; h = first 8 bytes of SHA-256 over the\n", goldenSeconds, goldenChunk)
	fmt.Fprintf(&b, "# little-endian float32 bits; v = full float32 bit patterns in hex.\n")
	fmt.Fprintf(&b, "pcm %s\n", pcmHash(pcm))
	for i, vec := range got {
		fmt.Fprintf(&b, "h %d %s\n", i, embeddingHash(vec))
	}
	for _, idx := range goldenFull {
		if idx < 0 {
			idx += len(got)
		}
		fmt.Fprintf(&b, "v %d", idx)
		for _, f := range got[idx] {
			fmt.Fprintf(&b, " %08x", math.Float32bits(f))
		}
		b.WriteByte('\n')
	}
	if err := os.WriteFile(goldenPath(), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s (%d embeddings)", goldenPath(), len(got))
}
