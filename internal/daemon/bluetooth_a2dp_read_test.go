package daemon

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"capsulad/internal/bluetooth"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// releaseCountingSink is a Bluetooth manager whose A2DP release is observable.
type releaseCountingSink struct {
	*bluetooth.Memory
	releases atomic.Int32
	mu       sync.Mutex
	released []*bluetooth.A2DPTransport
}

func (f *releaseCountingSink) RegisterA2DPSink(context.Context) error { return nil }
func (f *releaseCountingSink) AcquireA2DP(context.Context) (*bluetooth.A2DPTransport, error) {
	return nil, bluetooth.ErrNoTransport
}
func (f *releaseCountingSink) ReleaseA2DP(_ context.Context, t *bluetooth.A2DPTransport) error {
	f.releases.Add(1)
	f.mu.Lock()
	f.released = append(f.released, t)
	f.mu.Unlock()
	return nil
}

func (f *releaseCountingSink) releasedHandles() []*bluetooth.A2DPTransport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*bluetooth.A2DPTransport(nil), f.released...)
}

// transportPair stands in for the BlueZ media transport: a datagram socket
// pair (message boundaries, like the L2CAP SEQPACKET socket) or a stream pair.
// The local end is wrapped the way AcquireA2DP wraps it: non-blocking first,
// so os.NewFile registers it with the runtime poller. With pollable false the
// descriptor is made non-blocking only after wrapping, which leaves it outside
// the poller and exercises the EAGAIN fallback.
func transportPair(t *testing.T, sotype int, pollable bool) (local *os.File, peer int) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, sotype, 0)
	if err != nil {
		t.Fatal(err)
	}
	if pollable {
		if err := syscall.SetNonblock(fds[0], true); err != nil {
			t.Fatal(err)
		}
	}
	local = os.NewFile(uintptr(fds[0]), "a2dp-test")
	if !pollable {
		if err := syscall.SetNonblock(fds[0], true); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = local.Close()
		_ = syscall.Close(fds[1])
	})
	return local, fds[1]
}

func newA2DPReadTestStream(t *testing.T, file *os.File) (*a2dpStream, *releaseCountingSink, <-chan struct{}) {
	t.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	sink := &releaseCountingSink{Memory: bluetooth.NewMemory()}
	d := &Daemon{ctx: context.Background(), clock: clock, logs: logs, bt: sink}
	s := &a2dpStream{
		d:         d,
		address:   "AA:BB:CC:DD:EE:01",
		transport: &bluetooth.A2DPTransport{File: file},
		done:      make(chan struct{}),
	}
	d.btStream = s
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		s.readTransport()
	}()
	return s, sink, exited
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

// notSBC is a transport packet that is neither RTP nor raw SBC: the reader
// records its receipt and skips it without opening a mixer stream.
var notSBC = []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}

func sendPacket(t *testing.T, peer int, p []byte) {
	t.Helper()
	if _, err := syscall.Write(peer, p); err != nil {
		t.Fatal(err)
	}
}

func waitReceipt(t *testing.T, s *a2dpStream) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for s.lastPacketNS.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the reader did not receive the packet")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestA2DPReaderParksOnPollerAndStopsPromptly: a reader idle on a quiet
// transport is woken by data, and stop() ends it without waiting for data.
func TestA2DPReaderParksOnPollerAndStopsPromptly(t *testing.T) {
	file, peer := transportPair(t, syscall.SOCK_DGRAM, true)
	s, sink, exited := newA2DPReadTestStream(t, file)

	// Idle first: the reader must be parked, not finished.
	time.Sleep(30 * time.Millisecond)
	select {
	case <-exited:
		t.Fatal("reader exited on an idle transport")
	default:
	}
	sendPacket(t, peer, notSBC)
	waitReceipt(t, s)

	s.stop()
	waitClosed(t, exited, "reader exit after stop")
	if got := sink.releases.Load(); got != 1 {
		t.Fatalf("releases = %d, want 1 (from stop)", got)
	}
	if s.d.btStream != nil {
		t.Fatal("stop left the stream installed")
	}
}

// TestA2DPReaderClosedByOwnerDoesNotStop: a close by a stop path wakes the
// reader, which leaves the teardown to that path instead of stopping (and
// releasing) on its own; the owner's stop then releases exactly once.
func TestA2DPReaderClosedByOwnerDoesNotStop(t *testing.T) {
	file, _ := transportPair(t, syscall.SOCK_DGRAM, true)
	s, sink, exited := newA2DPReadTestStream(t, file)
	time.Sleep(10 * time.Millisecond)

	_ = file.Close()
	waitClosed(t, exited, "reader exit after close")
	select {
	case <-s.done:
		t.Fatal("the reader stopped the stream after its owner closed the transport")
	default:
	}
	if got := sink.releases.Load(); got != 0 {
		t.Fatalf("releases = %d after an owner close, want 0", got)
	}
	s.stop()
	if got := sink.releases.Load(); got != 1 {
		t.Fatalf("releases = %d after the owner's stop, want 1", got)
	}
}

