package trainworker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"capsulad/internal/wakeword"
)

// Command names the child executable and its arguments.
type Command struct {
	Path string
	Args []string
}

// SelfCommand re-executes the running daemon image as a training worker.
func SelfCommand() (Command, error) {
	path, err := selfExecutable()
	if err != nil {
		return Command{}, err
	}
	return Command{Path: path, Args: []string{Arg}}, nil
}

// Hooks receive the child's reports. Both are optional. Progress events arrive
// in the order the child emitted them; Log may also be called concurrently
// from the stderr reader. No hook is called after Run returns.
type Hooks struct {
	// Progress receives each stage-local fraction exactly as wakeword.Train
	// reported it inside the child.
	Progress func(stage string, fraction float64)
	// Log receives diagnostics: level is "info" or "warn".
	Log func(level, message string)
}

// Outcome is a successful training: the verified artifact bytes and what the
// child cost.
type Outcome struct {
	Artifact []byte
	Usage    Usage
}

// Usage is the child's measured cost, for the log and device measurements.
type Usage struct {
	Wall time.Duration
	CPU  time.Duration
	// PeakRSSKB is the child's high-water resident set where the platform
	// reports it (the child's own VmHWM, else rusage), 0 when unknown.
	PeakRSSKB int64
}

func (u Usage) String() string {
	rss := "unknown"
	if u.PeakRSSKB > 0 {
		rss = fmt.Sprintf("%d kB", u.PeakRSSKB)
	}
	return fmt.Sprintf("wall %.1f s, CPU %.1f s, peak RSS %s", u.Wall.Seconds(), u.CPU.Seconds(), rss)
}

// workerFailure reports a child that did not produce a usable result. It is a
// trainer fault from the operator's point of view, so it is the same typed
// refusal as any other internal training fault.
func workerFailure(format string, args ...any) error {
	return &wakeword.TrainingFailure{
		Causes: []wakeword.FailureCause{wakeword.CauseInternal},
		Detail: fmt.Sprintf(format, args...),
	}
}

// maxForwardedStderrLines bounds how much of a crashing child's stderr (a Go
// panic trace can be long) is copied into the daemon log.
const maxForwardedStderrLines = 40

