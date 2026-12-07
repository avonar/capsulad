package trainworker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"capsulad/internal/audio"
	"capsulad/internal/wakeword"
	"capsulad/internal/wakeword/trainworker/trainfixture"
)

// The test binary doubles as the child. Each mode is selected by the first
// argument, exactly the way the daemon executable dispatches Arg.
const (
	modeReal        = Arg
	modeEcho        = "__trainworker_test_echo"
	modeBlock       = "__trainworker_test_block"
	modeCrash       = "__trainworker_test_crash"
	modeSelfKill    = "__trainworker_test_selfkill"
	modeGarbage     = "__trainworker_test_garbage"
	modeWrongGen    = "__trainworker_test_wronggen"
	modeNoResult    = "__trainworker_test_noresult"
	modeBadArtifact = "__trainworker_test_badartifact"
	modeEnv         = "__trainworker_test_env"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		if code, ok := runChildMode(os.Args[1]); ok {
			os.Exit(code)
		}
	}
	os.Exit(m.Run())
}

func runChildMode(mode string) (int, bool) {
	switch mode {
	case modeReal:
		return Main(), true
	case modeEcho:
		return Serve(os.Stdin, os.Stdout, echoTrain), true
	case modeEnv:
		return Serve(os.Stdin, os.Stdout, func(context.Context, wakeword.Enrollment, wakeword.TrainOptions) (*wakeword.Classifier, error) {
			return nil, &wakeword.TrainingFailure{Causes: []wakeword.FailureCause{wakeword.CauseInternal},
				Detail: fmt.Sprintf("env=%q", os.Environ())}
		}), true
	case modeBlock:
		return Serve(os.Stdin, os.Stdout, func(ctx context.Context, _ wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
			opts.Progress("embed", 0.5)
			<-ctx.Done() // only the lifeline cancels the child; the parent kills it first
			return nil, ctx.Err()
		}), true
	case modeCrash:
		return Serve(os.Stdin, os.Stdout, func(context.Context, wakeword.Enrollment, wakeword.TrainOptions) (*wakeword.Classifier, error) {
			panic("simulated trainer crash")
		}), true
	case modeSelfKill:
		return Serve(os.Stdin, os.Stdout, func(_ context.Context, _ wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
			opts.Progress("train", 0.25)
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL) // what the OOM killer does
			select {}
		}), true
	case modeGarbage:
		os.Stdout.WriteString("this is not an event\n")
		time.Sleep(time.Minute)
		return 0, true
	case modeWrongGen:
		job, _, err := ReadJob(os.Stdin)
		if err != nil {
			return exitProtocol, true
		}
		raw, _ := json.Marshal(Event{Type: EventResult, Result: &Result{Generation: job.Generation + 1, Status: StatusRefused,
			Failure: &wakeword.TrainingFailure{Causes: []wakeword.FailureCause{wakeword.CauseTuneGateFailed}}}})
		os.Stdout.Write(append(raw, '\n'))
		return 0, true
	case modeNoResult:
		_, _, _ = ReadJob(os.Stdin)
		return 0, true
	case modeBadArtifact:
		job, _, err := ReadJob(os.Stdin)
		if err != nil {
			return exitProtocol, true
		}
		_ = os.WriteFile(job.Output, []byte(`{"version":3}`), 0o600)
		raw, _ := json.Marshal(Event{Type: EventResult, Result: &Result{Generation: job.Generation, Status: StatusTrained,
			Size: 13, SHA256: strings.Repeat("0", 64)}})
		os.Stdout.Write(append(raw, '\n'))
		return 0, true
	}
	return 0, false
}

// echoTrain stands in for the trainer: it records a digest of exactly what it
// was handed in an otherwise valid classifier, so a test can compare the
// child's inputs with the parent's.
func echoTrain(_ context.Context, en wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
	opts.Progress("embed", 0.25)
	opts.Progress("embed", 1)
	clf := wakeword.NewClassifier(opts.ID, opts.Display, opts.Language, opts.Seed)
	clf.Trained = map[string]any{"inputs": inputsDigest(en, opts)}
	return clf, nil
}

