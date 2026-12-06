package sbc

import (
	"bytes"
	"os"
	"testing"
)

func TestMaxFrameLength(t *testing.T) {
	longest := 0
	for mode := 0; mode < 4; mode++ {
		for _, subbands := range []int{4, 8} {
			for _, blocks := range []int{4, 8, 12, 16} {
				for bp := 2; bp <= min(255, MaxBitpool(mode, subbands)); bp++ {
					longest = max(longest, testFrameLength(blocks, mode, subbands, bp))
				}
			}
		}
	}
	if longest != MaxFrameLength {
		t.Fatalf("longest valid frame is %d octets, MaxFrameLength = %d", longest, MaxFrameLength)
	}
}

// a2dpFrames builds n frames of the common A2DP configuration.
func a2dpFrames(r *testRand, n int) [][]byte {
	s := frameSpec{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, sbIdx: 1, bitpool: 53, sfMax: 12}
	frames := make([][]byte, n)
	for i := range frames {
		f := buildFrame(r, s)
		f[4] &^= 1 // conforming join field: the reserved last bit is zero
		frames[i] = f
	}
	return frames
}

// referencePCM decodes frames in order with a fresh decoder, skipping the
// indices in drop: what a correct receiver produces when exactly those frames
// were lost.
func referencePCM(t *testing.T, frames [][]byte, drop map[int]bool) []byte {
	t.Helper()
	d := NewDecoder()
	var out []byte
	for i, f := range frames {
		if drop[i] {
			continue
		}
		pcm, _, _, err := d.DecodeFrames(f)
		if err != nil {
			t.Fatalf("reference frame %d: %v", i, err)
		}
		out = append(out, pcm...)
	}
	return out
}

// fragment splits a frame into k fragments with A2DP payload headers.
func fragment(frame []byte, k int) [][]byte {
	var out [][]byte
	size := (len(frame) + k - 1) / k
	for i := 0; i < k; i++ {
		part := frame[min(i*size, len(frame)):min((i+1)*size, len(frame))]
		h := byte(0x80 | (k - i))
		if i == 0 {
			h |= 0x40
		}
		if i == k-1 {
			h |= 0x20
		}
		out = append(out, append([]byte{h}, part...))
	}
	return out
}

func whole(frames ...[]byte) []byte {
	p := []byte{byte(len(frames))}
	for _, f := range frames {
		p = append(p, f...)
	}
	return p
}

type packet struct {
	seq     uint16
	payload []byte
}

// receive runs packets through an assembler and decoder and returns the PCM
// and the number of packets reported as malformed.
func receive(t *testing.T, packets []packet) ([]byte, int) {
	t.Helper()
	var a A2DPAssembler
	d := NewDecoder()
	var out []byte
	bad := 0
	for _, p := range packets {
		frames, err := a.Push(p.seq, p.payload)
		if err != nil {
			bad++
		}
		if len(frames) == 0 {
			continue
		}
		pcm, _, _, err := d.DecodeFrames(frames)
		if err != nil {
			t.Fatalf("decode of assembled frames: %v", err)
		}
		out = append(out, pcm...)
	}
	return out, bad
}

func TestA2DPFragmentedFramesMatchUnfragmented(t *testing.T) {
	r := testRand(3)
	frames := a2dpFrames(&r, 9)
	for _, k := range []int{2, 3} {
		var packets []packet
		seq := uint16(65530) // crosses the sequence-number wrap
		for i, f := range frames {
			if i%3 == 0 { // mix in non-fragmented packets
				packets = append(packets, packet{seq, whole(f)})
				seq++
				continue
			}
			for _, frag := range fragment(f, k) {
				packets = append(packets, packet{seq, frag})
				seq++
			}
		}
		got, bad := receive(t, packets)
		if bad != 0 {
			t.Fatalf("%d fragments: %d packets reported malformed", k, bad)
		}
		if want := referencePCM(t, frames, nil); !bytes.Equal(got, want) {
			t.Fatalf("%d fragments: PCM differs from the unfragmented stream", k)
		}
	}
}

