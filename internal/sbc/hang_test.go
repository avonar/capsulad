package sbc

import (
	"os"
	"strings"
	"testing"
	"time"
)

// promptly runs fn and fails the test if it does not return quickly. The
// original decoder looped forever on these inputs, so a regression shows up
// as this deadline rather than as a hung test binary.
func promptly(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not return: the bit allocation is looping", what)
	}
}

// TestOverBudgetBitpoolFailsPromptly: mono and dual-channel frames whose
// bitpool exceeds what their subbands can spend (16 bits each) are rejected
// with an error instead of spinning in the excess-bit loop.
func TestOverBudgetBitpoolFailsPromptly(t *testing.T) {
	r := testRand(99)
	for _, mode := range []int{0, 1} {
		for _, alloc := range []int{0, 1} {
			for _, bp := range []int{129, 160, 200, 255} {
				for _, sfMax := range []int{0, 15} {
					s := frameSpec{rateIdx: 2, blkIdx: 3, mode: mode, alloc: alloc, sbIdx: 1, bitpool: bp, sfMax: sfMax}
					frame := buildFrame(&r, s)
					good := buildFrame(&r, frameSpec{rateIdx: 2, blkIdx: 3, mode: mode, alloc: alloc, sbIdx: 1, bitpool: 32, sfMax: 15})
					promptly(t, s.name(), func() {
						pcm, _, _, err := NewDecoder().Decode(append(append([]byte{}, good...), frame...))
						if err == nil || !strings.Contains(err.Error(), "bitpool") {
							t.Errorf("%s: Decode err = %v, want a bitpool error", s.name(), err)
						}
						// The valid frame before it still decodes.
						want := 16 * 8 * []int{1, 2}[mode] * 2
						if len(pcm) != want {
							t.Errorf("%s: %d PCM bytes before the bad frame, want %d", s.name(), len(pcm), want)
						}
						if _, _, _, err := NewDecoder().DecodeFrame(frame); err == nil {
							t.Errorf("%s: DecodeFrame accepted the frame", s.name())
						}
					})
				}
			}
		}
	}
}

// TestBitpoolStructuralLimits pins the accepted range at its edges for every
// mode and both subband counts.
func TestBitpoolStructuralLimits(t *testing.T) {
	r := testRand(5)
	for sbIdx, subbands := range []int{4, 8} {
		for mode := 0; mode < 4; mode++ {
			max := MaxBitpool(mode, subbands)
			for bp, ok := range map[int]bool{0: false, 1: false, 2: true, max: true, max + 1: false} {
				if bp > 255 {
					continue
				}
				s := frameSpec{rateIdx: 2, blkIdx: 3, mode: mode, alloc: 0, sbIdx: sbIdx, bitpool: bp, sfMax: 15}
				promptly(t, s.name(), func() {
					_, _, _, err := NewDecoder().DecodeFrame(packFrame(&r, s))
					if (err == nil) != ok {
						t.Errorf("%d subbands mode %d bitpool %d: err = %v, want accepted=%t", subbands, mode, bp, err, ok)
					}
				})
			}
		}
	}
}

// TestBitAllocationTerminatesWithoutValidation exercises the allocation
// directly with a bitpool the validation would refuse: the excess loop is
// bounded by construction, not only by the header check.
func TestBitAllocationTerminatesWithoutValidation(t *testing.T) {
	d := NewDecoder()
	for _, mode := range []int{0, 1} {
		for _, alloc := range []int{0, 1} {
			fi := frameInfo{rate: 44100, blocks: 16, mode: mode, alloc: alloc, subbands: 8, channels: 1 + min(mode, 1), bitpool: 255}
			sf := make([]int8, 16)
			promptly(t, "bitAllocation", func() {
				bits, _ := d.bitAllocation(fi, sf)
				for i, b := range bits {
					if b != 16 {
						t.Errorf("mode %d alloc %d: bits[%d] = %d, want 16", mode, alloc, i, b)
					}
				}
			})
		}
	}
}

// TestMisalignedCaptureTerminates: the checked-in capture cut at packet
// boundaries that expose sample bytes reading as an over-budget mono header.
// The original decoder looped on these packets.
func TestMisalignedCaptureTerminates(t *testing.T) {
	fixture, err := os.ReadFile("testdata/frame.sbc")
	if err != nil {
		t.Fatal(err)
	}
	hit := 0
	for _, chunk := range []int{1, 7, 64, 119, 121, 240, 333, 1000, 4096} {
		dec := NewDecoder()
		for off := 0; off < len(fixture); off += chunk {
			packet := fixture[off:min(off+chunk, len(fixture))]
			if oldDecoderHung(packet) {
				hit++
			}
			promptly(t, "Decode of a misaligned packet", func() { dec.Decode(packet) })
		}
	}
	if hit == 0 {
		t.Fatal("no packet reproduced the original hang; the test lost its input")
	}
}

func TestNegotiatedBitpoolRange(t *testing.T) {
	r := testRand(11)
	d := NewDecoder()
	if err := d.SetBitpoolRange(2, 53); err != nil {
		t.Fatal(err)
	}
	for bp, ok := range map[int]bool{2: true, 53: true, 54: false, 100: false} {
		s := frameSpec{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, sbIdx: 1, bitpool: bp, sfMax: 15}
		_, _, _, err := d.DecodeFrame(buildFrame(&r, s))
		if (err == nil) != ok {
			t.Errorf("bitpool %d with negotiated 2..53: err = %v, want accepted=%t", bp, err, ok)
		}
	}
	for _, bad := range [][2]int{{0, 53}, {1, 53}, {60, 53}, {2, 251}} {
		if err := NewDecoder().SetBitpoolRange(bad[0], bad[1]); err == nil {
			t.Errorf("SetBitpoolRange(%d, %d) accepted", bad[0], bad[1])
		}
	}
}