func inputsDigest(en wakeword.Enrollment, opts wakeword.TrainOptions) string {
	// Every option except the Progress callback, which cannot be encoded.
	raw, err := json.Marshal(struct {
		En                                           wakeword.Enrollment
		ID, Display, Language, Negatives, Processing string
		Seed                                         uint64
		RawTakesConverted                            int
	}{en, opts.ID, opts.Display, opts.Language, opts.NegativesPath, opts.InputProcessing, opts.Seed, opts.RawTakesConverted})
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func testCommand(t *testing.T, mode string) Command {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Command{Path: exe, Args: []string{mode}}
}

func testOptions(negatives string) wakeword.TrainOptions {
	return wakeword.TrainOptions{
		ID: "fixture.word", Display: "Фикстура", Language: "ru", Seed: 1<<63 + 12345,
		NegativesPath: negatives, InputProcessing: audio.CaptureProcessingTap, RawTakesConverted: 2,
	}
}

func testJob(t *testing.T, opts wakeword.TrainOptions, en wakeword.Enrollment) Job {
	t.Helper()
	out := filepath.Join(t.TempDir(), "classifier.json")
	return NewJob(7, out, Limits{HeapLimitMB: 80, GCPercent: 50, Nice: 10, Batch: true, OOMScoreAdj: 500}, opts, en)
}

type recorder struct {
	mu     sync.Mutex
	stages []string
	logs   []string
}

func (r *recorder) hooks(onProgress func(string, float64)) Hooks {
	return Hooks{
		Progress: func(stage string, fraction float64) {
			r.mu.Lock()
			r.stages = append(r.stages, fmt.Sprintf("%s:%.2f", stage, fraction))
			r.mu.Unlock()
			if onProgress != nil {
				onProgress(stage, fraction)
			}
		},
		Log: func(level, message string) {
			r.mu.Lock()
			r.logs = append(r.logs, level+": "+message)
			r.mu.Unlock()
		},
	}
}

func TestJobRoundTripsExactly(t *testing.T) {
	en := trainfixture.Enrollment()
	en.False = [][]int16{{-32768, 0, 32767, 1, -1}}
	opts := testOptions("/x/negatives.bin")
	job := testJob(t, opts, en)
	var buf bytes.Buffer
	if err := WriteJob(&buf, job, en); err != nil {
		t.Fatal(err)
	}
	gotJob, gotEn, err := ReadJob(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotJob, job) {
		t.Fatalf("job = %+v, want %+v", gotJob, job)
	}
	if !reflect.DeepEqual(gotEn, en) {
		t.Fatal("enrollment PCM did not round-trip")
	}
	if !reflect.DeepEqual(gotJob.Options(), opts) {
		t.Fatalf("options = %+v, want %+v", gotJob.Options(), opts)
	}
}

func TestReadJobRefusesOversizedOrTruncatedJobs(t *testing.T) {
	en := trainfixture.Enrollment()
	job := testJob(t, testOptions("/n"), en)
	var buf bytes.Buffer
	if err := WriteJob(&buf, job, en); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadJob(bytes.NewReader(buf.Bytes()[:buf.Len()-1])); err == nil {
		t.Fatal("truncated PCM was accepted")
	}
	tooMany := job
	tooMany.Takes = make([]int, MaxTakes+1)
	buf.Reset()
	if err := WriteJob(&buf, tooMany, wakeword.Enrollment{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadJob(&buf); err == nil || !strings.Contains(err.Error(), "takes") {
		t.Fatalf("too many takes error = %v", err)
	}
	stale := job
	stale.Version = ProtocolVersion + 1
	buf.Reset()
	if err := WriteJob(&buf, stale, en); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadJob(&buf); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("version mismatch error = %v", err)
	}
}

// TestServeExitsWhenLifelineCloses proves an orphaned child stops: once the
// parent's end of stdin closes, the training context is cancelled and Serve
// returns without reporting a result.
func TestServeExitsWhenLifelineCloses(t *testing.T) {
	en := trainfixture.Enrollment()
	job := testJob(t, testOptions("/n"), en)
	inR, inW := io.Pipe()
	var out bytes.Buffer
	started := make(chan struct{})
	code := make(chan int, 1)
	go func() {
		code <- Serve(inR, &lockedWriter{w: &out}, func(ctx context.Context, _ wakeword.Enrollment, _ wakeword.TrainOptions) (*wakeword.Classifier, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}()
	if err := WriteJob(inW, job, en); err != nil {
		t.Fatal(err)
	}
	<-started
	inW.Close()
	select {
	case got := <-code:
		if got != exitOrphaned {
			t.Fatalf("exit code = %d, want %d", got, exitOrphaned)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not stop after its lifeline closed")
	}
	if strings.Contains(out.String(), `"type":"result"`) {
		t.Fatalf("an orphaned child reported a result: %s", out.String())
	}
	if _, err := os.Stat(job.Output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned child left an artifact: %v", err)
	}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestRunDeliversExactInputsAndArtifact runs a real child process and checks
// the child trained on byte-identical inputs and options, progress arrived
// unchanged and the artifact came back verified.
func TestRunDeliversExactInputsAndArtifact(t *testing.T) {
	en := trainfixture.Enrollment()
	opts := testOptions("/n/negatives.bin")
	job := testJob(t, opts, en)
	var rec recorder
	out, err := Run(context.Background(), testCommand(t, modeEcho), job, en, rec.hooks(nil))
	if err != nil {
		t.Fatalf("Run: %v (logs %v)", err, rec.logs)
	}
	clf, err := wakeword.DecodeClassifier(out.Artifact)
	if err != nil {
		t.Fatalf("artifact: %v", err)
	}
	opts.Progress = func(string, float64) {}
	if got, want := clf.Trained["inputs"], inputsDigest(en, opts); got != want {
		t.Fatalf("child trained on different inputs: digest %v, want %v", got, want)
	}
	if want := []string{"embed:0.25", "embed:1.00"}; !reflect.DeepEqual(rec.stages, want) {
		t.Fatalf("progress = %v, want %v", rec.stages, want)
	}
	if len(rec.logs) == 0 || !strings.Contains(rec.logs[0], "heap limit 80 MiB, GOGC 50") {
		t.Fatalf("limits were not reported: %v", rec.logs)
	}
	if out.Usage.Wall <= 0 {
		t.Fatalf("usage not measured: %+v", out.Usage)
	}
}

func TestRunGivesChildAnEmptyEnvironment(t *testing.T) {
	t.Setenv("CAPSULAD_SECRET_FOR_TEST", "must-not-leak")
	en := trainfixture.Enrollment()
	_, err := Run(context.Background(), testCommand(t, modeEnv), testJob(t, testOptions("/n"), en), en, Hooks{})
	var failure *wakeword.TrainingFailure
	if !errors.As(err, &failure) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(failure.Detail, "CAPSULAD_SECRET_FOR_TEST") {
		t.Fatalf("child inherited the parent environment: %s", failure.Detail)
	}
}

// TestRunCancellationKillsAndReapsChild cancels at a barrier (the child's
// first progress event), then proves the child process is gone and left no
// artifact.
func TestRunCancellationKillsAndReapsChild(t *testing.T) {
	en := trainfixture.Enrollment()
	job := testJob(t, testOptions("/n"), en)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var rec recorder
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, testCommand(t, modeBlock), job, en, rec.hooks(func(string, float64) { cancel() }))
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want cancellation", err)
	}
	pid := childPID(t, rec.logs)
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child %d still exists after Run returned: %v", pid, err)
	}
	if _, err := os.Stat(job.Output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled child left an artifact: %v", err)
	}
}

func childPID(t *testing.T, logs []string) int {
	t.Helper()
	for _, line := range logs {
		if _, rest, ok := strings.Cut(line, "worker pid "); ok {
			if pid, err := strconv.Atoi(strings.SplitN(rest, ":", 2)[0]); err == nil {
				return pid
			}
		}
	}
	t.Fatalf("no pid in logs %v", logs)
	return 0
}

func TestRunReportsCleanFailures(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want string
	}{
		{modeCrash, "simulated trainer crash"},
		{modeSelfKill, "out of memory"},
		{modeGarbage, "malformed output"},
		{modeWrongGen, "expected run 7"},
		{modeNoResult, "without a result"},
		{modeBadArtifact, "could not be read back"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			en := trainfixture.Enrollment()
			job := testJob(t, testOptions("/n"), en)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, err := Run(ctx, testCommand(t, tc.mode), job, en, Hooks{})
			var failure *wakeword.TrainingFailure
			if !errors.As(err, &failure) || failure.Cause() != wakeword.CauseInternal {
				t.Fatalf("err = %#v, want an internal training failure", err)
			}
			if !strings.Contains(failure.Detail, tc.want) {
				t.Fatalf("detail %q does not mention %q", failure.Detail, tc.want)
			}
		})
	}
}

func TestRunMissingExecutableFails(t *testing.T) {
	en := trainfixture.Enrollment()
	_, err := Run(context.Background(), Command{Path: filepath.Join(t.TempDir(), "absent")}, testJob(t, testOptions("/n"), en), en, Hooks{})
	var failure *wakeword.TrainingFailure
	if !errors.As(err, &failure) || !strings.Contains(failure.Detail, "could not start") {
		t.Fatalf("err = %v", err)
	}
}

// TestWorkerRefusalMatchesInProcess runs the real trainer in a child and in
// this process on input it refuses quickly (one silent take, too few room
// takes) and requires the identical structured refusal.
func TestWorkerRefusalMatchesInProcess(t *testing.T) {
	en := trainfixture.Enrollment()
	en.Takes[2] = make([]int16, len(en.Takes[2]))
	en.Ambient = en.Ambient[:2]
	opts := testOptions(filepath.Join(t.TempDir(), "absent.bin"))
	_, want := wakeword.Train(context.Background(), en, opts)
	var wantFailure *wakeword.TrainingFailure
	if !errors.As(want, &wantFailure) {
		t.Fatalf("in-process err = %v", want)
	}
	_, got := Run(context.Background(), testCommand(t, modeReal), testJob(t, opts, en), en, Hooks{})
	var gotFailure *wakeword.TrainingFailure
	if !errors.As(got, &gotFailure) {
		t.Fatalf("worker err = %v", got)
	}
	if !reflect.DeepEqual(gotFailure, wantFailure) {
		t.Fatalf("worker refusal %+v\nin-process %+v", gotFailure, wantFailure)
	}
}

// TestWorkerClassifierIsBitIdentical is the equivalence proof: the real
// trainer, run in the child under the device resource limits, produces the
// very bytes the in-process path encodes for the same inputs and seed. It
// runs two complete fits (tens of seconds), so -short and the race detector
// skip it.
func TestWorkerClassifierIsBitIdentical(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("two complete training runs; run without -short and -race")
	}
	negatives, err := trainfixture.WriteCorpus(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	en := trainfixture.Enrollment()
	opts := testOptions(negatives)
	type res struct {
		raw []byte
		err error
	}
	inProc := make(chan res, 1)
	go func() {
		clf, err := wakeword.Train(context.Background(), en, opts)
		if err != nil {
			inProc <- res{nil, err}
			return
		}
		raw, err := json.Marshal(clf)
		inProc <- res{raw, err}
	}()
	var stages []string
	out, err := Run(context.Background(), testCommand(t, modeReal), testJob(t, opts, en), en, Hooks{
		Progress: func(stage string, _ float64) {
			if len(stages) == 0 || stages[len(stages)-1] != stage {
				stages = append(stages, stage)
			}
		},
	})
	if err != nil {
		t.Fatalf("worker: %v", err)
	}
	want := <-inProc
	if want.err != nil {
		t.Fatalf("in-process: %v", want.err)
	}
	if !bytes.Equal(out.Artifact, want.raw) {
		t.Fatalf("worker artifact (%d bytes) differs from the in-process one (%d bytes)", len(out.Artifact), len(want.raw))
	}
	wantStages := []string{"validate", "prepare", "augment", "embed", "negatives", "train", "calibrate", "finaltest"}
	if !reflect.DeepEqual(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	t.Logf("worker usage: %s", out.Usage)
}