// Run trains job in a child process and returns the verified artifact.
//
// Every return path has reaped the child and closed every pipe: cancellation
// of ctx SIGKILLs the child's process group, and so does malformed output.
// The result is:
//   - an Outcome when the child reported a trained classifier for this
//     generation and the file at job.Output has exactly the reported size and
//     digest (the caller must still validate the artifact: this only proves it
//     is the file the child meant);
//   - a context error when ctx ended first, whatever the child reported;
//   - the child's *wakeword.TrainingFailure for a refusal;
//   - a plain error carrying the trainer's own error text;
//   - a *wakeword.TrainingFailure with CauseInternal when the child crashed,
//     was killed (for example by the kernel OOM killer), exited without a
//     result, wrote malformed output, or reported another generation.
func Run(ctx context.Context, c Command, job Job, en wakeword.Enrollment, hooks Hooks) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, fmt.Errorf("wakeword training cancelled: %w", err)
	}
	if hooks.Progress == nil {
		hooks.Progress = func(string, float64) {}
	}
	if hooks.Log == nil {
		hooks.Log = func(string, string) {}
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return Outcome{}, err
	}
	defer stdinW.Close()
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		return Outcome{}, err
	}
	defer stdoutR.Close()
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdoutW.Close()
		return Outcome{}, err
	}
	defer stderrR.Close()

	cmd := exec.Command(c.Path, c.Args...)
	// ps and top show argv: name the child for what it is instead of
	// /proc/self/exe.
	cmd.Args[0] = ProcessName
	// A minimal, explicit environment: the job arrives on stdin, never through
	// inherited variables, and the daemon's own GOMEMLIMIT/GOGC/GODEBUG must not
	// leak into the child's runtime.
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.SysProcAttr = sysProcAttr()

	type exit struct {
		state *os.ProcessState
		err   error
	}
	started := make(chan error, 1)
	exited := make(chan exit, 1)
	var reaped atomic.Bool
	begin := time.Now()
	go func() {
		// PR_SET_PDEATHSIG fires when the *thread* that forked the child exits.
		// Holding this goroutine on its thread from fork to reap keeps that
		// thread alive exactly as long as the child needs it.
		if pdeathsigNeedsLockedThread {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
		}
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		err := cmd.Wait()
		reaped.Store(true)
		exited <- exit{cmd.ProcessState, err}
	}()
	err = <-started
	// The child owns its ends now (or never will).
	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()
	if err != nil {
		return Outcome{}, workerFailure("could not start the training process: %v", err)
	}
	pid := cmd.Process.Pid
	var killedByUs atomic.Bool
	kill := func() {
		killedByUs.Store(true)
		// The group id is the child's pid; signal it only while the child is
		// unreaped so a recycled pid can never be hit.
		if !reaped.Load() {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = cmd.Process.Kill()
	}

	// Feed the job. A child that dies early makes this fail with EPIPE, which
	// the exit status then explains; the write never outlives the child.
	var writeErr error
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		writeErr = WriteJob(stdinW, job, en)
	}()

	// stderr: only the Go runtime writes here. Forward a bounded prefix to the
	// log and keep the first meaningful line for the failure detail.
	var stderrMu sync.Mutex
	var stderrFirst string
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		sc := bufio.NewScanner(stderrR)
		sc.Buffer(make([]byte, 0, 4096), 64<<10)
		lines := 0
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			stderrMu.Lock()
			if stderrFirst == "" {
				stderrFirst = line
			}
			stderrMu.Unlock()
			if lines < maxForwardedStderrLines {
				hooks.Log("warn", "wakeword training worker: "+line)
			}
			lines++
		}
		_, _ = io.Copy(io.Discard, stderrR)
	}()

	// stdout: the protocol.
	var result *Result
	var protocolErr error
	stdoutDone := make(chan struct{})
	protocolBad := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		br := bufio.NewReaderSize(stdoutR, 64<<10)
		for {
			line, err := readLine(br)
			if err != nil {
				if !errors.Is(err, io.EOF) {
					protocolErr = err
					close(protocolBad)
				}
				break
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var ev Event
			if err := json.Unmarshal(line, &ev); err != nil {
				protocolErr = fmt.Errorf("malformed event: %v", err)
				close(protocolBad)
				break
			}
			if result != nil {
				protocolErr = errors.New("output after the result")
				close(protocolBad)
				break
			}
			switch ev.Type {
			case EventProgress:
				if !(ev.Fraction >= 0 && ev.Fraction <= 1) || ev.Stage == "" {
					protocolErr = fmt.Errorf("malformed progress %q %v", ev.Stage, ev.Fraction)
					close(protocolBad)
				} else {
					hooks.Progress(ev.Stage, ev.Fraction)
				}
			case EventLog:
				level := "info"
				if ev.Level == "warn" {
					level = "warn"
				}
				hooks.Log(level, ev.Message)
			case EventResult:
				if ev.Result == nil {
					protocolErr = errors.New("empty result")
					close(protocolBad)
				} else {
					result = ev.Result
				}
			default:
				protocolErr = fmt.Errorf("unknown event %q", ev.Type)
				close(protocolBad)
			}
			if protocolErr != nil {
				break
			}
		}
		_, _ = io.Copy(io.Discard, br)
	}()

	var ex exit
	cancelled := false
	select {
	case ex = <-exited:
	case <-ctx.Done():
		cancelled = true
		kill()
		ex = <-exited
	case <-protocolBad:
		kill()
		ex = <-exited
	}
	// The child is reaped. Nothing else in its group may keep the pipes open:
	// it never starts processes, and the group kill above covered cancellation.
	<-stdoutDone
	<-stderrDone
	// The reader is gone, so a still-running write fails with EPIPE now.
	<-writeDone
	usage := Usage{Wall: time.Since(begin)}
	if ex.state != nil {
		usage.CPU = ex.state.UserTime() + ex.state.SystemTime()
		if ru, ok := ex.state.SysUsage().(*syscall.Rusage); ok && ru != nil {
			usage.PeakRSSKB = maxRSSKB(ru)
		}
	}
	if result != nil && result.PeakRSSKB > 0 {
		usage.PeakRSSKB = result.PeakRSSKB
	}
	if cancelled {
		return Outcome{Usage: usage}, fmt.Errorf("wakeword training cancelled: %w", ctx.Err())
	}
	if protocolErr != nil {
		return Outcome{Usage: usage}, workerFailure("the training process sent malformed output (%v) and was stopped", protocolErr)
	}
	if result == nil {
		detail := describeExit(ex.state, killedByUs.Load(), firstLine(&stderrMu, &stderrFirst))
		if writeErr != nil {
			detail += " (sending the job failed: " + writeErr.Error() + ")"
		}
		return Outcome{Usage: usage}, workerFailure("%s", detail)
	}
	if result.Generation != job.Generation {
		return Outcome{Usage: usage}, workerFailure("the training process reported run %d, expected run %d; its result was discarded", result.Generation, job.Generation)
	}
	switch result.Status {
	case StatusRefused:
		if result.Failure == nil {
			return Outcome{Usage: usage}, workerFailure("the training process reported a refusal without its reason")
		}
		return Outcome{Usage: usage}, result.Failure
	case StatusError:
		return Outcome{Usage: usage}, errors.New(result.Error)
	case StatusTrained:
	default:
		return Outcome{Usage: usage}, workerFailure("the training process reported unknown status %q", result.Status)
	}
	if ex.err != nil {
		return Outcome{Usage: usage}, workerFailure("the training process reported a classifier but %s", describeExit(ex.state, killedByUs.Load(), firstLine(&stderrMu, &stderrFirst)))
	}
	raw, err := readArtifact(job.Output, result.Size, result.SHA256)
	if err != nil {
		return Outcome{Usage: usage}, workerFailure("the trained classifier could not be read back: %v", err)
	}
	return Outcome{Artifact: raw, Usage: usage}, nil
}

