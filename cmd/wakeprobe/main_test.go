package main

import (
	"encoding/binary"
	"io"
	"os"
	"testing"

	"capsulad/internal/wakeword"
	"capsulad/internal/wakeword/oww"
)

// Score the fixture with the local frontend and standalone classifier, without
// the probe or runner. ARM64 and AMD64 have separate embedding goldens because
// their floating-point kernels can round differently.
func TestProbeMatchesFrontendScore(t *testing.T) {
	raw, err := os.ReadFile("../../internal/wakeword/oww/testdata/pcm16.bin")
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, len(raw)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(raw[i*2:]))
	}
	assets, err := oww.Load()
	if err != nil {
		t.Fatal(err)
	}
	frontend, err := oww.NewFrontend(assets)
	if err != nil {
		t.Fatal(err)
	}
	embeddings := frontend.Feed(pcm)
	if len(embeddings) != wakeword.ContextFrames {
		t.Fatalf("fixture produced %d embeddings, want %d", len(embeddings), wakeword.ContextFrames)
	}
	clfs, err := loadClassifiers("")
	if err != nil {
		t.Fatal(err)
	}
	window := make([]float32, 0, wakeword.ContextFrames*oww.EmbeddingDim)
	for _, emb := range embeddings {
		window = append(window, emb...)
	}
	want := clfs[0].Score(window)

	p, err := newProbe(clfs, 0, io.Discard, true)
	if err != nil {
		t.Fatal(err)
	}
	scores := make([]float64, 0, 25)
	for off := 0; off < len(raw); off += hopBytes {
		end := min(off+hopBytes, len(raw))
		if err := p.feed(raw[off:end]); err != nil {
			t.Fatal(err)
		}
		scores = append(scores, p.engine.last[0])
	}
	if p.hops != 25 || len(scores) != 25 {
		t.Fatalf("probe scored %d hops across %d chunks, want 25 each", p.hops, len(scores))
	}
	for i, s := range scores[:24] {
		if s != 0 {
			t.Fatalf("hop %d scored %v during warm-up", i+1, s)
		}
	}
	if scores[24] != want {
		t.Fatalf("last hop = %v, standalone frontend score = %v", scores[24], want)
	}
}
