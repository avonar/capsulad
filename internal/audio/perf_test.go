package audio

import (
	"context"
	"testing"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// Benchmarks for the per-tick mixer and per-chunk capture paths. ns/op of the
// playback benchmarks is per 10 ms mixer tick (x100 = ns per second of audio);
// capture benchmarks are per 20 ms chunk (x50).

func benchManager(b *testing.B, dev backend.AudioDevice) *Manager {
	b.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { logs.Close() })
	m := NewManager(context.Background(), clock, logs, dev, Options{
		IndicationActive: func(string) bool { return true },
		IndicationCue:    func(string) error { return nil },
	})
	b.Cleanup(m.Close)
	return m
}

func benchPlaybackQuantum(b *testing.B, rate, chunkMS int) {
	m := benchManager(b, &fakeDevice{})
	in := backend.AudioFormat{Format: backend.S16LE, RateHz: rate, Channels: 2}
	p, err := m.OpenPlayback("bench", "run", "", in, "")
	if err != nil {
		b.Fatal(err)
	}
	chunk := make([]byte, rate*chunkMS/1000*in.BytesPerFrame())
	for i := range chunk {
		chunk[i] = byte(i * 7)
	}
	ticksPerChunk := chunkMS / mixFrameMS
	out := make([]float32, 480*2)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%ticksPerChunk == 0 {
			if err := p.Write(chunk); err != nil {
				b.Fatal(err)
			}
		}
		benchTick(p, out)
	}
}

// benchTick is one mixer tick's work for one stream.
func benchTick(p *Playback, out []float32) {
	p.service(len(out) / 2)
	p.conv.pull(out)
}

func BenchmarkPlaybackTick48k10ms(b *testing.B)  { benchPlaybackQuantum(b, 48000, 10) }
func BenchmarkPlaybackTick44k10ms(b *testing.B)  { benchPlaybackQuantum(b, 44100, 10) }
func BenchmarkPlaybackTick44k200ms(b *testing.B) { benchPlaybackQuantum(b, 44100, 200) }

func benchCapture(b *testing.B, frameSub, appCapture bool) {
	source := &gatedSource{sizes: make(chan int), entered: make(chan struct{}, 1)}
	m := benchManager(b, &gatedDevice{source: source})
	if err := m.Start(); err != nil {
		b.Fatal(err)
	}
	var frames <-chan Frame
	if frameSub {
		var cancel func()
		frames, cancel = m.SubscribeFrames(4)
		defer cancel()
	}
	var events <-chan CaptureEvent
	if appCapture {
		c, err := m.StartCapture("bench", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", "")
		if err != nil {
			b.Fatal(err)
		}
		events = c.Events()
		<-events // Started
	}
	<-source.entered
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		source.sizes <- 640
		<-source.entered
		if frames != nil {
			<-frames
		}
		if events != nil {
			<-events
		}
	}
}

func BenchmarkCaptureChunkNoConsumer(b *testing.B)    { benchCapture(b, false, false) }
func BenchmarkCaptureChunkFrameConsumer(b *testing.B) { benchCapture(b, true, false) }
func BenchmarkCaptureChunkAppCapture(b *testing.B)    { benchCapture(b, true, true) }

// dspBenchSignals are one second of 16 kHz input each; ns/op is per second of
// audio.
func dspBenchSignals() map[string][]byte {
	const rate = 16000
	noise := uniformNoise(0.02, rate, 7)
	hum := sine(rate, 0.05, 150, rate)
	tone := sine(rate, 0.1, 440, rate)
	humNoise := make([]float64, rate)
	toneNoise := make([]float64, rate)
	for i := range humNoise {
		humNoise[i] = hum[i] + noise[i]
		toneNoise[i] = tone[i] + 0.5*noise[i]
	}
	return map[string][]byte{
		"silence":   encodeS16(make([]float64, rate)),
		"noise":     encodeS16(noise),
		"room":      encodeS16(coloredRoomNoise(rate, 3)),
		"speech":    encodeS16(speechLikePCM(rate, 1)),
		"humNoise":  encodeS16(humNoise),
		"toneNoise": encodeS16(toneNoise),
	}
}

func BenchmarkCaptureDSP(b *testing.B) {
	signals := dspBenchSignals()
	for _, name := range []string{"silence", "noise", "room", "speech", "humNoise", "toneNoise"} {
		pcm := signals[name]
		b.Run(name, func(b *testing.B) {
			proc := newCaptureProcessor(dspTestFormat(), CaptureDSPOptions{})
			dst := make([]byte, 640)
			// Warm up past priming so steady state is measured.
			for off := 0; off+640 <= len(pcm); off += 640 {
				proc.process(dst, pcm[off:off+640])
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for off := 0; off+640 <= len(pcm); off += 640 {
					proc.process(dst, pcm[off:off+640])
				}
			}
			b.ReportMetric(boolMetric(proc.ns.tracking), "tracking")
		})
	}
}

func boolMetric(v bool) float64 {
	if v {
		return 1
	}
	return 0
}