func TestA2DPDamagedFragmentsDropOnlyTheirFrame(t *testing.T) {
	r := testRand(4)
	frames := a2dpFrames(&r, 6)
	cases := []struct {
		name  string
		build func() []packet
		drop  map[int]bool
		bad   int
	}{
		{
			name: "lost middle fragment",
			build: func() []packet {
				var ps []packet
				seq := uint16(10)
				for i, f := range frames {
					for j, frag := range fragment(f, 3) {
						if !(i == 2 && j == 1) {
							ps = append(ps, packet{seq, frag})
						}
						seq++
					}
				}
				return ps
			},
			drop: map[int]bool{2: true},
			bad:  1, // the last fragment after the gap
		},
		{
			name: "duplicated start",
			build: func() []packet {
				var ps []packet
				seq := uint16(10)
				for i, f := range frames {
					frags := fragment(f, 2)
					ps = append(ps, packet{seq, frags[0]})
					if i == 3 {
						ps = append(ps, packet{seq, frags[0]})
					}
					ps = append(ps, packet{seq + 1, frags[1]})
					seq += 2
				}
				return ps
			},
			bad: 1, // the abandoned first copy
		},
		{
			name: "non-fragmented packet interleaved into a fragmented frame",
			build: func() []packet {
				var ps []packet
				seq := uint16(10)
				frags := fragment(frames[1], 2)
				ps = append(ps, packet{seq, whole(frames[0])}, packet{seq + 1, frags[0]},
					packet{seq + 2, whole(frames[2])}, packet{seq + 3, frags[1]})
				for _, f := range frames[3:] {
					ps = append(ps, packet{seq + 4, whole(f)})
					seq++
				}
				return ps
			},
			drop: map[int]bool{1: true},
			bad:  2, // the abandoned start, then the orphaned last fragment
		},
		{
			name: "last fragment truncated",
			build: func() []packet {
				var ps []packet
				seq := uint16(10)
				for i, f := range frames {
					frags := fragment(f, 2)
					if i == 4 {
						frags[1] = frags[1][:len(frags[1])-1]
					}
					ps = append(ps, packet{seq, frags[0]}, packet{seq + 1, frags[1]})
					seq += 2
				}
				return ps
			},
			drop: map[int]bool{4: true},
			bad:  1,
		},
		{
			name: "fragments overflow the declared frame",
			build: func() []packet {
				var ps []packet
				seq := uint16(10)
				for i, f := range frames {
					frags := fragment(f, 2)
					if i == 0 {
						frags[1] = append(frags[1], 0, 0, 0)
					}
					ps = append(ps, packet{seq, frags[0]}, packet{seq + 1, frags[1]})
					seq += 2
				}
				return ps
			},
			drop: map[int]bool{0: true},
			bad:  1,
		},
	}
	for _, tc := range cases {
		got, bad := receive(t, tc.build())
		if bad != tc.bad {
			t.Errorf("%s: %d packets reported malformed, want %d", tc.name, bad, tc.bad)
		}
		if want := referencePCM(t, frames, tc.drop); !bytes.Equal(got, want) {
			t.Errorf("%s: PCM is not the stream minus the damaged frame", tc.name)
		}
	}
}

