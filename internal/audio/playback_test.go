package audio

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// s16Constant builds mono 16-bit PCM holding one constant level.
func s16Constant(level int, frames int) []byte {
	pcm := make([]byte, frames*2)
	for i := range frames {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(level))
	}
	return pcm
}

// idleManager is a manager whose mixer is not running, so a test drives each
// mixer tick of a stream itself through service and pull: consumption is
// fully controlled.
func idleManager(t *testing.T) *Manager {
	t.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logs.Close() })
	m := NewManager(context.Background(), clock, logs, &fakeDevice{}, Options{})
	t.Cleanup(m.Close)
	return m
}

// tick runs one mixer quantum for p and returns the pulled stereo frames.
func tick(p *Playback) (out []float32, paused, drained bool) {
	frames := p.mgr.out.RateHz * mixFrameMS / 1000
	out = make([]float32, frames*2)
	closed, paused, drained := p.service(frames)
	if closed || paused || drained {
		return nil, paused, drained
	}
	p.conv.pull(out)
	return out, false, false
}

func queued(p *Playback) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queuedBytes
}

// TestFlushKeepsAudioPublishedAfterIt pins the Simon cue failure: the app
// flushed the sounding backlog and wrote the next cue immediately afterwards,
// as the audio contract allows. The mixer applied commands on a later tick, so
// the flush also discarded the cue published after it; the first tone of every
// replay, every key confirmation and the error cue were silently dropped.
func TestFlushKeepsAudioPublishedAfterIt(t *testing.T) {
	m := idleManager(t)
	in := backend.AudioFormat{Format: backend.S16LE, RateHz: 48000, Channels: 1}
	p, err := m.OpenPlayback("test.audio", "run", "", in, "")
	if err != nil {
		t.Fatal(err)
	}
	const backlogLevel, cueLevel = 0x1000, 0x2000
	if err := p.Write(s16Constant(backlogLevel, 960)); err != nil {
		t.Fatalf("write backlog: %v", err)
	}
	// The producer publishes the cue after the command; both are waiting when
	// the mixer's next tick applies the flush.
	p.Control("FLUSH")
	if err := p.Write(s16Constant(cueLevel, 480)); err != nil {
		t.Fatalf("write cue: %v", err)
	}
	out, _, _ := tick(p)
	want := float32(cueLevel) / 32768
	for i, sample := range out {
		if sample != want {
			t.Fatalf("output sample %d = %v, want the cue at %v", i, sample, want)
		}
	}
	if got := queued(p); got != 0 {
		t.Fatalf("queued bytes = %d after the cue was consumed, want 0", got)
	}
}

