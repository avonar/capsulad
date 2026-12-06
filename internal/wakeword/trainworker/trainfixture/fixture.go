// Package trainfixture builds a small, deterministic wake-word training input
// for tests: synthetic enrollment takes and a tiny licence-clean CNEG0002
// corpus. It exists so tests can run the real trainer end to end in seconds;
// nothing in a production binary imports it.
package trainfixture

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"

	"capsulad/internal/wakeword"
	"capsulad/internal/wakeword/oww"
)

const (
	rate = 16000
	// corpusMagic and the warm preroll mirror the CNEG0002 contract the loader
	// enforces (internal/wakeword/negatives.go).
	corpusMagic   = "CNEG0002"
	corpusPreroll = 37120
)

// Enrollment returns six word takes, three room takes and three unrelated
// phrases. Every take is distinct so the content split never sees duplicates.
func Enrollment() wakeword.Enrollment {
	rng := rand.New(rand.NewPCG(7, 11))
	var en wakeword.Enrollment
	for i := range 6 {
		en.Takes = append(en.Takes, word(rng, 2*rate, rate/2, rate/2, 1+float64(i)*0.04))
	}
	for i := range 3 {
		en.Ambient = append(en.Ambient, noise(rng, 8*rate, 120+float64(i)*20))
	}
	for i := range 3 {
		en.Speech = append(en.Speech, babble(rng, 4*rate, 300+float64(i)*70))
	}
	return en
}

// word is a quiet room floor with one chirp "word" in it.
func word(rng *rand.Rand, n, lead, body int, scale float64) []int16 {
	out := noise(rng, n, 120)
	for i := range body {
		env := math.Sin(math.Pi * float64(i) / float64(body))
		f := (700 + 900*float64(i)/float64(body)) * scale
		v := float64(out[lead+i]) + 9000*env*math.Sin(2*math.Pi*f*float64(i)/rate)
		out[lead+i] = clamp(v)
	}
	return out
}

func noise(rng *rand.Rand, n int, level float64) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = clamp(rng.NormFloat64() * level)
	}
	return out
}

// babble is amplitude-modulated two-tone speech-like audio.
func babble(rng *rand.Rand, n int, base float64) []int16 {
	out := noise(rng, n, 120)
	for i := range out {
		t := float64(i) / rate
		env := 0.5 + 0.5*math.Sin(2*math.Pi*3.1*t)
		v := 3000 * env * (math.Sin(2*math.Pi*base*t) + 0.6*math.Sin(2*math.Pi*base*2.7*t))
		out[i] = clamp(float64(out[i]) + v)
	}
	return out
}

func clamp(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

// WriteCorpus writes a small CNEG0002 corpus with train, tune and test streams
// of pseudo-random embeddings into dir and returns its path.
func WriteCorpus(dir string, seconds int) (string, error) {
	rng := rand.New(rand.NewPCG(3, 5))
	header := wakeword.Negatives{
		Version:               2,
		EmbeddingDim:          oww.EmbeddingDim,
		HopSamples:            oww.StepSamples,
		FeatureExtractor:      "oww-google-v1",
		FirstEmbeddingSamples: oww.FirstEmbeddingSamples,
		PrerollSamples:        corpusPreroll,
		Sources:               []wakeword.NegativeSource{{ID: "fixture", URL: "https://example.test/fixture", License: "CC0-1.0"}},
	}
	for _, split := range []string{"train", "tune", "test"} {
		for _, kind := range []string{"speech", "noise"} {
			original := int64(seconds * rate)
			frames := int((int64(corpusPreroll)+original-int64(oww.FirstEmbeddingSamples))/int64(oww.StepSamples) + 1)
			header.Streams = append(header.Streams, wakeword.NegativeStream{
				ID: split + "-" + kind, SourceID: "fixture", Kind: kind, Split: split,
				OriginalSamples: original, Frames: frames,
			})
		}
	}
	rawHeader, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "negatives.bin")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	w := bufio.NewWriter(f)
	w.WriteString(corpusMagic)
	var word [4]byte
	binary.LittleEndian.PutUint32(word[:], uint32(len(rawHeader)))
	w.Write(word[:])
	w.Write(rawHeader)
	for _, st := range header.Streams {
		for range st.Frames * oww.EmbeddingDim {
			binary.LittleEndian.PutUint16(word[:2], half(float32(rng.NormFloat64())))
			w.Write(word[:2])
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}

// half converts a finite float32 of moderate magnitude to IEEE binary16.
func half(v float32) uint16 {
	bits := math.Float32bits(v)
	sign := uint16(bits>>16) & 0x8000
	exp := int((bits>>23)&0xff) - 127 + 15
	mant := bits & 0x7fffff
	switch {
	case exp <= 0:
		return sign // flush tiny values to zero
	case exp >= 31:
		return sign | 0x7bff // clamp to the largest finite half
	}
	return sign | uint16(exp)<<10 | uint16(mant>>13)
}