// TestA2DPReaderStopsOnTransportEOF: the source side going away ends the
// stream through the normal stop path, as before.
func TestA2DPReaderStopsOnTransportEOF(t *testing.T) {
	file, peer := transportPair(t, syscall.SOCK_STREAM, true)
	s, sink, exited := newA2DPReadTestStream(t, file)
	time.Sleep(10 * time.Millisecond)

	_ = syscall.Shutdown(peer, syscall.SHUT_WR)
	waitClosed(t, exited, "reader exit after EOF")
	waitClosed(t, s.done, "stream stop after EOF")
	if got := sink.releases.Load(); got != 1 {
		t.Fatalf("releases = %d, want 1", got)
	}
	if s.lastPacketNS.Load() != 0 {
		t.Fatal("a stopped stream kept receipt evidence")
	}
}

// rtpSBCPacket wraps SBC frames in an RTP header and a non-fragmented A2DP
// SBC payload header.
func rtpSBCPacket(seq uint16, frameCount int, frames []byte) []byte {
	p := []byte{0x80, 0x60, byte(seq >> 8), byte(seq), 0, 0, 0, 0, 0, 0, 0, 1, byte(frameCount)}
	return append(p, frames...)
}

// silentSBCFrame is a valid 44.1 kHz mono, 16-block, 8-subband, bitpool 2
// SBC frame of zero samples.
var silentSBCFrame = []byte{0x9c, 0xb1, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0}

// TestA2DPReaderRecoversDecodePathPanic: a panic past the transport read
// (here the mixer hand-off of a daemon without an audio manager, which
// dereferences nil) must not crash the process. The stream stops through the
// normal path: the reader ends, the slot is cleared and, the stream's
// generation being current, the transport is released.
func TestA2DPReaderRecoversDecodePathPanic(t *testing.T) {
	file, peer := transportPair(t, syscall.SOCK_DGRAM, true)
	s, sink, exited := newA2DPReadTestStream(t, file)
	sendPacket(t, peer, rtpSBCPacket(1, 1, silentSBCFrame))
	waitClosed(t, exited, "reader exit after the panic")
	waitClosed(t, s.done, "stream stop after the panic")
	if got := sink.releases.Load(); got != 1 {
		t.Fatalf("releases = %d, want 1", got)
	}
	s.d.btStreamMu.Lock()
	installed := s.d.btStream
	s.d.btStreamMu.Unlock()
	if installed != nil {
		t.Fatal("the failed stream stayed installed")
	}
	recovered := 0
	for _, e := range s.d.logs.Snapshot("") {
		if strings.Contains(e.Message, "failed:") && strings.Contains(e.Message, "stopping it") {
			recovered++
		}
	}
	if recovered != 1 {
		t.Fatalf("recovered-panic log lines = %d, want exactly 1", recovered)
	}
}

// TestA2DPReaderSelfStopOfSupersededStreamKeepsTransport: a superseded stream
// that stops itself on a transport error releases only its own handle, once,
// and leaves the newer stream installed. The sink ignores a handle that no
// longer owns its object, so this cannot end the newer stream's ownership.
func TestA2DPReaderSelfStopOfSupersededStreamKeepsTransport(t *testing.T) {
	file, peer := transportPair(t, syscall.SOCK_STREAM, true)
	s, sink, exited := newA2DPReadTestStream(t, file)
	newer := &a2dpStream{d: s.d, address: s.address, transport: &bluetooth.A2DPTransport{Path: "/newer"}, done: make(chan struct{})}
	s.d.btStreamMu.Lock()
	s.d.btStreamGen++ // a newer stream took over
	s.d.btStream = newer
	s.d.btStreamMu.Unlock()
	_ = syscall.Shutdown(peer, syscall.SHUT_WR)
	waitClosed(t, exited, "reader exit after EOF")
	waitClosed(t, s.done, "stream stop after EOF")
	released := sink.releasedHandles()
	if len(released) != 1 || released[0] != s.transport {
		t.Fatalf("superseded stream released %v, want exactly its own handle", released)
	}
	s.d.btStreamMu.Lock()
	installed := s.d.btStream
	s.d.btStreamMu.Unlock()
	if installed != newer || newer.stopped() {
		t.Fatal("the superseded stream's stop touched the newer stream")
	}
}

// TestA2DPReaderUnpolledFallback covers a descriptor the poller does not
// manage: Read reports EAGAIN, the reader waits on its reusable timer, still
// receives later packets, and stop() ends it promptly.
func TestA2DPReaderUnpolledFallback(t *testing.T) {
	file, peer := transportPair(t, syscall.SOCK_DGRAM, false)
	s, _, exited := newA2DPReadTestStream(t, file)

	time.Sleep(5 * a2dpUnpolledRetry)
	sendPacket(t, peer, notSBC)
	waitReceipt(t, s)

	s.stop()
	waitClosed(t, exited, "reader exit after stop")
}

// TestA2DPPlayAfterStopOpensNoMixerStream: the reader can still be decoding a
// packet it read just before a stop. That PCM must not reopen a mixer stream,
// which no stop path would ever close (this daemon has no audio manager, so an
// attempt to open one fails the test outright).
func TestA2DPPlayAfterStopOpensNoMixerStream(t *testing.T) {
	file, _ := transportPair(t, syscall.SOCK_DGRAM, true)
	s, _, exited := newA2DPReadTestStream(t, file)
	s.stop()
	waitClosed(t, exited, "reader exit after stop")
	s.play(make([]byte, 512), 44100, 2)
	s.playbackMu.Lock()
	defer s.playbackMu.Unlock()
	if s.playback != nil {
		t.Fatal("a stopped stream opened a mixer stream")
	}
}
