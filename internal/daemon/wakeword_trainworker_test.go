package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend/profile"
	"capsulad/internal/wakeword"
	"capsulad/internal/wakeword/trainworker"
)

// The daemon test binary doubles as the training child, selected by its first
// argument the same way cmd/capsulad dispatches trainworker.Arg. The fake
// trainers keep these tests fast; the real trainer's child/in-process
// equivalence is proven in internal/wakeword/trainworker.
const (
	childEcho     = "__daemon_test_train_echo"
	childBlock    = "__daemon_test_train_block"
	childSelfKill = "__daemon_test_train_selfkill"
	childWrongID  = "__daemon_test_train_wrongid"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case trainworker.Arg:
			os.Exit(trainworker.Main())
		case childEcho:
			os.Exit(trainworker.Serve(os.Stdin, os.Stdout, echoTrainer))
		case childWrongID:
			os.Exit(trainworker.Serve(os.Stdin, os.Stdout, func(ctx context.Context, en wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
				opts.ID = "word.someone_else"
				return echoTrainer(ctx, en, opts)
			}))
		case childBlock:
			os.Exit(trainworker.Serve(os.Stdin, os.Stdout, func(ctx context.Context, _ wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
				opts.Progress("embed", 0.5)
				<-ctx.Done()
				return nil, ctx.Err()
			}))
		case childSelfKill:
			os.Exit(trainworker.Serve(os.Stdin, os.Stdout, func(_ context.Context, _ wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
				opts.Progress("train", 0.3)
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				select {}
			}))
		}
	}
	os.Exit(m.Run())
}

// echoTrainer returns a deterministic, installable classifier that records a
// digest of exactly the inputs and options it was handed.
func echoTrainer(_ context.Context, en wakeword.Enrollment, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
	for _, stage := range []string{"validate", "embed", "train", "finaltest"} {
		opts.Progress(stage, 0)
		opts.Progress(stage, 1)
	}
	// Every option except the Progress callback, which cannot be encoded.
	raw, err := json.Marshal(struct {
		En                                           wakeword.Enrollment
		ID, Display, Language, Negatives, Processing string
		Seed                                         uint64
		RawTakesConverted                            int
	}{en, opts.ID, opts.Display, opts.Language, opts.NegativesPath, opts.InputProcessing, opts.Seed, opts.RawTakesConverted})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	clf := wakeword.NewClassifier(opts.ID, opts.Display, opts.Language, opts.Seed)
	clf.Threshold = 0.6
	clf.Trained = map[string]any{
		"seed":   opts.Seed,
		"inputs": hex.EncodeToString(sum[:]),
		"input_audio": map[string]any{
			"processing_tap":      opts.InputProcessing,
			"raw_takes_converted": opts.RawTakesConverted,
		},
		"metrics": map[string]any{
			"threshold":  0.6,
			"tune":       map[string]any{"word_recordings": 2, "detected": 2, "recall": 1, "false_activations": 0},
			"final_test": map[string]any{"word_recordings": 2, "detected": 2, "recall": 1, "false_activations": 0},
		},
	}
	return clf, nil
}

func useTrainChild(t *testing.T, mode string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	previous := wakeTrainCommand
	wakeTrainCommand = func() (trainworker.Command, error) {
		return trainworker.Command{Path: exe, Args: []string{mode}}, nil
	}
	t.Cleanup(func() { wakeTrainCommand = previous })
}

// newWorkerTrainingDaemon is a wakeword daemon with a complete selection on
// disk and the simulator profile's training envelope.
func newWorkerTrainingDaemon(t *testing.T) (*Daemon, trainSelection) {
	t.Helper()
	d := newWakewordTestDaemon(t)
	prof := profile.Simulator
	d.cfg.Profile = &prof
	d.cfg.RunDir = filepath.Join(d.cfg.DataDir, "run")
	word := recordFakeTakes(t, d, "word", 6)
	background := recordFakeTakes(t, d, "background", 6)
	return d, trainSelection{
		Display: "Маруся", Language: "ru", Seed: 1<<63 + 99,
		Word: word, Room: background[:3], Speech: background[3:],
	}
}

func assertNoTrainingLeftovers(t *testing.T, d *Daemon) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(d.cfg.RunDir, wakeTrainDirPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("training left private directories behind: %v", left)
	}
	if !wakeTrainMu.TryLock() {
		t.Fatal("training lock still held after the run returned")
	}
	wakeTrainMu.Unlock()
}

// installedIDs lists the valid artifacts (the test daemon may seed a bundled
// word on its first scan).
func installedIDs(d *Daemon) string {
	valid, _ := d.rescanWakewords()
	ids := make([]string, 0, len(valid))
	for _, stored := range valid {
		ids = append(ids, stored.ID)
	}
	return strings.Join(ids, ",")
}

