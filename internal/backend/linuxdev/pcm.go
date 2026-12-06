package linuxdev

import (
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"capsulad/internal/backend"
)

// PipeSink is a PCM sink backed by a child process's stdin (pacat, aplay).
//
// WritePCM and Close never block each other: WritePCM takes the lock only to
// check the closed flag and snapshot the pipe, then loops on the pipe without
// it. Close marks the handle closed and closes/kills the child outside the lock,
// so a wedged client (a full pipe, a stopped reader) cannot deadlock mute,
// stream end or shutdown; the blocked write returns the pipe error. Writes loop
// until the whole buffer is accepted, so a short write is completed instead of
// silently dropping samples.
type PipeSink struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	w        io.WriteCloser
	closed   bool
	aborted  bool
	waitOnce sync.Once
	waitErr  error
}

// NewPipeSink starts cmd with a stdin pipe and returns the sink.
func NewPipeSink(cmd *exec.Cmd) (*PipeSink, error) {
	w, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &PipeSink{cmd: cmd, w: w}, nil
}

// WritePCM writes all of p.
func (s *PipeSink) WritePCM(p []byte) error {
	s.mu.Lock()
	w := s.w
	closed := s.closed
	s.mu.Unlock()
	if closed || w == nil {
		return os.ErrClosed
	}
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func (s *PipeSink) closeInput() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	w := s.w
	s.mu.Unlock()

	_ = w.Close()
}

func (s *PipeSink) wait() error {
	s.waitOnce.Do(func() { s.waitErr = s.cmd.Wait() })
	return s.waitErr
}

// Drain sends EOF so pacat/aplay can finish submitted audio, with a bound
// for a wedged child. Close can interrupt this wait during daemon shutdown.
func (s *PipeSink) Drain() error {
	s.closeInput()
	timer := time.AfterFunc(time.Second, func() { _ = s.cmd.Process.Kill() })
	defer timer.Stop()
	return s.wait()
}

// Close aborts the pipe and reaps the child, including during a drain.
func (s *PipeSink) Close() error {
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		return nil
	}
	s.aborted = true
	s.mu.Unlock()
	s.closeInput()
	_ = s.cmd.Process.Kill()
	return s.wait()
}

// PipeSource is a PCM source backed by a child process's stdout (parec,
// arecord). Close is not serialized behind a blocked read.
type PipeSource struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	r      io.ReadCloser
	closed bool
}

// NewPipeSource starts cmd with a stdout pipe and returns the source.
func NewPipeSource(cmd *exec.Cmd) (*PipeSource, error) {
	r, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &PipeSource{cmd: cmd, r: r}, nil
}

// ReadPCM fills p; a closed child is a normal end of stream.
func (s *PipeSource) ReadPCM(p []byte) (int, error) {
	s.mu.Lock()
	r := s.r
	s.mu.Unlock()
	if r == nil {
		return 0, os.ErrClosed
	}
	n, err := io.ReadFull(r, p)
	if err == io.ErrUnexpectedEOF || err == io.EOF {
		return n, nil
	}
	return n, err
}

// Close closes the pipe and kills the child without holding the lock, so it can
// unblock a reader that is waiting inside ReadPCM.
func (s *PipeSource) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	r, cmd := s.r, s.cmd
	s.r, s.cmd = nil, nil
	s.mu.Unlock()

	_ = r.Close()
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return cmd.Wait()
}

var (
	_ backend.Sink   = (*PipeSink)(nil)
	_ backend.Source = (*PipeSource)(nil)
)
