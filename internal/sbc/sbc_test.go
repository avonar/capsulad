package sbc

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"testing"
)

func TestDecodeFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/frame.sbc")
	if err != nil {
		t.Fatal(err)
	}
	pcm, rate, channels, err := NewDecoder().Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if rate != 44100 || channels != 2 {
		t.Fatalf("format = %d Hz/%d ch, want 44100/2", rate, channels)
	}
	if len(pcm) != 88064 {
		t.Fatalf("pcm bytes = %d, want 88064", len(pcm))
	}
	var sum float64
	for i := 0; i < len(pcm); i += 2 {
		v := int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8)
		sum += float64(v) * float64(v)
	}
	rms := math.Sqrt(sum / float64(len(pcm)/2))
	if rms < 6000 || rms > 8000 {
		t.Fatalf("rms = %.0f, want ~6936", rms)
	}
	const want = "7a23a01ee24f31d4da34d46f6bf95119ed148578ff4d26b2faf61747f31cd12c"
	got := sha256.Sum256(pcm)
	if hex.EncodeToString(got[:]) != want {
		t.Fatalf("pcm sha256 = %x", got)
	}
}

// TestDecodeResultIsCallerOwned pins the hand-off contract the A2DP reader
// relies on: it queues each returned slice to the mixer without copying, so a
// later Decode must never write into an earlier result.
func TestDecodeResultIsCallerOwned(t *testing.T) {
	r := testRand(42)
	s := frameSpec{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, sbIdx: 1, bitpool: 53, sfMax: 15}
	dec := NewDecoder()
	var kept [][]byte
	var sums [][32]byte
	for i := 0; i < 8; i++ {
		pcm, _, _, err := dec.Decode(append(buildFrame(&r, s), buildFrame(&r, s)...))
		if err != nil || len(pcm) != 2*512 {
			t.Fatalf("decode %d: %d bytes, %v", i, len(pcm), err)
		}
		kept = append(kept, pcm)
		sums = append(sums, sha256.Sum256(pcm))
	}
	for i, pcm := range kept {
		if sha256.Sum256(pcm) != sums[i] {
			t.Fatalf("result %d changed after later decodes", i)
		}
	}
	if pcm, _, _, err := dec.DecodeFrame(buildFrame(&r, s)); err != nil || len(pcm) != 512 {
		t.Fatalf("DecodeFrame: %d bytes, %v", len(pcm), err)
	}
}

// TestDecodeSteadyStateAllocations: one allocation per Decode call (the
// returned PCM), however many frames the packet carries.
func TestDecodeSteadyStateAllocations(t *testing.T) {
	r := testRand(7)
	s := frameSpec{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, sbIdx: 1, bitpool: 53, sfMax: 15}
	var packet []byte
	for i := 0; i < 5; i++ {
		packet = append(packet, buildFrame(&r, s)...)
	}
	dec := NewDecoder()
	dec.Decode(packet)
	if n := testing.AllocsPerRun(50, func() { dec.Decode(packet) }); n != 1 {
		t.Fatalf("Decode allocates %.1f times per packet, want 1", n)
	}
	packet = packet[:0]
	s4 := frameSpec{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, sbIdx: 0, bitpool: 37, sfMax: 15}
	for i := 0; i < 5; i++ {
		packet = append(packet, packFrame(&r, s4)...)
	}
	dec.DecodeFrames(packet)
	if n := testing.AllocsPerRun(50, func() { dec.DecodeFrames(packet) }); n != 1 {
		t.Fatalf("4-subband DecodeFrames allocates %.1f times per packet, want 1", n)
	}
}
