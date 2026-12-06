package sbc

import (
	"runtime"
	"testing"
)

// benchmarkDecode decodes A2DP-sized packets of the given format and reports
// the cost per second of decoded audio, which is the figure that matters on
// the speaker: CPU share and garbage rate while a phone streams.
func benchmarkDecode(b *testing.B, s frameSpec, framesPerPacket int) {
	r := testRand(0x0123456789abcdef)
	const packets = 64
	stream := make([][]byte, packets)
	for i := range stream {
		for k := 0; k < framesPerPacket; k++ {
			stream[i] = append(stream[i], buildFrame(&r, s)...)
		}
	}
	blocks := []int{4, 8, 12, 16}[s.blkIdx]
	rate := []int{16000, 32000, 44100, 48000}[s.rateIdx]
	samplesPerPacket := blocks * []int{4, 8}[s.sbIdx] * framesPerPacket
	dec := NewDecoder()
	if _, _, _, err := dec.Decode(stream[0]); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(stream[0])))
	b.ReportAllocs()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pcm, _, _, err := dec.Decode(stream[i%packets])
		if err != nil || len(pcm) == 0 {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	elapsed := b.Elapsed()
	audioSeconds := float64(b.N) * float64(samplesPerPacket) / float64(rate)
	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(elapsed.Nanoseconds())/audioSeconds, "ns/audio-s")
	b.ReportMetric(float64(after.Mallocs-before.Mallocs)/audioSeconds, "allocs/audio-s")
	b.ReportMetric(float64(after.TotalAlloc-before.TotalAlloc)/audioSeconds, "B-alloc/audio-s")
}

// BenchmarkDecodeA2DP is the common A2DP high-quality case: 44.1 kHz joint
// stereo, 8 subbands, 16 blocks, Loudness allocation, bitpool 53, five frames
// per RTP packet.
func BenchmarkDecodeA2DP(b *testing.B) {
	benchmarkDecode(b, frameSpec{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, sbIdx: 1, bitpool: 53, sfMax: 15}, 5)
}

// BenchmarkDecodeA2DP48kStereoSNR is the 48 kHz stereo, SNR allocation variant.
func BenchmarkDecodeA2DP48kStereoSNR(b *testing.B) {
	benchmarkDecode(b, frameSpec{rateIdx: 3, blkIdx: 3, mode: 2, alloc: 1, sbIdx: 1, bitpool: 51, sfMax: 15}, 5)
}

// BenchmarkDecodeMono is a mono stream, the cheapest synthesis case.
func BenchmarkDecodeMono(b *testing.B) {
	benchmarkDecode(b, frameSpec{rateIdx: 2, blkIdx: 3, mode: 0, alloc: 0, sbIdx: 1, bitpool: 31, sfMax: 15}, 8)
}

// BenchmarkDecode4Subbands is 44.1 kHz joint stereo with 4 subbands, 16
// blocks, bitpool 37, seven frames per packet.
func BenchmarkDecode4Subbands(b *testing.B) {
	benchmarkDecode(b, frameSpec{rateIdx: 2, blkIdx: 3, mode: 3, alloc: 0, sbIdx: 0, bitpool: 37, sfMax: 15}, 7)
}
