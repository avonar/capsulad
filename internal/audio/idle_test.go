package audio

import (
	"context"
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

type idleDevice struct {
	levelDevice
	opened chan *idleSink
}

type idleSink struct {
	levelSink
	drained chan struct{}
}

func (s *idleSink) Drain() error { close(s.drained); return nil }

func (d *idleDevice) OpenOutput() (backend.Sink, error) {
	s := &idleSink{drained: make(chan struct{})}
	d.opened <- s
	return s, nil
}

func TestMixerOpensOnlyForPCMAndDrainsBetweenStreams(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	dev := &idleDevice{opened: make(chan *idleSink, 4)}
	m := NewManager(context.Background(), clock, logs, dev, Options{})
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for range 2 {
		p, err := m.OpenPlayback("test", "run", "", dev.PlaybackFormat(), "")
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-dev.opened:
			t.Fatal("mixer opened the sink without PCM")
		case <-time.After(30 * time.Millisecond):
		}
		if err := p.Write(s16FullScale(testOutRate, 3*testOutRate/100)); err != nil {
			t.Fatal(err)
		}
		p.CloseInput()
		var sink *idleSink
		select {
		case sink = <-dev.opened:
		case <-time.After(time.Second):
			t.Fatal("PCM did not reach a reopened sink")
		}
		select {
		case <-sink.drained:
		case <-time.After(time.Second):
			t.Fatal("sink did not drain after the last playback")
		}
		if len(sink.buf) != 3*testOutRate/100*4 || sink.peak() == 0 {
			t.Fatalf("drain dropped PCM: got %d bytes, peak %d", len(sink.buf), sink.peak())
		}
	}
}

func TestResamplerReusesPlaybackBuffers(t *testing.T) {
	in := backend.AudioFormat{Format: backend.S16LE, RateHz: 16000, Channels: 2}
	out := backend.AudioFormat{RateHz: 48000}
	r := newResampler(in, out)
	pcm := s16FullScale(in.RateHz, in.RateHz/100)
	scratch := make([]float32, out.RateHz/100*2)
	if allocations := testing.AllocsPerRun(100, func() {
		r.reset()
		r.feed(pcm)
		r.pull(scratch)
	}); allocations != 0 {
		t.Fatalf("steady-state resampling allocated %.2f times per frame", allocations)
	}
	// A continuous stream crosses quantum boundaries without a gap. The
	// band-limited kernel starts from silence and reads a few frames ahead,
	// so check a quantum in the middle of the stream, where every output
	// frame of a full-scale input is full scale.
	r.reset()
	for range 3 {
		r.feed(pcm)
		r.pull(scratch)
	}
	for i, v := range scratch {
		if v < 0.99 {
			t.Fatalf("output sample %d = %v: resampling lost the input at a quantum boundary", i, v)
		}
	}
}
