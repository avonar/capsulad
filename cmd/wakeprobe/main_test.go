package main

import (
	"encoding/json"
	"io"
	"os"
	"testing"

	"capsulad/internal/wakeword"
)

// The probe must score exactly what the package's own fixture says the
// frontend produces for pcm16.bin: 25 hops, warm-up zeros, then one full
// context of the 16 checked-in embeddings scored by the bundled word.
func TestProbeMatchesStoredEmbeddings(t *testing.T) {
	raw, err := os.ReadFile("../../internal/wakeword/oww/testdata/pcm16.bin")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	fixture, err := os.ReadFile("../../internal/wakeword/testdata/embeddings.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture, &doc); err != nil {
		t.Fatal(err)
	}
	clfs, err := loadClassifiers("")
	if err != nil {
		t.Fatal(err)
	}
	var window []float32
	for _, emb := range doc.Embeddings {
		window = append(window, emb...)
	}
	want := clfs[0].Score(window)

	p, err := newProbe(clfs, 0, io.Discard, true)
	if err != nil {
		t.Fatal(err)
	}
	var scores []float64
	for off := 0; off < len(raw); off += hopBytes {
		end := min(off+hopBytes, len(raw))
		if err := p.feed(raw[off:end]); err != nil {
			t.Fatal(err)
		}
		scores = append(scores, p.engine.last[0])
	}
	if p.hops != 25 || len(doc.Embeddings) != wakeword.ContextFrames {
		t.Fatalf("hops = %d, embeddings = %d", p.hops, len(doc.Embeddings))
	}
	for i, s := range scores[:24] {
		if s != 0 {
			t.Fatalf("hop %d scored %v during warm-up", i+1, s)
		}
	}
	if scores[24] != want {
		t.Fatalf("last hop = %v, stored embeddings score %v", scores[24], want)
	}
}
