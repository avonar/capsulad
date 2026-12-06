package sbc

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Reference comparison against an independent decoder (FFmpeg's SBC
// decoder). testdata/reference holds, for each vector, the SBC stream
// (<name>.sbc) and FFmpeg's decoded output (<name>.ffmpeg.s16, S16LE
// interleaved); testdata/reference/README describes how they were made.
//
// Fixed-point decoders differ in rounding, so the comparison is a tolerance,
// not equality. The tolerance is set from the same measure taken on the
// 8-subband path, whose decoder has been verified sample-for-sample against
// sbcdec and the Android reference: the 4-subband path must be at least as
// close to FFmpeg as that.

// bitWriter packs MSB-first bit fields.
type bitWriter struct {
	buf []byte
	n   int
}

func (w *bitWriter) write(v uint32, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if v>>uint(i)&1 != 0 {
			w.buf[len(w.buf)-1] |= 0x80 >> uint(w.n%8)
		}
		w.n++
	}
}

// sbcCRC8 is the SBC header CRC (polynomial x^8+x^4+x^3+x^2+1, initial 0x0F)
// over the given bits, MSB first.
func sbcCRC8(data []byte, bits int) byte {
	crc := byte(0x0f)
	for i := 0; i < bits; i++ {
		bit := data[i/8] >> (7 - uint(i%8)) & 1
		top := crc >> 7
		crc <<= 1
		if top^bit != 0 {
			crc ^= 0x1d
		}
	}
	return crc
}

// packFrame builds a conforming SBC frame for any subband count: bit-packed
// join field (reserved last bit zero), scale factors up to sfMax, a correct
// CRC, and pseudo-random sample bits. Unlike buildFrame (whose output the
// golden corpus pins), it is a strict encoder of the side information.
func packFrame(r *testRand, s frameSpec) []byte {
	blocks := []int{4, 8, 12, 16}[s.blkIdx]
	subbands := []int{4, 8}[s.sbIdx]
	channels := 1
	if s.mode != 0 {
		channels = 2
	}
	n := testFrameLength(blocks, s.mode, subbands, s.bitpool)
	w := &bitWriter{}
	w.write(0x9c, 8)
	w.write(uint32(s.rateIdx<<6|s.blkIdx<<4|s.mode<<2|s.alloc<<1|s.sbIdx), 8)
	w.write(uint32(s.bitpool), 8)
	w.write(0, 8) // CRC, filled below
	if s.mode == 3 {
		j := uint32(r.next()>>40) & (1<<uint(subbands) - 2)
		w.write(j, subbands)
	}
	for i := 0; i < channels*subbands; i++ {
		w.write(uint32(int(r.next()>>40)%(s.sfMax+1)), 4)
	}
	// CRC covers octets 1-2 and the side information after the CRC octet.
	side := w.n - 32
	crcIn := append([]byte{w.buf[1], w.buf[2]}, w.buf[4:]...)
	w.buf[3] = sbcCRC8(crcIn, 16+side)
	for w.n < 8*n {
		w.write(uint32(r.next()>>63), 1)
	}
	return w.buf
}

type refVector struct {
	name     string
	subbands int
}

func readS16(t *testing.T, path string) []int16 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return out
}

type refError struct {
	max     int
	rms     float64
	samples int
	peak    int
}

func compareWithFFmpeg(t *testing.T, name string) refError {
	t.Helper()
	stream, err := os.ReadFile(filepath.Join("testdata/reference", name+".sbc"))
	if err != nil {
		t.Fatal(err)
	}
	want := readS16(t, filepath.Join("testdata/reference", name+".ffmpeg.s16"))
	pcm, _, _, err := NewDecoder().DecodeFrames(stream)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if len(pcm)/2 != len(want) {
		t.Fatalf("%s: %d samples, FFmpeg produced %d", name, len(pcm)/2, len(want))
	}
	var e refError
	var sum float64
	for i, w := range want {
		g := int(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
		d := g - int(w)
		if d < 0 {
			d = -d
		}
		e.max = max(e.max, d)
		e.peak = max(e.peak, int(math.Abs(float64(w))))
		sum += float64(d * d)
	}
	e.samples = len(want)
	e.rms = math.Sqrt(sum / float64(len(want)))
	return e
}

// TestFourSubbandsMatchFFmpeg compares every 4-subband vector with FFmpeg and
// holds it to the bound the 8-subband vectors meet.
func TestFourSubbandsMatchFFmpeg(t *testing.T) {
	entries, err := os.ReadDir("testdata/reference")
	if err != nil {
		t.Fatal(err)
	}
	worst := map[int]refError{}
	count := map[int]int{}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".sbc")
		if !ok {
			continue
		}
		stream, _ := os.ReadFile(filepath.Join("testdata/reference", e.Name()))
		subbands := []int{4, 8}[stream[1]&1]
		r := compareWithFFmpeg(t, name)
		t.Logf("%-28s %d subbands: max |diff| %d LSB, RMS %.3f LSB over %d samples (peak %d)", name, subbands, r.max, r.rms, r.samples, r.peak)
		w := worst[subbands]
		worst[subbands] = refError{max: max(w.max, r.max), rms: math.Max(w.rms, r.rms)}
		count[subbands]++
	}
	if count[4] == 0 || count[8] == 0 {
		t.Fatalf("reference vectors: %d with 4 subbands, %d with 8", count[4], count[8])
	}
	t.Logf("worst 8-subband: max %d RMS %.3f; worst 4-subband: max %d RMS %.3f", worst[8].max, worst[8].rms, worst[4].max, worst[4].rms)
	// The bound: the 8-subband path's worst case, which is the accuracy the
	// shipped decoder already has against FFmpeg.
	if worst[4].max > max(worst[8].max, 2) || worst[4].rms > math.Max(worst[8].rms, 1) {
		t.Fatalf("4-subband error (max %d, RMS %.3f) exceeds the 8-subband path's (max %d, RMS %.3f)",
			worst[4].max, worst[4].rms, worst[8].max, worst[8].rms)
	}
}

// TestWriteSyntheticVectors writes packFrame streams for the configurations
// FFmpeg's encoder cannot produce (SNR allocation, dual channel, every rate
// and block count) when SBC_VECTOR_OUT names a directory. The script in
// testdata/reference/README decodes them with FFmpeg.
func TestWriteSyntheticVectors(t *testing.T) {
	dir := os.Getenv("SBC_VECTOR_OUT")
	if dir == "" {
		t.Skip("SBC_VECTOR_OUT not set")
	}
	r := testRand(0x4b5b)
	for _, sb := range []int{0, 1} {
		for _, s := range []frameSpec{
			{rateIdx: 0, blkIdx: 0, mode: 0, alloc: 1, bitpool: 20, sfMax: 9},
			{rateIdx: 1, blkIdx: 1, mode: 1, alloc: 1, bitpool: 30, sfMax: 9},
			{rateIdx: 2, blkIdx: 2, mode: 2, alloc: 0, bitpool: 40, sfMax: 9},
			{rateIdx: 3, blkIdx: 3, mode: 3, alloc: 1, bitpool: 35, sfMax: 9},
			{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, bitpool: 53, sfMax: 9},
			{rateIdx: 3, blkIdx: 1, mode: 1, alloc: 0, bitpool: 2, sfMax: 9},
		} {
			s.sbIdx = sb
			var stream []byte
			for i := 0; i < 12; i++ {
				stream = append(stream, packFrame(&r, s)...)
			}
			name := fmt.Sprintf("synthetic-%s.sbc", s.name())
			if err := os.WriteFile(filepath.Join(dir, name), stream, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}
