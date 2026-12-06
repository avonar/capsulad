package sbc

import (
	"errors"
	"fmt"
)

// A2DP carries SBC in RTP packets whose payload starts with a one-octet SBC
// media payload header (A2DP specification, section 4.3.4):
//
//	bit 7    F  the packet carries a fragment of one frame
//	bit 6    S  first fragment of the frame
//	bit 5    L  last fragment of the frame
//	bit 4    reserved
//	bits 3-0 number of frames (F = 0), or number of remaining fragments
//	         including this one (F = 1)
//
// A non-fragmented packet holds a whole number of back-to-back frames. A frame
// larger than the link MTU is split over consecutive packets, one fragment
// each. Frames are self-delimiting (the header gives the length), so the
// assembler below never searches sample data for a sync word.

// MaxFrameLength is the longest SBC frame the specification allows: dual
// channel, 16 blocks, 8 subbands at the largest legal bitpool (128) is
// 4 header octets plus 4160 bits = 524 octets. TestMaxFrameLength derives it
// exhaustively.
const MaxFrameLength = 524

var (
	errNoFrames         = errors.New("sbc: A2DP packet declares no frames")
	errFrameMisaligned  = errors.New("sbc: A2DP payload does not start a frame where one is due")
	errFrameTruncated   = errors.New("sbc: A2DP payload ends inside a frame")
	errFragmentOrphan   = errors.New("sbc: continuation fragment without a start")
	errFragmentGap      = errors.New("sbc: fragment sequence broken (lost, reordered or duplicated packet)")
	errFragmentBad      = errors.New("sbc: inconsistent fragment header")
	errFragmentOverflow = errors.New("sbc: fragments exceed the declared frame")
	errFragmentAborted  = errors.New("sbc: fragmented frame abandoned before its last fragment")
)

// A2DPAssembler turns A2DP SBC media payloads into whole, aligned SBC frames,
// reassembling fragmented frames. It holds at most one partial frame and
// needs no timer: a fragment that never completes is discarded by the next
// packet that cannot continue it. It belongs to one stream; use a new one (or
// Reset) when the stream or its configuration changes. Not safe for
// concurrent use.
type A2DPAssembler struct {
	frag     [MaxFrameLength]byte
	fragLen  int
	fragWant int // the frame's length once its header has arrived
	fragLeft int // fragments still expected after the last one received
	nextSeq  uint16
	inFrag   bool
}

// Reset discards any partially reassembled frame.
func (a *A2DPAssembler) Reset() {
	a.inFrag = false
	a.fragLen, a.fragWant, a.fragLeft = 0, 0, 0
}

// Push takes one A2DP media payload (beginning with the SBC payload header
// octet) and the packet's RTP sequence number. It returns the whole frames
// the packet completes, back to back, and an error describing anything it
// had to drop. Both may be non-nil: the complete frames ahead of a malformed
// tail are still returned. The returned slice aliases payload or the
// assembler and is valid until the next call.
func (a *A2DPAssembler) Push(seq uint16, payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, errNoFrames
	}
	h := payload[0]
	data := payload[1:]
	if h&0x80 == 0 {
		var dropped error
		if a.inFrag {
			a.Reset()
			dropped = errFragmentAborted
		}
		count := int(h & 0x0f)
		if count == 0 {
			return nil, errors.Join(dropped, errNoFrames)
		}
		frames, err := wholeFrames(data, count)
		return frames, errors.Join(dropped, err)
	}
	return a.pushFragment(seq, h, data)
}

// Raw takes a packet that carries bare SBC frames with no RTP or A2DP
// header. Without a payload header nothing vouches for the framing, so the
// packet is accepted only when it is exactly a whole number of back-to-back
// frames from its first octet; otherwise all of it is dropped (a packet that
// merely starts with a sample byte equal to the sync word would not chain to
// its end). It is never searched for a frame. It discards a partial
// fragmented frame.
func (a *A2DPAssembler) Raw(data []byte) ([]byte, error) {
	var dropped error
	if a.inFrag {
		a.Reset()
		dropped = errFragmentAborted
	}
	frames, err := wholeFrames(data, 0)
	if err != nil {
		return nil, errors.Join(dropped, err)
	}
	return frames, dropped
}