// A FLUSH applied after the mixer already took part of the backlog discards
// the rest of the backlog and the resampler's copy of it, but nothing
// published after the command.
func TestFlushDiscardsResampledBacklogOnly(t *testing.T) {
	m := idleManager(t)
	in := backend.AudioFormat{Format: backend.S16LE, RateHz: 24000, Channels: 1}
	p, err := m.OpenPlayback("test.audio", "run", "", in, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(s16Constant(0x1000, 2400)); err != nil {
		t.Fatal(err)
	}
	tick(p) // resampler now holds backlog
	p.Control("FLUSH")
	if err := p.Write(s16Constant(0, 2400)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		out, _, _ := tick(p)
		for i, v := range out {
			if v != 0 {
				t.Fatalf("backlog sample %d = %v survived the flush", i, v)
			}
		}
	}
}

// The queue is bounded by audio duration: a writer is accepted up to the
// bound and blocks beyond it until the mixer consumes, regardless of how the
// audio is chunked; a chunk longer than the whole bound is accepted piecewise
// as the mixer consumes, not rejected and not dropped.
func TestPlaybackQueueBoundedByDuration(t *testing.T) {
	for _, format := range []backend.AudioFormat{
		{Format: backend.S16LE, RateHz: 48000, Channels: 2},
		{Format: backend.S16LE, RateHz: 44100, Channels: 2},
		{Format: backend.F32LE, RateHz: 16000, Channels: 1},
		{Format: backend.F32LE, RateHz: 192000, Channels: 2},
	} {
		m := idleManager(t)
		p, err := m.OpenPlayback("test.audio", "run", "", format, "")
		if err != nil {
			t.Fatal(err)
		}
		bound := playbackQueueBytes(format)
		wantFrames := min(format.RateHz*playbackQueueMS/1000, maxPlaybackQueueBytes/format.BytesPerFrame())
		if bound != wantFrames*format.BytesPerFrame() {
			t.Fatalf("%v: bound %d bytes, want %d frames", format, bound, wantFrames)
		}
		// Two seconds in writes as large as the per-write limit allows:
		// more than the bound, and at low rates in one write.
		total := 2 * format.RateHz * format.BytesPerFrame()
		piece := maxPlaybackItem - maxPlaybackItem%format.BytesPerFrame()
		done := make(chan error, 1)
		go func() {
			buf := make([]byte, piece)
			for left := total; left > 0; left -= piece {
				if err := p.Write(buf[:min(piece, left)]); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		deadline := time.Now().Add(2 * time.Second)
		for queued(p) < bound-format.BytesPerFrame() {
			if time.Now().After(deadline) {
				t.Fatalf("%v: queue reached %d of %d bytes", format, queued(p), bound)
			}
			time.Sleep(time.Millisecond)
		}
		select {
		case err := <-done:
			t.Fatalf("%v: write of %d bytes returned (%v) with a %d-byte bound and no consumption", format, total, err, bound)
		case <-time.After(50 * time.Millisecond):
		}
		if got := queued(p); got > bound {
			t.Fatalf("%v: queued %d bytes, bound %d", format, got, bound)
		}
		// Controlled consumption: each tick frees space and the writer
		// proceeds; the accounting always matches what is still queued.
		consumed := 0
		for consumed+queued(p) < total {
			before := queued(p)
			p.mu.Lock()
			taken := p.consumed
			p.mu.Unlock()
			tick(p)
			p.mu.Lock()
			consumed = int(p.consumed)
			if p.queuedBytes > bound || uint64(p.queuedBytes) != p.written-p.consumed {
				p.mu.Unlock()
				t.Fatalf("%v: accounting queued=%d written=%d consumed=%d", format, before, p.written, p.consumed)
			}
			p.mu.Unlock()
			if uint64(consumed) == taken && before > 0 {
				t.Fatalf("%v: tick consumed nothing from a non-empty queue", format)
			}
			time.Sleep(200 * time.Microsecond)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%v: write: %v", format, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%v: writer did not finish after the queue drained", format)
		}
		m.Close()
	}
}

// Many small writes are bounded the same way: count of chunks does not matter.
func TestPlaybackQueueBoundsSmallChunks(t *testing.T) {
	m := idleManager(t)
	format := backend.AudioFormat{Format: backend.S16LE, RateHz: 48000, Channels: 2}
	p, err := m.OpenPlayback("test.audio", "run", "", format, "")
	if err != nil {
		t.Fatal(err)
	}
	bound := playbackQueueBytes(format)
	chunk := make([]byte, 4*format.BytesPerFrame())
	accepted := make(chan int, 1)
	go func() {
		n := 0
		for {
			if err := p.Write(chunk); err != nil {
				accepted <- n
				return
			}
			n += len(chunk)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for queued(p) < bound {
		if time.Now().After(deadline) {
			t.Fatalf("queue reached %d of %d bytes", queued(p), bound)
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if got := queued(p); got != bound {
		t.Fatalf("queued %d bytes, want exactly the %d-byte bound", got, bound)
	}
	p.Close()
	select {
	case n := <-accepted:
		if n != bound {
			t.Fatalf("writer was told %d bytes were accepted, bound %d", n, bound)
		}
	case <-time.After(time.Second):
		t.Fatal("abort did not unblock the writer")
	}
}

// Half-close drains every queued frame to the mixer before the stream closes;
// the total output equals the input timeline exactly.
func TestHalfCloseDrainsQueuedAudio(t *testing.T) {
	for _, rate := range []int{48000, 44100, 24000, 22050, 96000} {
		m := idleManager(t)
		format := backend.AudioFormat{Format: backend.S16LE, RateHz: rate, Channels: 1}
		p, err := m.OpenPlayback("test.audio", "run", "", format, "")
		if err != nil {
			t.Fatal(err)
		}
		const ms = 300
		inFrames := rate * ms / 1000
		if err := p.Write(s16Constant(0x2000, inFrames)); err != nil {
			t.Fatal(err)
		}
		p.CloseInput()
		nonzero := 0
		for ticks := 0; ; ticks++ {
			if ticks > ms/mixFrameMS+10 {
				t.Fatalf("%d Hz: stream never drained", rate)
			}
			out, _, drained := tick(p)
			if drained {
				break
			}
			for i := 0; i < len(out); i += 2 {
				if out[i] != 0 {
					nonzero++
				}
			}
		}
		// Output positions k*rate/48000 < inFrames carry audio.
		want := (inFrames*48000 + rate - 1) / rate
		if nonzero < want-1 || nonzero > want+1 {
			t.Fatalf("%d Hz: %d nonzero output frames, want %d", rate, nonzero, want)
		}
		if got := queued(p); got != 0 {
			t.Fatalf("%d Hz: %d bytes still queued after drain", rate, got)
		}
		m.Close()
	}
}

func TestFiniteResampledPlaybackDrains(t *testing.T) {
	m := newAudioManager(t, &fakeDevice{pace: time.Millisecond})
	defer m.Close()
	p, err := m.OpenPlayback("test.audio", "run", "audio.output.speaker", backend.AudioFormat{Format: backend.S16LE, RateHz: 24000, Channels: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	// A 100 ms clip at an exact 1:2 rate ratio used to strand one sample
	// forever, keeping playback and its owner alive after the clip ended.
	if err := p.Write(make([]byte, 2400*2)); err != nil {
		t.Fatal(err)
	}
	p.CloseInput()
	deadline := time.After(time.Second)
	for {
		select {
		case ev, ok := <-p.Events():
			if !ok {
				return
			}
			if ev.Notice != nil && ev.Notice.Code == "STREAM_CLOSED" {
				return
			}
		case <-deadline:
			t.Fatal("finite resampled clip never completed")
		}
	}
}

func TestPausedPlaybackBackpressuresAndCloseUnblocksWriter(t *testing.T) {
	m := newAudioManager(t, &fakeDevice{pace: time.Millisecond})
	defer m.Close()
	p, err := m.OpenPlayback("test.audio", "run", "audio.output.speaker", m.PlaybackFormat(), "")
	if err != nil {
		t.Fatal(err)
	}
	p.Control("PAUSE")
	deadline := time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		paused := p.paused
		p.mu.Unlock()
		if paused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("playback did not pause")
		}
		time.Sleep(time.Millisecond)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		pcm := make([]byte, 480*2*2)
		if err := p.Write(pcm); err != nil {
			done <- err
			return
		}
		close(started)
		for range 199 {
			if err := p.Write(pcm); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("writer did not start: %v", err)
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	select {
	case err := <-done:
		t.Fatalf("paused playback absorbed a whole clip instead of applying backpressure: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if got, bound := queued(p), playbackQueueBytes(m.PlaybackFormat()); got > bound {
		t.Fatalf("paused queue holds %d bytes, bound %d", got, bound)
	}
	p.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed playback accepted the remaining clip")
		}
	case <-time.After(time.Second):
		t.Fatal("closing playback did not unblock its writer")
	}
	if got := queued(p); got != 0 {
		t.Fatalf("abort left %d bytes queued", got)
	}
}

// A blocked Control (command slots full while the mixer is frozen) is
// released by abort.
func TestCloseUnblocksControl(t *testing.T) {
	m := idleManager(t)
	p, err := m.OpenPlayback("test.audio", "run", "", m.PlaybackFormat(), "")
	if err != nil {
		t.Fatal(err)
	}
	for range playbackCommandQueue {
		p.Control("PAUSE")
	}
	done := make(chan struct{})
	go func() { p.Control("RESUME"); close(done) }()
	select {
	case <-done:
		t.Fatal("Control did not block on full command slots")
	case <-time.After(50 * time.Millisecond):
	}
	tick(p)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("mixer drain did not release Control")
	}
	tick(p) // apply the RESUME that was released
	for range playbackCommandQueue {
		p.Control("PAUSE")
	}
	go func() { p.Control("RESUME") }()
	p.Close()
}

func TestOpenPlaybackRejectsUnboundedFormats(t *testing.T) {
	m := idleManager(t)
	for _, f := range []backend.AudioFormat{
		{Format: backend.S16LE, RateHz: maxPlaybackRateHz + 1, Channels: 2},
		{Format: backend.S16LE, RateHz: 48000, Channels: maxPlaybackChannels + 1},
	} {
		if p, err := m.OpenPlayback("test.audio", "run", "", f, ""); err == nil {
			p.Close()
			t.Fatalf("format %v accepted", f)
		}
	}
}
