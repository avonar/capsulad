// Package sbc decodes Bluetooth SBC frames.
//
// The fixed-point allocation/dequantisation and the 8-subband synthesis
// follow the Apache-2.0 Android SBC decoder (Copyright 2014 The Android Open
// Source Project, Copyright 2003-2004 Open Interface North America, Inc.);
// the implementation here is a Go translation for the framework's A2DP sink.
// The 4-subband synthesis (synthesis4.go) implements the filterbank of the
// A2DP specification's SBC appendix directly, in the same fixed-point
// manner, and is checked against FFmpeg's decoder.
package sbc

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const syncWord = 0x9c

var (
	freqValues  = [4]int{16000, 32000, 44100, 48000}
	blockValues = [4]int{4, 8, 12, 16}
	bandValues  = [2]int{4, 8}
)

// Decoder keeps the synthesis filter history across SBC frames.
//
// A Decoder is not safe for concurrent use: it belongs to one stream and is
// driven by that stream's reader. Besides the filter history it holds the
// per-frame scratch (scale factors, allocation and subband samples), so
// steady-state decoding allocates only the PCM slice it returns.
type Decoder struct {
	rate      int
	channels  int
	subbands  int
	filter    [2][768]int16 // 8-subband synthesis history
	v4        [2][400]int32 // 4-subband synthesis history (V, as a sliding window)
	offset    int
	started   bool
	lastError error

	// minBitpool/maxBitpool is the range negotiated for the stream; zero
	// means only the SBC structural limits apply.
	minBitpool, maxBitpool int

	sf   [2 * 8]int8
	bits [2 * 8]uint8
	need [2 * 8]uint8
	sub  [16 * 2 * 8]int32
}

func NewDecoder() *Decoder { return &Decoder{} }

// SetBitpoolRange restricts accepted frames to the bitpool range negotiated
// for the stream (the A2DP configuration's minimum and maximum bitpool
// octets). A source must not exceed what it configured, so a frame outside
// the range is rejected as malformed. An invalid range (outside 2..250 or
// min > max) is refused and leaves the decoder unchanged.
func (d *Decoder) SetBitpoolRange(min, max int) error {
	if min < 2 || max > 250 || min > max {
		return fmt.Errorf("sbc: invalid bitpool range %d..%d", min, max)
	}
	d.minBitpool, d.maxBitpool = min, max
	return nil
}

// MaxBitpool is the largest bitpool the SBC specification allows for a
// channel mode (0 mono, 1 dual channel, 2 stereo, 3 joint stereo) and
// subband count: 16 per subband for mono and dual channel (bits are
// allocated per channel), 32 per subband for stereo and joint stereo.
func MaxBitpool(mode, subbands int) int {
	if mode == 0 || mode == 1 {
		return 16 * subbands
	}
	return 32 * subbands
}

// checkBitpool rejects a frame whose bitpool the specification (2..
// MaxBitpool) or the negotiated range forbids. Beyond being malformed, a
// bitpool above what the subbands can spend is exactly the input the bit
// allocation could never satisfy.
func (d *Decoder) checkBitpool(fi frameInfo) error {
	if fi.bitpool < 2 || fi.bitpool > MaxBitpool(fi.mode, fi.subbands) {
		return fmt.Errorf("sbc: bitpool %d invalid for this frame (2..%d)", fi.bitpool, MaxBitpool(fi.mode, fi.subbands))
	}
	if d.maxBitpool != 0 && (fi.bitpool < d.minBitpool || fi.bitpool > d.maxBitpool) {
		return fmt.Errorf("sbc: bitpool %d outside the negotiated %d..%d", fi.bitpool, d.minBitpool, d.maxBitpool)
	}
	return nil
}

func (d *Decoder) reset(rate, channels, subbands int) {
	d.rate, d.channels, d.subbands = rate, channels, subbands
	d.filter = [2][768]int16{}
	d.v4 = [2][400]int32{}
	d.offset = 0
	d.started = true
}