func workerPIDFromLog(t *testing.T, d *Daemon) int {
	t.Helper()
	for _, e := range d.logs.Snapshot("") {
		if _, rest, ok := strings.Cut(e.Message, "worker pid "); ok {
			if pid, err := strconv.Atoi(strings.SplitN(rest, ":", 2)[0]); err == nil {
				return pid
			}
		}
	}
	t.Fatal("the child's pid was not logged")
	return 0
}

// TestTrainWakewordRunsInChildAndInstallsItsBytes is the daemon-side
// equivalence: the child trains on exactly what loadSelection produced with the
// options the in-process path used, the installed artifact is byte for byte
// the encoding of that result, and progress reaches the caller through the
// same stage mapping.
func TestTrainWakewordRunsInChildAndInstallsItsBytes(t *testing.T) {
	useTrainChild(t, childEcho)
	d, sel := newWorkerTrainingDaemon(t)
	stale := filepath.Join(d.cfg.RunDir, wakeTrainDirPrefix+"crashed")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var stages []string
	var fractions []float64
	clf, err := d.TrainWakeword(context.Background(), sel, func(stage string, fraction float64) {
		mu.Lock()
		defer mu.Unlock()
		if len(stages) == 0 || stages[len(stages)-1] != stage {
			stages = append(stages, stage)
		}
		fractions = append(fractions, fraction)
	})
	if err != nil {
		t.Fatalf("TrainWakeword: %v", err)
	}

	en, inputs, err := d.loadSelection(sel)
	if err != nil {
		t.Fatal(err)
	}
	want, err := echoTrainer(context.Background(), en, wakeword.TrainOptions{
		ID: clf.ID, Display: "Маруся", Language: "ru", Seed: sel.Seed,
		NegativesPath: d.negativesPath(), InputProcessing: inputs.Tap,
		RawTakesConverted: inputs.RawTakesConverted, Progress: func(string, float64) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantRaw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := os.ReadFile(d.classifierPath(clf.ID))
	if err != nil {
		t.Fatalf("installed artifact: %v", err)
	}
	if string(installed) != string(wantRaw) {
		t.Fatalf("installed artifact differs from the in-process encoding of the same inputs")
	}
	// The 64-bit seed survives exactly: the daemon installs the child's bytes,
	// not a float64 re-encoding of them.
	if !strings.Contains(string(installed), `"seed":9223372036854775907`) {
		t.Fatal("seed was not preserved exactly")
	}
	if want := []string{"load", "validate", "embed", "train", "finaltest", "install"}; strings.Join(stages, ",") != strings.Join(want, ",") {
		t.Fatalf("stages = %v, want %v", stages, want)
	}
	for i := 1; i < len(fractions); i++ {
		if fractions[i] < fractions[i-1] {
			t.Fatalf("progress went backwards: %v", fractions)
		}
	}
	if !strings.Contains(","+installedIDs(d)+",", ","+clf.ID+",") {
		t.Fatalf("installed words %q do not include %s", installedIDs(d), clf.ID)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a stale private directory from a crashed run was not removed")
	}
	assertNoTrainingLeftovers(t, d)
}

// TestTrainWakewordClassifierRPCUsesChild drives the real RPC handler: the
// stream carries the child's progress and the installed certificate exactly
// as before.
func TestTrainWakewordClassifierRPCUsesChild(t *testing.T) {
	useTrainChild(t, childEcho)
	d, sel := newWorkerTrainingDaemon(t)
	stream := &fakeTrainStream{ctx: context.Background()}
	err := (&assistantService{d: d}).TrainWakewordClassifier(&frameworkv1.TrainWakewordClassifierRequest{
		DisplayName: sel.Display, Language: sel.Language, Seed: sel.Seed,
		WordSampleIds: sel.Word, RoomSampleIds: sel.Room, SpeechSampleIds: sel.Speech,
	}, stream)
	if err != nil {
		t.Fatalf("RPC: %v", err)
	}
	events := stream.snapshot()
	if len(events) < 3 {
		t.Fatalf("events = %v", events)
	}
	if events[1].Stage != "load" && events[0].Stage != "load" {
		t.Fatalf("first stages = %q, %q", events[0].Stage, events[1].Stage)
	}
	last := events[len(events)-1]
	if last.Stage != "installed" || last.Classifier == nil || len(last.Metrics) != 2 {
		t.Fatalf("terminal event = %+v", last)
	}
	assertNoTrainingLeftovers(t, d)
}

type fakeTrainStream struct {
	frameworkv1.AssistantService_TrainWakewordClassifierServer
	ctx    context.Context
	mu     sync.Mutex
	events []*frameworkv1.TrainWakewordEvent
}

func (s *fakeTrainStream) Context() context.Context { return s.ctx }

func (s *fakeTrainStream) Send(ev *frameworkv1.TrainWakewordEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

func (s *fakeTrainStream) snapshot() []*frameworkv1.TrainWakewordEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*frameworkv1.TrainWakewordEvent(nil), s.events...)
}

// TestTrainWakewordTerminationKillsChild covers request cancellation, daemon
// shutdown and the daemon's own timeout. Each is triggered at a barrier (the
// child's first progress event), and each run must return the right error,
// leave the child reaped, install nothing and release the lock and the
// private directory.
func TestTrainWakewordTerminationKillsChild(t *testing.T) {
	for _, tc := range []struct {
		name string
		code codes.Code
	}{
		{"request cancelled", codes.Canceled},
		{"daemon stopping", codes.Canceled},
		{"timeout", codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTrainChild(t, childBlock)
			d, sel := newWorkerTrainingDaemon(t)
			before := installedIDs(d)
			ctx, cancelRequest := context.WithCancel(context.Background())
			defer cancelRequest()
			daemonCtx, stopDaemon := context.WithCancel(d.ctx)
			defer stopDaemon()
			d.ctx = daemonCtx
			if tc.name == "timeout" {
				previous := wakeTrainTimeout
				wakeTrainTimeout = 300 * time.Millisecond
				t.Cleanup(func() { wakeTrainTimeout = previous })
			}
			var once sync.Once
			done := make(chan error, 1)
			go func() {
				_, err := d.TrainWakeword(ctx, sel, func(stage string, _ float64) {
					if stage != "embed" {
						return
					}
					once.Do(func() {
						switch tc.name {
						case "request cancelled":
							cancelRequest()
						case "daemon stopping":
							stopDaemon()
						}
					})
				})
				done <- err
			}()
			var err error
			select {
			case err = <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("training did not end")
			}
			if got := status.Code(trainRPCStatus(err)); got != tc.code {
				t.Fatalf("err = %v (code %v), want %v", err, got, tc.code)
			}
			pid := workerPIDFromLog(t, d)
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("child %d survived: %v", pid, err)
			}
			if got := installedIDs(d); got != before {
				t.Fatalf("a terminated run changed the installed words: %q, was %q", got, before)
			}
			assertNoTrainingLeftovers(t, d)
		})
	}
}

