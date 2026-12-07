package trainworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"sync"

	"capsulad/internal/wakeword"
)

// TrainFunc is the trainer the child runs; production uses wakeword.Train.
type TrainFunc func(ctx context.Context, en wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error)

// Exit codes of the child. The parent does not interpret them beyond
// "zero with a trained result" versus everything else; they make a manual run
// and the daemon log readable.
const (
	exitOK       = 0
	exitFailed   = 1 // a result other than trained was reported
	exitProtocol = 2 // the job could not be read or the result not written
	exitOrphaned = 3 // the parent went away
)

// Main is the child's entry point, dispatched from the daemon executable when
// its first argument is Arg. It never returns to daemon start-up.
func Main() int {
	return Serve(os.Stdin, os.Stdout, wakeword.Train)
}

// Serve reads one job from in, applies its resource limits, trains with train
// and reports on out. It is the whole child; Main binds it to the process.
func Serve(in io.Reader, out io.Writer, train TrainFunc) int {
	em := &emitter{w: out}
	job, en, err := ReadJob(in)
	if err != nil {
		em.log("warn", "wakeword training worker: "+err.Error())
		_ = em.result(Result{Status: StatusError, Error: "training worker could not read its job: " + err.Error()})
		return exitProtocol
	}
	em.log("info", applyLimits(job.Limits))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orphaned := make(chan struct{})
	go func() {
		// The lifeline: the parent writes nothing after the job and keeps the
		// pipe open until it has reaped this process. EOF means it closed the
		// pipe or died; either way nobody can install this result.
		_, _ = io.Copy(io.Discard, in)
		close(orphaned)
		cancel()
	}()

	opts := job.Options()
	opts.Progress = func(stage string, fraction float64) {
		em.progress(stage, fraction)
	}
	type outcome struct {
		clf *wakeword.Classifier
		err error
	}
	done := make(chan outcome, 1)
	go func(en wakeword.Enrollment) {
		clf, err := train(ctx, en, opts)
		done <- outcome{clf, err}
	}(en)
	// Drop this frame's reference to the audio; Train holds what it needs.
	en = wakeword.Enrollment{}
	var res outcome
	select {
	case res = <-done:
	case <-orphaned:
		return exitOrphaned
	}
	select {
	case <-orphaned:
		return exitOrphaned
	default:
	}

	result := Result{Generation: job.Generation}
	code := exitFailed
	var failure *wakeword.TrainingFailure
	switch {
	case res.err == nil && res.clf == nil:
		result.Status, result.Error = StatusError, "trainer returned no classifier"
	case res.err == nil:
		sum, size, err := writeArtifact(job.Output, res.clf)
		if err != nil {
			result.Status, result.Error = StatusError, "write classifier: "+err.Error()
			break
		}
		result.Status, result.SHA256, result.Size = StatusTrained, sum, size
		code = exitOK
	case errors.As(res.err, &failure):
		result.Status, result.Failure = StatusRefused, failure
	default:
		result.Status, result.Error = StatusError, res.err.Error()
	}
	result.PeakRSSKB = peakRSSKB()
	if err := em.result(result); err != nil {
		return exitProtocol
	}
	return code
}

// writeArtifact creates path exclusively and writes the classifier in the same
// compact encoding the daemon has always installed.
func writeArtifact(path string, clf *wakeword.Classifier) (string, int64, error) {
	raw, err := json.Marshal(clf)
	if err != nil {
		return "", 0, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return "", 0, err
	}
	if err := f.Close(); err != nil {
		return "", 0, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), int64(len(raw)), nil
}

// applyLimits shapes the process before the fit allocates anything and
// returns a one-line summary for the daemon log.
func applyLimits(l Limits) string {
	if l.HeapLimitMB > 0 {
		debug.SetMemoryLimit(int64(l.HeapLimitMB) << 20)
	}
	if l.GCPercent > 0 {
		debug.SetGCPercent(l.GCPercent)
	}
	if l.MaxProcs > 0 {
		runtime.GOMAXPROCS(l.MaxProcs)
	}
	priority := applyPriority(l)
	return fmt.Sprintf("wakeword training worker pid %d: heap limit %d MiB, GOGC %d, GOMAXPROCS %d; %s",
		os.Getpid(), l.HeapLimitMB, l.GCPercent, runtime.GOMAXPROCS(0), priority)
}

// emitter serializes events: progress arrives from Train's (already
// serialized) callback, logs and the result from this goroutine.
type emitter struct {
	mu sync.Mutex
	w  io.Writer
}

func (e *emitter) send(ev Event) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	e.mu.Lock()
	defer e.mu.Unlock()
	_, err = e.w.Write(raw)
	return err
}

func (e *emitter) progress(stage string, fraction float64) {
	_ = e.send(Event{Type: EventProgress, Stage: stage, Fraction: fraction})
}

func (e *emitter) log(level, message string) {
	_ = e.send(Event{Type: EventLog, Level: level, Message: message})
}

func (e *emitter) result(r Result) error {
	return e.send(Event{Type: EventResult, Result: &r})
}
