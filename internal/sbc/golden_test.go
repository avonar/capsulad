package sbc

// The golden test pins the exact output of the decoder - PCM bytes, the
// reported format and the error text - for a broad set of SBC streams and for
// truncated and garbage input. The golden file was recorded from the original
// (allocating, bit-at-a-time) decoder; any optimisation must reproduce it bit
// for bit. Deliberate changes since, each limited to input the original
// decoder mishandled, are listed in testdata/golden-changes.txt. Regenerate
// only for an intended behaviour change, and record why there:
//
//	go test -ldflags '-linkmode=external' ./internal/sbc -run TestGolden -update

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/golden.txt from the current decoder")

const goldenPath = "testdata/golden.txt"

// testRand is a fixed xorshift64* generator so the synthetic streams never
// depend on the standard library's generator.
type testRand uint64

func (r *testRand) next() uint64 {
	x := uint64(*r)
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	*r = testRand(x)
	return x * 2685821657736338717
}

func (r *testRand) byte() byte { return byte(r.next() >> 56) }

// testFrameLength is an independent copy of the SBC frame-length formula.
func testFrameLength(blocks, mode, subbands, bitpool int) int {
	nbits := blocks * bitpool
	result := nbits
	if mode == 3 {
		result += subbands + 8*subbands
	} else {
		if mode == 1 {
			result += nbits
		}
		if mode == 0 {
			result += 4 * subbands
		} else {
			result += 8 * subbands
		}
	}
	return 4 + (result+7)/8
}

type frameSpec struct {
	rateIdx, blkIdx, mode, alloc, sbIdx, bitpool int
	// sfMax bounds the scale-factor nibbles; 15 is the full range.
	sfMax int
}

func (s frameSpec) name() string {
	return fmt.Sprintf("r%d-b%d-m%d-a%d-s%d-bp%d-sf%d", s.rateIdx, s.blkIdx, s.mode, s.alloc, s.sbIdx, s.bitpool, s.sfMax)
}

// buildFrame packs one syntactically valid SBC frame: a real header, scale
// factors in range and pseudo-random sample bits. The decoder does not check
// the CRC, so any byte there is acceptable.
func buildFrame(r *testRand, s frameSpec) []byte {
	blocks := []int{4, 8, 12, 16}[s.blkIdx]
	subbands := []int{4, 8}[s.sbIdx]
	channels := 1
	if s.mode != 0 {
		channels = 2
	}
	n := testFrameLength(blocks, s.mode, subbands, s.bitpool)
	f := make([]byte, n)
	f[0] = 0x9c
	f[1] = byte(s.rateIdx<<6 | s.blkIdx<<4 | s.mode<<2 | s.alloc<<1 | s.sbIdx)
	f[2] = byte(s.bitpool)
	f[3] = r.byte()
	pos := 4
	if s.mode == 3 {
		f[pos] = r.byte()
		pos++
	}
	for i := 0; i < channels*subbands/2 && pos < n; i++ {
		hi := int(r.next()>>40) % (s.sfMax + 1)
		lo := int(r.next()>>40) % (s.sfMax + 1)
		f[pos] = byte(hi<<4 | lo)
		pos++
	}
	for ; pos < n; pos++ {
		f[pos] = r.byte()
	}
	return f
}

// decodeRecord is one Decode/DecodeFrame result reduced to its observable
// parts.
func decodeRecord(pcm []byte, rate, channels int, err error) string {
	errText := "<nil>"
	if err != nil {
		errText = err.Error()
	}
	sum := sha256.Sum256(pcm)
	return fmt.Sprintf("len=%d nil=%t sha=%x rate=%d ch=%d err=%q", len(pcm), pcm == nil, sum[:8], rate, channels, errText)
}

// oldDecoderHung reports whether data contains a header the original decoder
// looped on forever: mono or dual channel with 8 subbands and a bitpool above
// 128, which the bit allocation could never spend. It is a conservative
// superset. The decoder now rejects those frames (hang_test.go pins that);
// the golden records them under separate keys so that every entry the
// original decoder produced keeps its exact inputs and decoder history.
func oldDecoderHung(data []byte) bool {
	for i := 0; i+2 < len(data); i++ {
		if data[i] != 0x9c {
			continue
		}
		mode := int(data[i+1]>>2) & 3
		if (mode == 0 || mode == 1) && data[i+1]&1 == 1 && data[i+2] > 128 {
			return true
		}
	}
	return false
}

type goldenSet struct {
	entries map[string]string
}

