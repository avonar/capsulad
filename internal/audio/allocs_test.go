package audio

import (
	"context"
	"testing"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// The steady-state mixer tick allocates nothing while streams play: queue
// reads, decoding, resampling, per-app mixing, ducking, the limiter and the
// sink write all reuse buffers. The manual clock keeps the 250 ms progress
// events (one small allocation per stream, by API contract) out of the count.
func TestMixerTickAllocatesNothingWhilePlaying(t *testing.T) {
	if testing.Short() {
		t.Skip("allocation counts")
	}
	clock := ids.NewManualClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	m := NewManager(context.Background(), clock, logs, &fakeDevice{}, Options{})
	defer m.Close()
	m.mu.Lock()
	m.sink = &fakeSink{}
	m.mu.Unlock()
	m.BeginConversation("conv", "app.b", "run")

	type stream struct {
		p     *Playback
		chunk []byte
	}
	var streams []stream
	for _, s := range []struct {
		app, conv string
		format    backend.AudioFormat
	}{
		{"app.a", "", backend.AudioFormat{Format: backend.S16LE, RateHz: 44100, Channels: 2}},
		{"app.a", "", backend.AudioFormat{Format: backend.F32LE, RateHz: 48000, Channels: 1}},
		{"app.b", "conv", backend.AudioFormat{Format: backend.S16LE, RateHz: 24000, Channels: 1}},
	} {
		p, err := m.OpenPlayback(s.app, "run", "", s.format, s.conv)
		if err != nil {
			t.Fatal(err)
		}
		chunk := make([]byte, s.format.RateHz*mixFrameMS/1000*s.format.BytesPerFrame())
		for i := range chunk {
			chunk[i] = byte(i * 13)
		}
		streams = append(streams, stream{p, chunk})
	}
	x := m.newMixer()
	step := func() {
		for _, s := range streams {
			if err := s.p.Write(s.chunk); err != nil {
				t.Fatal(err)
			}
		}
		x.tick()
	}
	// Grow the queues and per-tick snapshots to their steady size.
	for range 100 {
		step()
	}
	if allocs := testing.AllocsPerRun(200, step); allocs != 0 {
		t.Fatalf("mixer tick with three playing streams allocates %.2f times, want 0", allocs)
	}
}

// Capture allocates one block per chunk for its raw and processed PCM (owned
// by the pre-roll and by consumers, so it cannot be a reused buffer), plus the
// event each app capture receives. Pre-roll upkeep is O(1) and allocation-free.
func TestCaptureChunkAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("allocation counts")
	}
	source := &gatedSource{sizes: make(chan int), entered: make(chan struct{}, 1)}
	m := newAudioManager(t, &gatedDevice{source: source})
	defer m.Close()
	frames, cancel := m.SubscribeFrames(4)
	defer cancel()
	<-source.entered
	chunk := func() {
		source.sizes <- 640
		<-source.entered
		<-frames
	}
	// Fill the one-second pre-roll window so eviction is in steady state.
	for range 80 {
		chunk()
	}
	if allocs := testing.AllocsPerRun(100, chunk); allocs > 1 {
		t.Fatalf("capture chunk with a frame consumer allocates %.2f times, want 1", allocs)
	}
	c, err := m.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.StopCapture(c.ID())
	<-c.Events() // Started
	withApp := func() {
		chunk()
		<-c.Events()
	}
	if allocs := testing.AllocsPerRun(100, withApp); allocs > 2 {
		t.Fatalf("capture chunk with an app capture allocates %.2f times, want 2", allocs)
	}
}

// The pre-roll window keeps exactly the newest second of raw audio with O(1)
// accounting, and keeps evicting as chunks arrive.
func TestPrerollRingWindow(t *testing.T) {
	var r prerollRing
	const limit = 1000
	for i := range 500 {
		pcm := make([]byte, 10+i%7)
		r.add(prerollEntry{raw: Chunk{Sequence: uint64(i), PCM: pcm}}, limit)
		total := 0
		for j := range r.len() {
			total += len(r.at(j).raw.PCM)
		}
		if total != r.bytes || total > limit {
			t.Fatalf("after %d: bytes %d, recount %d, limit %d", i, r.bytes, total, limit)
		}
		if r.at(r.len()-1).raw.Sequence != uint64(i) {
			t.Fatalf("newest entry is not the last added")
		}
		if i > 200 && total+16 <= limit {
			t.Fatalf("after %d: window holds %d bytes, an older chunk was evicted early", i, total)
		}
	}
	r.reset()
	if r.len() != 0 || r.bytes != 0 {
		t.Fatalf("reset left %d entries, %d bytes", r.len(), r.bytes)
	}
}