// wholeFrames returns the leading complete frames of data. With count > 0
// exactly count frames must fill data; with count == 0 frames are taken
// until data ends.
func wholeFrames(data []byte, count int) ([]byte, error) {
	off := 0
	for i := 0; count == 0 || i < count; i++ {
		if off == len(data) {
			if count == 0 && off > 0 {
				return data, nil
			}
			return data[:off], errFrameTruncated
		}
		rest := data[off:]
		if len(rest) < 4 || rest[0] != syncWord {
			if len(rest) < 4 && rest[0] == syncWord {
				return data[:off], errFrameTruncated
			}
			return data[:off], errFrameMisaligned
		}
		n, _ := frameLength(rest)
		if n > len(rest) {
			return data[:off], errFrameTruncated
		}
		off += n
	}
	if off != len(data) {
		return data[:off], fmt.Errorf("sbc: %d octets after the %d declared frame(s)", len(data)-off, count)
	}
	return data, nil
}

func (a *A2DPAssembler) pushFragment(seq uint16, h byte, data []byte) ([]byte, error) {
	start, last := h&0x40 != 0, h&0x20 != 0
	left := int(h & 0x0f)
	var dropped error
	if start {
		if a.inFrag {
			dropped = errFragmentAborted
		}
		a.Reset()
		a.inFrag = true
	} else {
		if !a.inFrag {
			return nil, errFragmentOrphan
		}
		if seq != a.nextSeq || left != a.fragLeft {
			a.Reset()
			return nil, errFragmentGap
		}
	}
	if left == 0 || (last && left != 1) || (!last && left == 1) {
		a.Reset()
		return nil, errors.Join(dropped, errFragmentBad)
	}
	if a.fragLen+len(data) > len(a.frag) {
		a.Reset()
		return nil, errors.Join(dropped, errFragmentOverflow)
	}
	a.fragLen += copy(a.frag[a.fragLen:], data)
	a.fragLeft = left - 1
	a.nextSeq = seq + 1
	if a.fragWant == 0 && a.fragLen >= 4 {
		if a.frag[0] != syncWord {
			a.Reset()
			return nil, errors.Join(dropped, errFrameMisaligned)
		}
		a.fragWant, _ = frameLength(a.frag[:a.fragLen])
	}
	if a.fragWant > 0 && a.fragLen > a.fragWant {
		a.Reset()
		return nil, errors.Join(dropped, errFragmentOverflow)
	}
	if !last {
		return nil, dropped
	}
	n := a.fragLen
	complete := a.fragWant > 0 && n == a.fragWant
	a.inFrag = false
	a.fragLeft, a.fragWant = 0, 0
	a.fragLen = 0
	if !complete {
		return nil, errors.Join(dropped, errFrameTruncated)
	}
	// a.frag is not written again before the next Push.
	return a.frag[:n], dropped
}

// DecodeFrames decodes data that holds whole SBC frames back to back from its
// first octet, such as A2DPAssembler output. It never searches for a sync
// word. A frame that fails to decode is skipped (its header still gives its
// length) without affecting its neighbours; decoding stops only where data no
// longer starts a complete frame. The first error is returned with the PCM of
// the frames that decoded. The PCM is freshly allocated, as with Decode.
func (d *Decoder) DecodeFrames(data []byte) (pcm []byte, rate, channels int, err error) {
	if size := alignedSize(data); size > 0 {
		pcm = make([]byte, 0, size)
	}
	for len(data) > 0 {
		if len(data) < 4 || data[0] != syncWord {
			err = cmpErr(err, errFrameMisaligned)
			break
		}
		n, _ := frameLength(data)
		if n > len(data) {
			err = cmpErr(err, errFrameTruncated)
			break
		}
		var r, c int
		var ferr error
		pcm, r, c, ferr = d.decodeFrame(pcm, data[:n])
		if ferr != nil {
			err = cmpErr(err, ferr)
		} else {
			rate, channels = r, c
		}
		data = data[n:]
	}
	if rate == 0 {
		rate, channels = d.rate, d.channels
	}
	return nilIfEmpty(pcm), rate, channels, err
}

func cmpErr(first, next error) error {
	if first != nil {
		return first
	}
	return next
}

// alignedSize is the PCM size of the aligned frames at the start of data.
func alignedSize(data []byte) int {
	size := 0
	for len(data) >= 4 && data[0] == syncWord {
		n, _ := frameLength(data)
		if n > len(data) {
			break
		}
		size += pcmSize(data[1])
		data = data[n:]
	}
	return size
}

// pcmSize is the S16LE size of one frame with header octet d1.
func pcmSize(d1 byte) int {
	channels := 1
	if (d1>>2)&3 != 0 {
		channels = 2
	}
	return blockValues[int(d1>>4)&3] * bandValues[int(d1)&1] * channels * 2
}