func TestA2DPNonFragmentedPacketFraming(t *testing.T) {
	r := testRand(8)
	frames := a2dpFrames(&r, 3)
	var a A2DPAssembler
	// Declared count matches: all frames.
	if got, err := a.Push(1, whole(frames...)); err != nil || len(got) != 3*len(frames[0]) {
		t.Fatalf("whole packet: %d octets, %v", len(got), err)
	}
	// Trailing octets beyond the declared frames: frames kept, tail reported.
	p := append(whole(frames[0], frames[1]), 0x9c, 1, 2)
	if got, err := a.Push(2, p); err == nil || len(got) != 2*len(frames[0]) {
		t.Fatalf("trailing octets: %d octets, %v", len(got), err)
	}
	// Count larger than what the packet holds.
	p = whole(frames[0])
	p[0] = 2
	if got, err := a.Push(3, p); err == nil || len(got) != len(frames[0]) {
		t.Fatalf("short packet: %d octets, %v", len(got), err)
	}
	// A payload that does not start with a frame is dropped, not searched.
	p = whole(frames[0])
	p = append(p[:1], p[2:]...)
	if got, err := a.Push(4, p); err == nil || len(got) != 0 {
		t.Fatalf("misaligned payload: %d octets, %v", len(got), err)
	}
	if got, err := a.Push(5, []byte{0}); err == nil || len(got) != 0 {
		t.Fatalf("zero frames: %d octets, %v", len(got), err)
	}
}

// TestA2DPCaptureFragmentedAtMisalignedSizes is the capture whose misaligned
// cuts used to hang the decoder: fragmented at sizes that do not divide the
// frame, it reassembles to the same PCM as the unfragmented capture; cut into
// raw packets at arbitrary boundaries, only packets that are exact runs of
// whole frames are accepted, and nothing hangs.
func TestA2DPCaptureFragmentedAtMisalignedSizes(t *testing.T) {
	data, err := os.ReadFile("testdata/frame.sbc")
	if err != nil {
		t.Fatal(err)
	}
	var frames [][]byte
	for off := 0; off < len(data); {
		n, _ := frameLength(data[off:])
		frames = append(frames, data[off:off+n])
		off += n
	}
	want := referencePCM(t, frames, nil)
	for _, k := range []int{2, 3, 5, 7} {
		var ps []packet
		seq := uint16(0)
		for _, f := range frames {
			for _, frag := range fragment(f, k) {
				ps = append(ps, packet{seq, frag})
				seq++
			}
		}
		got, bad := receive(t, ps)
		if bad != 0 || !bytes.Equal(got, want) {
			t.Fatalf("%d fragments: %d malformed, PCM equal=%t", k, bad, bytes.Equal(got, want))
		}
	}
	frameLen := len(frames[0])
	for _, chunk := range []int{7, 64, 119, 121, 240, 333, 1000} {
		var a A2DPAssembler
		accepted := 0
		promptly(t, "raw packets", func() {
			for off := 0; off < len(data); off += chunk {
				got, err := a.Raw(data[off:min(off+chunk, len(data))])
				exact := off%frameLen == 0 && (min(off+chunk, len(data))-off)%frameLen == 0
				if exact != (err == nil) || (len(got) > 0) != exact {
					t.Errorf("chunk %d at %d: %d octets, %v (whole frames: %t)", chunk, off, len(got), err, exact)
				}
				if err == nil {
					accepted++
				}
			}
		})
		if chunk%frameLen == 0 && accepted == 0 {
			t.Errorf("chunk %d: no packet accepted", chunk)
		}
	}
}

func TestDecodeFramesSkipsOnlyTheBadFrame(t *testing.T) {
	r := testRand(12)
	frames := a2dpFrames(&r, 4)
	bad := append([]byte(nil), frames[2]...)
	bad[2] = 1 // bitpool 1: invalid, same length class is irrelevant
	// Keep the length the header implies so neighbours stay aligned.
	n, _ := frameLength(bad)
	bad = append(bad[:min(n, len(bad))], make([]byte, max(0, n-len(bad)))...)
	stream := append(append(append(append([]byte{}, frames[0]...), frames[1]...), bad...), frames[3]...)
	pcm, _, _, err := NewDecoder().DecodeFrames(stream)
	if err == nil {
		t.Fatal("the invalid frame was not reported")
	}
	if want := referencePCM(t, frames, map[int]bool{2: true}); !bytes.Equal(pcm, want) {
		t.Fatal("neighbours of the invalid frame did not decode as without it")
	}
}