// Decode decodes every complete SBC frame in data and returns S16LE PCM.
//
// The returned slice is freshly allocated on every call and never reused by
// the decoder, so a caller may hand it off (for example queue it to the
// mixer) without copying. It is nil when no frame decoded.
func (d *Decoder) Decode(data []byte) (pcm []byte, rate, channels int, err error) {
	if size := decodedSize(data); size > 0 {
		pcm = make([]byte, 0, size)
	}
	for len(data) > 0 {
		off := 0
		for off < len(data) && data[off] != syncWord {
			off++
		}
		if off > 0 {
			data = data[off:]
		}
		if len(data) < 4 {
			break
		}
		n, err := frameLength(data)
		if err != nil {
			return nilIfEmpty(pcm), d.rate, d.channels, err
		}
		if n > len(data) {
			// The caller will provide the rest on the next packet.
			break
		}
		var r, c int
		pcm, r, c, err = d.decodeFrame(pcm, data[:n])
		if err != nil {
			return nilIfEmpty(pcm), d.rate, d.channels, err
		}
		rate, channels = r, c
		data = data[n:]
	}
	if rate == 0 {
		rate, channels = d.rate, d.channels
	}
	return nilIfEmpty(pcm), rate, channels, nil
}

// nilIfEmpty keeps Decode's historical result: nil, not an empty slice, when
// no frame decoded.
func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// decodedSize walks data the way Decode does and returns an upper bound for
// the PCM it can produce, so Decode allocates its result once. It decodes
// nothing and reports nothing; an overestimate only costs capacity.
func decodedSize(data []byte) int {
	size := 0
	for len(data) > 0 {
		off := 0
		for off < len(data) && data[off] != syncWord {
			off++
		}
		data = data[off:]
		if len(data) < 4 {
			break
		}
		n, err := frameLength(data)
		if err != nil || n > len(data) {
			break
		}
		size += pcmSize(data[1])
		data = data[n:]
	}
	return size
}

type frameInfo struct {
	rate, blocks, mode, alloc, subbands, channels, bitpool int
	join                                                   byte
	frameLen                                               int
}

func parseHeader(frame []byte) (frameInfo, error) {
	var fi frameInfo
	if len(frame) < 4 {
		return fi, errors.New("sbc: short header")
	}
	if frame[0] != syncWord {
		return fi, errors.New("sbc: bad sync word")
	}
	d1 := frame[1]
	rateIndex := int(d1>>6) & 3
	blockIndex := int(d1>>4) & 3
	mode := int(d1>>2) & 3
	subbandIndex := int(d1) & 1
	fi.rate = freqValues[rateIndex]
	fi.blocks = blockValues[blockIndex]
	fi.mode = mode
	fi.alloc = int(d1>>1) & 1
	fi.subbands = bandValues[subbandIndex]
	fi.channels = 1
	if mode != 0 {
		fi.channels = 2
	}
	fi.bitpool = int(frame[2])
	fi.frameLen, _ = frameLength(frame)
	return fi, nil
}

// frameLength implements the SBC frame-length formula.
func frameLength(frame []byte) (int, error) {
	if len(frame) < 4 || frame[0] != syncWord {
		return 0, errors.New("sbc: bad frame")
	}
	fi, err := parseHeaderNoLength(frame)
	if err != nil {
		return 0, err
	}
	nbits := fi.blocks * fi.bitpool
	result := nbits
	if fi.mode == 3 { // joint stereo
		result += fi.subbands + 8*fi.subbands
	} else {
		if fi.mode == 1 { // dual channel
			result += nbits
		}
		if fi.mode == 0 {
			result += 4 * fi.subbands
		} else {
			result += 8 * fi.subbands
		}
	}
	return 4 + (result+7)/8, nil
}

// parseHeaderNoLength avoids the frameLength recursion.
func parseHeaderNoLength(frame []byte) (frameInfo, error) {
	var fi frameInfo
	if len(frame) < 4 || frame[0] != syncWord {
		return fi, errors.New("sbc: bad header")
	}
	d1 := frame[1]
	fi.rate = freqValues[int(d1>>6)&3]
	fi.blocks = blockValues[int(d1>>4)&3]
	fi.mode = int(d1>>2) & 3
	fi.alloc = int(d1>>1) & 1
	fi.subbands = bandValues[int(d1)&1]
	fi.channels = 1
	if fi.mode != 0 {
		fi.channels = 2
	}
	fi.bitpool = int(frame[2])
	return fi, nil
}