func firstLine(mu *sync.Mutex, s *string) string {
	mu.Lock()
	defer mu.Unlock()
	return *s
}

// readLine returns one newline-terminated line, refusing lines longer than
// maxEventLineBytes instead of buffering without bound.
func readLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxEventLineBytes {
			return nil, fmt.Errorf("event line longer than %d bytes", maxEventLineBytes)
		}
		switch {
		case err == nil:
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(line) > 0:
			return nil, errors.New("truncated event at end of output")
		default:
			return nil, err
		}
	}
}

// describeExit explains a child that ended without a usable result.
func describeExit(state *os.ProcessState, killedByUs bool, stderr string) string {
	text := "the training process ended without a result"
	if state != nil {
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			text = fmt.Sprintf("the training process was killed by signal %v", ws.Signal())
			if ws.Signal() == syscall.SIGKILL && !killedByUs {
				text += " (the system may have run out of memory)"
			}
		} else if code := state.ExitCode(); code != 0 {
			text = fmt.Sprintf("the training process exited with status %d without a result", code)
		}
	}
	if stderr != "" {
		text += ": " + stderr
	}
	return text
}

// readArtifact reads the classifier the child wrote, bounded, and proves it is
// the complete file the child reported.
func readArtifact(path string, size int64, digest string) ([]byte, error) {
	if size <= 0 || size > MaxArtifactBytes {
		return nil, fmt.Errorf("reported size %d is out of range", size)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() != size {
		return nil, fmt.Errorf("file is %d bytes, the process reported %d", info.Size(), size)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxArtifactBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != size {
		return nil, fmt.Errorf("read %d bytes, the process reported %d", len(raw), size)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest {
		return nil, errors.New("digest does not match the reported one")
	}
	return raw, nil
}
