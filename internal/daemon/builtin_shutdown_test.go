package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/logbus"
	"capsulad/internal/supervisor"
)

// TestCleanShutdownEndsBuiltinRunsWithoutErrors is the SIGTERM path: the
// daemon context is cancelled, which ends the built-ins' loopback streams
// before the supervisor stops their runs. That must read as an orderly stop —
// terminal EXITED/"stopped" events, no FAILED run, no recovery and nothing
// above INFO from the built-ins — not as stream failures. With error-only
// persistence every false ERROR would be a flash write on every restart.
func TestCleanShutdownEndsBuiltinRunsWithoutErrors(t *testing.T) {
	base := shortTempDir(t)
	cfg := DefaultConfig()
	cfg.DataDir = base
	cfg.RunDir = filepath.Join(base, "run")
	cfg.SocketPath = filepath.Join(cfg.RunDir, "hal.sock")
	cfg.AppsDir = filepath.Join(base, "apps")
	cfg.AssetsDir = filepath.Join(base, "assets")
	cfg.WebUIAddr = ""
	cfg.SandboxMode = "none"
	cfg.NativeLibDir = nativeLibDir(t)
	cfg.LogErrorsToDisk = true
	if err := os.MkdirAll(cfg.AppsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- d.Run() }()
	for _, id := range []string{clockAppID, ringAppID} {
		waitFor(t, 10*time.Second, id+" ready", func() bool {
			_, ok := d.sup.ReadyRun(id)
			return ok
		})
	}
	clockRun, _ := d.sup.ReadyRun(clockAppID)
	ringRun, _ := d.sup.ReadyRun(ringAppID)
	logs := d.logs.Subscribe("", 1<<14)
	runs, stopRuns := d.subscribeRuns()
	defer stopRuns()

	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("daemon shutdown timed out")
	}

	var records []logbus.Entry
	for e := range logs.C {
		records = append(records, e)
	}
	for _, e := range records {
		builtin := e.Component == clockAppID || e.Component == ringAppID ||
			e.AppID == clockAppID || e.AppID == ringAppID
		if builtin && (e.Severity == "WARN" || e.Severity == "ERROR") {
			t.Errorf("clean shutdown logged %s %s/%s: %s", e.Severity, e.Component, e.AppID, e.Message)
		}
		if e.Severity == "ERROR" {
			t.Errorf("clean shutdown logged ERROR %s/%s: %s", e.Component, e.AppID, e.Message)
		}
		if strings.Contains(e.Message, "failed built-in") || strings.Contains(e.Message, "recovering run") {
			t.Errorf("clean shutdown started a recovery: %s", e.Message)
		}
	}

	terminal := map[string]supervisor.Run{}
	drain := time.After(time.Second)
collect:
	for {
		select {
		case run := <-runs:
			if run.State == supervisor.Exited || run.State == supervisor.Failed {
				terminal[run.RunID] = run
			}
		case <-drain:
			break collect
		}
	}
	for _, want := range []supervisor.Run{clockRun, ringRun} {
		got, ok := terminal[want.RunID]
		if !ok {
			t.Errorf("%s run %s published no terminal event", want.AppID, want.RunID)
			continue
		}
		if got.State != supervisor.Exited || got.Detail != "stopped" {
			t.Errorf("%s terminal event = %s %q, want EXITED \"stopped\"", want.AppID, got.State, got.Detail)
		}
	}
	d.systemFailMu.Lock()
	restarting := len(d.systemRestarting)
	d.systemFailMu.Unlock()
	if restarting != 0 {
		t.Errorf("shutdown scheduled %d built-in restarts", restarting)
	}

	data, err := os.ReadFile(filepath.Join(base, "capsulad.log"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Errorf("clean shutdown wrote to the error log:\n%s", data)
	}
}

// TestBuiltinStreamFailureStillLogsErrorAndRecovers keeps the other side of
// the distinction: a stream the server ends while the run is still wanted is
// a failure, logged as ERROR, and the run is replaced.
func TestBuiltinStreamFailureStillLogsErrorAndRecovers(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	first, ok := d.sup.ReadyRun(clockAppID)
	if !ok {
		t.Fatal("clock is not ready")
	}
	clock := d.builtins.clock
	clock.mu.Lock()
	pres := clock.pres
	clock.mu.Unlock()
	if pres == nil {
		t.Fatal("clock has no baseline presentation")
	}
	// A ring frame on a segment presentation is rejected by the presentation
	// service, which ends the stream with InvalidArgument: a genuine failure
	// on the run's own stream, unrelated to any stop.
	if err := pres.UpdateFrame(&frameworkv1.PresentationFrame{
		Payload: &frameworkv1.PresentationFrame_Ring{Ring: &frameworkv1.RingFrame{}},
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "clock replaced by recovery", func() bool {
		run, ok := d.sup.ReadyRun(clockAppID)
		return ok && run.RunID != first.RunID
	})
	var failed, supervisorFailed bool
	for _, e := range d.logs.Snapshot("") {
		if e.Severity != "ERROR" {
			continue
		}
		if e.Component == clockAppID && strings.Contains(e.Message, "internal stream failed") {
			failed = true
		}
		if e.Component == "supervisor" && e.AppID == clockAppID && strings.Contains(e.Message, "failed built-in run="+first.RunID) {
			supervisorFailed = true
		}
	}
	if !failed || !supervisorFailed {
		t.Fatalf("stream failure logged ERROR: runtime=%v supervisor=%v", failed, supervisorFailed)
	}
}