// goldenOriginal is set (SBC_GOLDEN_ORIGINAL=1) when this file is run
// against a checkout of the original decoder to re-derive what it produced;
// inputs it looped on are then not decoded. SBC_GOLDEN_DEBUG=<key prefix>
// prints the records of matching entries for such comparisons.
var goldenOriginal = os.Getenv("SBC_GOLDEN_ORIGINAL") != ""

func (g *goldenSet) add(key string, records []string) {
	if dbg := os.Getenv("SBC_GOLDEN_DEBUG"); dbg != "" && strings.HasPrefix(key, dbg) {
		fmt.Println(key, records)
	}
	h := sha256.New()
	for _, rec := range records {
		h.Write([]byte(rec))
		h.Write([]byte{'\n'})
	}
	g.entries[key] = hex.EncodeToString(h.Sum(nil)[:16])
}

func goldenBitpools(mode, subbands int) []int {
	if mode == 0 || mode == 1 {
		// Valid range is 2..16*subbands.
		return []int{2, 7, 19, 35, 16 * subbands}
	}
	// Stereo and joint stereo: 2..min(250, 32*subbands).
	return []int{2, 31, 53, 76, min(250, 32*subbands)}
}

func buildGolden(t *testing.T) *goldenSet {
	t.Helper()
	g := &goldenSet{entries: map[string]string{}}
	r := testRand(0x5bc0ffee12345678)

	// Every format combination, several bitpools, decoded frame by frame
	// (history carried across frames) and as one packet.
	for rateIdx := 0; rateIdx < 4; rateIdx++ {
		for blkIdx := 0; blkIdx < 4; blkIdx++ {
			for mode := 0; mode < 4; mode++ {
				for alloc := 0; alloc < 2; alloc++ {
					for sbIdx := 0; sbIdx < 2; sbIdx++ {
						subbands := []int{4, 8}[sbIdx]
						for _, bp := range goldenBitpools(mode, subbands) {
							for _, sfMax := range []int{15, 5} {
								s := frameSpec{rateIdx, blkIdx, mode, alloc, sbIdx, bp, sfMax}
								var frames [][]byte
								var stream []byte
								for i := 0; i < 6; i++ {
									f := buildFrame(&r, s)
									frames = append(frames, f)
									stream = append(stream, f...)
								}
								var recs []string
								dec := NewDecoder()
								for _, f := range frames {
									recs = append(recs, decodeRecord(dec.Decode(f)))
								}
								recs = append(recs, decodeRecord(NewDecoder().Decode(stream)))
								pcm, _, _, _ := NewDecoder().DecodeFrame(frames[0])
								recs = append(recs, decodeRecord(pcm, 0, 0, nil))
								g.add("fmt/"+s.name(), recs)
							}
						}
					}
				}
			}
		}
	}

	// Full PCM of the first frames of a few streams, beyond hashes.
	for i, s := range []frameSpec{
		{2, 3, 3, 1, 1, 53, 15}, // A2DP high quality: 44.1 kHz joint stereo
		{3, 3, 2, 0, 1, 51, 15}, // 48 kHz stereo, SNR
		{0, 0, 0, 1, 1, 19, 15}, // 16 kHz mono, 4 blocks
		{1, 2, 1, 0, 1, 35, 9},  // 32 kHz dual channel
	} {
		dec := NewDecoder()
		for k := 0; k < 3; k++ {
			pcm, rate, ch, err := dec.Decode(buildFrame(&r, s))
			key := fmt.Sprintf("full/%d/%s/%d", i, s.name(), k)
			g.entries[key] = fmt.Sprintf("rate=%d ch=%d err=%v pcm=%x", rate, ch, err, pcm)
		}
	}

	// A format change mid-stream resets the synthesis history.
	{
		dec := NewDecoder()
		var recs []string
		specs := []frameSpec{
			{2, 3, 3, 1, 1, 53, 15}, {2, 3, 3, 1, 1, 53, 15},
			{3, 3, 0, 1, 1, 30, 15}, {3, 3, 0, 1, 1, 30, 15},
			{2, 3, 3, 1, 1, 53, 15}, {2, 3, 1, 1, 1, 40, 15},
			{2, 3, 0, 1, 0, 30, 15}, {2, 3, 1, 1, 1, 40, 15},
		}
		for _, s := range specs {
			recs = append(recs, decodeRecord(dec.Decode(buildFrame(&r, s))))
		}
		g.add("switch", recs)
	}

	// The checked-in capture, delivered in packets of irregular size: frames
	// split across packets are dropped by design, which this pins too.
	fixture, err := os.ReadFile("testdata/frame.sbc")
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []int{1, 7, 64, 119, 120, 121, 240, 333, 1000, 4096} {
		dec := NewDecoder()
		var recs []string
		var hangRecs []string
		for off := 0; off < len(fixture); off += chunk {
			packet := fixture[off:min(off+chunk, len(fixture))]
			if oldDecoderHung(packet) {
				// A misaligned packet can expose a sample byte that reads
				// as a header the original decoder looped on. It is
				// recorded apart with a fresh decoder so the main sequence
				// keeps the history it was recorded with.
				recs = append(recs, "skipped")
				if goldenOriginal {
					hangRecs = append(hangRecs, "original decoder loops")
				} else {
					hangRecs = append(hangRecs, decodeRecord(NewDecoder().Decode(packet)))
				}
				continue
			}
			recs = append(recs, decodeRecord(dec.Decode(packet)))
		}
		g.add(fmt.Sprintf("fixture/chunk%d", chunk), recs)
		if len(hangRecs) > 0 {
			g.add(fmt.Sprintf("fixture-hang/chunk%d", chunk), hangRecs)
		}
	}

	// Truncated frames and streams: every prefix of a frame through
	// DecodeFrame, and every prefix of a three-frame stream through Decode.
	for i, s := range []frameSpec{
		{2, 3, 3, 1, 1, 53, 15}, {2, 3, 2, 0, 1, 53, 15},
		{1, 1, 0, 1, 1, 30, 15}, {0, 2, 1, 0, 1, 20, 15},
		{2, 3, 3, 1, 0, 30, 15},
	} {
		frame := buildFrame(&r, s)
		var recs []string
		for k := 0; k <= len(frame); k++ {
			recs = append(recs, decodeRecord(NewDecoder().DecodeFrame(frame[:k])))
		}
		g.add(fmt.Sprintf("trunc/frame/%d", i), recs)
		stream := append(append(buildFrame(&r, s), buildFrame(&r, s)...), buildFrame(&r, s)...)
		recs = recs[:0]
		for k := 0; k <= len(stream); k++ {
			recs = append(recs, decodeRecord(NewDecoder().Decode(stream[:k])))
		}
		g.add(fmt.Sprintf("trunc/stream/%d", i), recs)
	}

	// Garbage: random bytes with sync words sprinkled in, and valid streams
	// with corrupted bytes. Each input gets a fresh decoder and a shared one.
	shared := NewDecoder()
	for i := 0; i < 600; i++ {
		var data []byte
		if i%2 == 0 {
			data = make([]byte, 1+int(r.next()%700))
			for j := range data {
				data[j] = r.byte()
				if r.next()%23 == 0 {
					data[j] = 0x9c
				}
			}
		} else {
			s := frameSpec{int(r.next() % 4), int(r.next() % 4), int(r.next() % 4), int(r.next() % 2), 1, 0, 15}
			s.bitpool = goldenBitpools(s.mode, 8)[r.next()%5]
			data = append(buildFrame(&r, s), buildFrame(&r, s)...)
			for k := 0; k < 1+int(r.next()%4); k++ {
				data[r.next()%uint64(len(data))] = r.byte()
			}
		}
		if oldDecoderHung(data) {
			// Recorded apart, with fresh decoders only, so the shared
			// decoder's history for the other entries is what it was when
			// the original decoder recorded them.
			recs := []string{"original decoder loops"}
			if !goldenOriginal {
				recs = []string{decodeRecord(NewDecoder().Decode(data)), decodeRecord(NewDecoder().DecodeFrame(data))}
			}
			g.add(fmt.Sprintf("garbage-hang/%03d", i), recs)
			continue
		}
		recs := []string{decodeRecord(NewDecoder().Decode(data)), decodeRecord(shared.Decode(data))}
		recs = append(recs, decodeRecord(NewDecoder().DecodeFrame(data)))
		g.add(fmt.Sprintf("garbage/%03d", i), recs)
	}
	return g
}

func TestGolden(t *testing.T) {
	got := buildGolden(t)
	if *updateGolden {
		keys := make([]string, 0, len(got.entries))
		for k := range got.entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			fmt.Fprintf(&b, "%s %s\n", k, got.entries[k])
		}
		if err := os.WriteFile(goldenPath, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d golden entries", len(keys))
		return
	}
	f, err := os.Open(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			t.Fatalf("bad golden line %q", sc.Text())
		}
		want[k] = v
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got.entries) {
		t.Errorf("golden has %d entries, decoder produced %d", len(want), len(got.entries))
	}
	bad := 0
	for k, v := range want {
		if got.entries[k] != v {
			bad++
			if bad <= 10 {
				t.Errorf("%s: output differs from golden", k)
			}
		}
	}
	if bad > 0 {
		t.Fatalf("%d of %d golden entries differ", bad, len(want))
	}
}