// bitReader reads MSB-first bit fields. It buffers up to 64 bits so a field
// costs a shift rather than a loop per bit. A read that does not fit in the
// remaining input fails without consuming anything, exactly like the
// original bit-at-a-time reader.
type bitReader struct {
	data  []byte
	pos   int    // next byte of data to load into cache
	cache uint64 // buffered bits, the next one in bit 63
	n     uint   // number of buffered bits
}

var errBitstreamExhausted = errors.New("sbc: bitstream exhausted")

func newBitReader(data []byte) bitReader { return bitReader{data: data} }

func (r *bitReader) read(n uint) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if n > 16 {
		return 0, fmt.Errorf("sbc: %d-bit read", n)
	}
	if r.n < n {
		r.refill()
		if r.n < n {
			return 0, errBitstreamExhausted
		}
	}
	v := uint32(r.cache >> (64 - n))
	r.cache <<= n
	r.n -= n
	return v, nil
}

// refill tops up the cache; it is only called with r.n < 16. The buffered
// bits always end on the byte boundary at r.pos, and cache bits beyond r.n
// are either zero or already the following stream bits, so OR-ing a fresh
// load over them is exact.
func (r *bitReader) refill() {
	if r.pos+8 <= len(r.data) {
		r.cache |= binary.BigEndian.Uint64(r.data[r.pos:]) >> r.n
		k := (63 - r.n) >> 3
		r.pos += int(k)
		r.n += k << 3
		return
	}
	for r.n <= 56 && r.pos < len(r.data) {
		r.cache |= uint64(r.data[r.pos]) << (56 - r.n)
		r.pos++
		r.n += 8
	}
}

var dequantLongScaled = [17]uint32{
	0, 0, 0x1ee9e116, 0x0d3fa99c, 0x062ec69e, 0x02fddbfa, 0x0178d9f5,
	0x00baf129, 0x005d1abe, 0x002e760d, 0x00173536, 0x000b9928,
	0x0005cc37, 0x0002e604, 0x000172fc, 0x0000b97d, 0x00005cbe,
}

const dequantScaledOffset = 1555931970

func dequant(raw uint32, scaleFactor, bits int) int32 {
	if bits <= 1 {
		return 0
	}
	d := (raw*2 + 1) * dequantLongScaled[bits]
	result := int32(d - dequantScaledOffset)
	return result >> uint(15-scaleFactor)
}

// offset4 and offset8 are the SBC loudness-allocation offsets per sampling
// frequency (16, 32, 44.1, 48 kHz) for 4 and 8 subbands (A2DP appendix B).
var offset4 = [4][4]int8{
	{-1, 0, 0, 0},
	{-2, 0, 0, 1},
	{-2, 0, 0, 1},
	{-2, 0, 0, 1},
}

var offset8 = [4][8]int8{
	{-2, 0, 0, 0, 0, 0, 0, 1},
	{-3, 0, 0, 0, 0, 0, 1, 2},
	{-4, 0, 0, 0, 0, 0, 1, 2},
	{-4, 0, 0, 0, 0, 0, 1, 2},
}

// maxExcessPasses bounds the mono/dual-channel loop that hands leftover bits
// to subbands. A visit to a subband either adds a bit or finds it at 16, so
// after 17 passes every subband is at 16; that is a 16*subbands total, which
// a valid bitpool cannot exceed, so excess is spent before the cap. The cap
// only matters for input checkBitpool already rejects: it makes the loop
// finite by construction rather than by validation alone.
const maxExcessPasses = 17