// TestTrainWakewordChildFailuresAreCleanRefusals: a child killed like the OOM
// killer would, and a child whose artifact names another word, both end as an
// internal training failure with nothing installed and nothing left behind.
func TestTrainWakewordChildFailuresAreCleanRefusals(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want string
	}{
		{childSelfKill, "out of memory"},
		{childWrongID, "unusable classifier"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			useTrainChild(t, tc.mode)
			d, sel := newWorkerTrainingDaemon(t)
			before := installedIDs(d)
			_, err := d.TrainWakeword(context.Background(), sel, nil)
			var failure *wakeword.TrainingFailure
			if !errors.As(err, &failure) || failure.Cause() != wakeword.CauseInternal || !strings.Contains(failure.Detail, tc.want) {
				t.Fatalf("err = %v, want an internal failure mentioning %q", err, tc.want)
			}
			if got := status.Code(trainRPCStatus(err)); got != codes.Internal {
				t.Fatalf("code = %v", got)
			}
			if got := installedIDs(d); got != before {
				t.Fatalf("a failed run changed the installed words: %q, was %q", got, before)
			}
			assertNoTrainingLeftovers(t, d)
		})
	}
}

func TestAcceptTrainedArtifactRefusesUntrustedOutput(t *testing.T) {
	opts := wakeword.TrainOptions{ID: "word.a", Display: "A", Language: "ru", InputProcessing: "framework.dsp.v1"}
	good, err := echoTrainer(context.Background(), wakeword.Enrollment{}, withNoopProgress(opts))
	if err != nil {
		t.Fatal(err)
	}
	goodRaw, _ := json.Marshal(good)
	if _, err := acceptTrainedArtifact(goodRaw, opts); err != nil {
		t.Fatalf("valid artifact refused: %v", err)
	}
	mutate := func(edit func(map[string]any)) []byte {
		var doc map[string]any
		if err := json.Unmarshal(goodRaw, &doc); err != nil {
			t.Fatal(err)
		}
		edit(doc)
		raw, _ := json.Marshal(doc)
		return raw
	}
	for name, raw := range map[string][]byte{
		"not json":       []byte("{"),
		"unknown field":  mutate(func(m map[string]any) { m["extra"] = true }),
		"other language": mutate(func(m map[string]any) { m["language"] = "en" }),
		"no certificate": mutate(func(m map[string]any) { delete(m["trained"].(map[string]any), "metrics") }),
		"other tap": mutate(func(m map[string]any) {
			m["trained"].(map[string]any)["input_audio"] = map[string]any{"processing_tap": "raw"}
		}),
		"bad tensor":    mutate(func(m map[string]any) { m["w3"] = []float64{1} }),
		"trailing data": append(append([]byte(nil), goodRaw...), []byte(" {}")...),
	} {
		if _, err := acceptTrainedArtifact(raw, opts); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func withNoopProgress(opts wakeword.TrainOptions) wakeword.TrainOptions {
	opts.Progress = func(string, float64) {}
	return opts
}