func (d *Decoder) bitAllocation(fi frameInfo, sf []int8) ([]uint8, error) {
	n := fi.subbands
	// Every entry is assigned by allocAdjusted below before it is read.
	bits := d.bits[:fi.channels*n]
	switch fi.mode {
	case 0: // mono
		need, count := bitneed(fi, sf, 0, d.need[:n])
		adjust, excess := adjustToFitExcess(fi.bitpool, need, n, count)
		for sb := 0; sb < n; sb++ {
			excess = allocAdjusted(&bits[sb], int(need[sb])+adjust, excess)
		}
		for i := 0; excess > 0 && i < maxExcessPasses*n; i++ {
			excess = allocExcess(&bits[i%n], excess)
		}
	case 1: // dual channel
		for ch := 0; ch < 2; ch++ {
			need, count := bitneed(fi, sf, ch, d.need[:n])
			adjust, excess := adjustToFitExcess(fi.bitpool, need, n, count)
			for sb := 0; sb < n; sb++ {
				excess = allocAdjusted(&bits[ch*n+sb], int(need[sb])+adjust, excess)
			}
			for i := 0; excess > 0 && i < maxExcessPasses*n; i++ {
				excess = allocExcess(&bits[ch*n+i%n], excess)
			}
		}
	default: // stereo or joint stereo
		need := d.need[:2*n]
		count := 0
		bitneed(fi, sf, 0, need[:n])
		bitneed(fi, sf, 1, need[n:])
		for _, v := range need {
			if v > 1 {
				count += int(v)
			}
		}
		adjust, excess := adjustToFitExcess(fi.bitpool, need, 2*n, count)
		for sb := 0; sb < n; sb++ {
			excess = allocAdjusted(&bits[sb], int(need[sb])+adjust, excess)
			excess = allocAdjusted(&bits[n+sb], int(need[n+sb])+adjust, excess)
		}
		for i := 0; excess > 0 && i < n; i++ {
			excess = allocExcess(&bits[i], excess)
			if excess == 0 {
				break
			}
			excess = allocExcess(&bits[n+i], excess)
		}
	}
	return bits, nil
}

// bitneed fills need (at least fi.subbands long) for channel ch and returns
// it with the total of its entries above one.
func bitneed(fi frameInfo, sf []int8, ch int, need []uint8) ([]uint8, int) {
	n := fi.subbands
	need = need[:n]
	base := ch * n
	count := 0
	if fi.alloc == 1 { // SNR
		for sb := 0; sb < n; sb++ {
			v := sf[base+sb]
			need[sb] = uint8(v)
			if v > 1 {
				count += int(v)
			}
		}
		return need, count
	}
	// Loudness: offset depends on sampling-frequency index.
	freqIndex := 0
	switch fi.rate {
	case 32000:
		freqIndex = 1
	case 44100:
		freqIndex = 2
	case 48000:
		freqIndex = 3
	}
	off := offset8[freqIndex][:]
	if n == 4 {
		off = offset4[freqIndex][:]
	}
	for sb := 0; sb < n; sb++ {
		v := int(sf[base+sb])
		if v != 0 {
			v -= int(off[sb])
			if v > 0 {
				v /= 2
			}
			v += 5
		}
		need[sb] = uint8(v)
		if v > 1 {
			count += v
		}
	}
	return need, count
}

func adjustToFitExcess(bitpool int, need []uint8, subbands, count int) (int, int) {
	bitadjust := 8
	if count > bitpool {
		bitadjust = -8
	}
	maxAdjust := 0
	chop := 8
	for count != bitpool && chop != 0 {
		total := 0
		for i := 0; i < subbands; i++ {
			n := int(need[i]) + bitadjust
			if n < 2 {
				n = 0
			} else if n > 16 {
				n = 16
			}
			total += n
		}
		chop >>= 1
		if total > bitpool {
			bitadjust -= chop
		} else {
			maxAdjust = bitadjust
			count = total
			bitadjust += chop
		}
	}
	return maxAdjust, bitpool - count
}

func allocAdjusted(dest *uint8, bits, excess int) int {
	if bits < 16 {
		if bits > 1 {
			if excess > 0 {
				bits++
				excess--
			}
		} else if bits == 1 && excess > 1 {
			bits = 2
			excess -= 2
		} else {
			bits = 0
		}
	} else {
		bits = 16
	}
	*dest = uint8(bits)
	return excess
}

func allocExcess(dest *uint8, excess int) int {
	if *dest < 16 {
		*dest++
		return excess - 1
	}
	return excess
}
