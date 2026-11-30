package daemon

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/settings"
	"capsulad/internal/supervisor"
)

func assertNoPublicBuiltinRun(t *testing.T, d *Daemon, appID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
	res, err := client.ListRuns(ctx, &frameworkv1.ListRunsRequest{AppId: appID})
	if err != nil {
		t.Fatalf("ListRuns(%s): %v", appID, err)
	}
	if len(res.Runs) != 0 {
		t.Fatalf("ListRuns(%s) reported resurrected runs: %+v", appID, res.Runs)
	}
}

func TestLaunchDoesNotSucceedDuringBuiltinStop(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	// Hold the real clock's teardown boundary so Stop and Launch overlap
	// deterministically without replacing either lifecycle implementation.
	d.builtins.clock.alertMu.Lock()
	locked := true
	defer func() {
		if locked {
			d.builtins.clock.alertMu.Unlock()
		}
	}()
	done := make(chan bool, 1)
	runID := d.SystemAppRunID(clockAppID)
	go func() { done <- d.Stop(runID) }()
	waitFor(t, time.Second, "clock stopping", func() bool {
		run, exists := d.sup.Get(runID)
		return exists && run.State == supervisor.Stopping
	})
	if _, _, _, err := d.Launch(clockAppID, nil); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Launch during Stop returned %v; must not promise a run about to disappear", err)
	}
	d.builtins.clock.alertMu.Unlock()
	locked = false
	select {
	case stopped := <-done:
		if !stopped {
			t.Fatal("clock Stop failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("clock Stop did not finish")
	}
	if _, _, _, err := d.Launch(clockAppID, nil); err != nil {
		t.Fatal(err)
	}
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
}

func TestBuiltinWatchReportsStoppedRun(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	conn := dialTest(t, d.cfg.SocketPath)
	client := frameworkv1.NewApplicationServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	watch, err := client.WatchRuns(ctx, &frameworkv1.WatchRunsRequest{AppId: clockAppID})
	if err != nil {
		t.Fatal(err)
	}
	first, err := watch.Recv()
	if err != nil || first.GetRun().GetState() != frameworkv1.AppRunState_APP_READY {
		t.Fatalf("initial clock run: %v, %v", first, err)
	}
	runID := first.GetRun().GetRunId()
	if _, err := client.Stop(ctx, &frameworkv1.StopRequest{RunId: runID}); err != nil {
		t.Fatal(err)
	}
	for {
		event, err := watch.Recv()
		if err != nil {
			t.Fatalf("watch never reported the stopped run: %v", err)
		}
		if event.GetRun().GetState() == frameworkv1.AppRunState_APP_EXITED {
			if event.GetRun().GetRunId() != runID {
				t.Fatalf("wrong terminal run: %v", event)
			}
			break
		}
	}
}

func TestBuiltinFailureCannotPublishReplacementDuringTeardown(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	old := d.SystemAppRunID(clockAppID)
	d.builtins.clock.alertMu.Lock()
	locked := true
	defer func() {
		if locked {
			d.builtins.clock.alertMu.Unlock()
		}
	}()
	failed := make(chan struct{})
	go func() { d.recoverSystemApp(clockAppID, old); close(failed) }()
	waitFor(t, time.Second, "failed run removed", func() bool {
		_, ok := d.sup.Get(old)
		return !ok
	})
	started := make(chan string, 1)
	go func() {
		id, _ := d.startSystemApp(clockAppID)
		started <- id
	}()
	select {
	case id := <-started:
		t.Fatalf("replacement %q started before old runtime stopped", id)
	case <-time.After(100 * time.Millisecond):
	}
	if id, ok := d.bus.ReadyApp(clockAppID); ok {
		t.Fatalf("endpoint %q remained routable during teardown", id)
	}
	d.builtins.clock.alertMu.Unlock()
	locked = false
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("failure teardown did not finish")
	}
	select {
	case id := <-started:
		if id == "" || id == old {
			t.Fatalf("replacement run = %q, old = %q", id, old)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replacement did not start")
	}
}

func TestInterfaceDiscoveryWaitsForPackageLifecycle(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	svc := &appInterfaceService{d: d}
	d.pkgMu.Lock()
	done := make(chan error, 1)
	go func() {
		desc, err := svc.DescribeInterface(context.Background(), &frameworkv1.DescribeAppInterfaceRequest{AppId: clockAppID, GrpcService: clockServiceName})
		if err == nil && (desc.GetInfo().GetRunId() == "" || len(desc.GetFileDescriptorSet()) == 0) {
			err = status.Error(codes.Internal, "missing run or descriptor")
		}
		done <- err
	}()
	select {
	case err := <-done:
		d.pkgMu.Unlock()
		t.Fatalf("discovery passed the package lifecycle lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	d.pkgMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not resume")
	}
}

func TestBuiltinEndpointPublishedAfterStartReturns(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	if !d.sup.Stop(d.SystemAppRunID(clockAppID)) {
		t.Fatal("failed to stop clock")
	}
	app, ok := d.systemApp(clockAppID)
	if !ok {
		t.Fatal("clock is not registered")
	}
	start := app.Start
	entered, release := make(chan struct{}), make(chan struct{})
	app.Start = func() error {
		if err := start(); err != nil {
			return err
		}
		close(entered)
		<-release
		return nil
	}
	released := false
	defer func() {
		if !released {
			close(release)
		}
		app.Start = start
	}()
	done := make(chan error, 1)
	go func() { _, err := d.startSystemApp(clockAppID); done <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("start hook was not entered")
	}
	if id, ready := d.bus.ReadyApp(clockAppID); ready {
		t.Fatalf("run %q became routable before startup completed", id)
	}
	runID := d.SystemAppRunID(clockAppID)
	run, ok := d.sup.Get(runID)
	if !ok || run.State != supervisor.Starting || !run.Virtual {
		t.Fatalf("startup identity = %+v, present=%v", run, ok)
	}
	if _, ready := d.sup.ReadyRun(clockAppID); ready {
		t.Fatal("supervisor reported READY before startup completed")
	}
	close(release)
	released = true
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("start did not finish")
	}
	if _, ready := d.bus.ReadyApp(clockAppID); !ready {
		t.Fatal("started clock has no routable endpoint")
	}
	if run, ok := d.sup.ReadyRun(clockAppID); !ok || run.RunID != runID {
		t.Fatalf("ready identity = %+v, present=%v, want %q", run, ok, runID)
	}
}

// Stop during startup wins over endpoint publication and cannot produce READY.
func TestBuiltinStopDuringStartup(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	if !d.sup.Stop(d.SystemAppRunID(clockAppID)) {
		t.Fatal("failed to stop clock")
	}
	app, _ := d.systemApp(clockAppID)
	start := app.Start
	entered, release := make(chan struct{}), make(chan struct{})
	app.Start = func() error {
		if err := start(); err != nil {
			return err
		}
		close(entered)
		<-release
		return nil
	}
	released := false
	defer func() {
		if !released {
			close(release)
		}
		app.Start = start
	}()
	started := make(chan error, 1)
	go func() { _, err := d.startSystemApp(clockAppID); started <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("start hook was not entered")
	}
	runID := d.SystemAppRunID(clockAppID)
	stopped := make(chan bool, 1)
	go func() { stopped <- d.sup.Stop(runID) }()
	waitFor(t, time.Second, "builtin stopping during startup", func() bool {
		run, ok := d.sup.Get(runID)
		return ok && run.State == supervisor.Stopping
	})
	close(release)
	released = true
	select {
	case err := <-started:
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("start during Stop = %v, want FailedPrecondition", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not finish")
	}
	select {
	case ok := <-stopped:
		if !ok {
			t.Fatal("stop refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not finish")
	}
	if _, ok := d.sup.ReadyRun(clockAppID); ok {
		t.Fatal("stopped run became ready")
	}
	if id, ok := d.bus.ReadyApp(clockAppID); ok {
		t.Fatalf("stopped endpoint %q remains registered", id)
	}
}

func TestBuiltinEndpointRegistrationFailureNeverReady(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	if !d.sup.Stop(d.SystemAppRunID(clockAppID)) {
		t.Fatal("failed to stop clock")
	}
	d.systemFailMu.Lock()
	if d.systemRestarting == nil {
		d.systemRestarting = map[string]bool{}
	}
	d.systemRestarting[clockAppID] = true
	d.systemFailMu.Unlock()
	app, _ := d.systemApp(clockAppID)
	handler := app.HandleCall
	app.HandleCall = nil
	defer func() { app.HandleCall = handler }()
	if _, err := d.startSystemApp(clockAppID); err == nil {
		t.Fatal("startup succeeded without an endpoint handler")
	}
	if _, ok := d.sup.ReadyRun(clockAppID); ok {
		t.Fatal("run became ready after endpoint registration failed")
	}
	if runs := d.sup.List(clockAppID); len(runs) != 0 {
		t.Fatalf("failed run remains registered: %+v", runs)
	}
}

// A rejected baseline stream must return from Start, retire the failed run,
// and allow a later start rather than reentering the lifecycle lock.
func TestBuiltinBaselineStartupFailureDoesNotDeadlock(t *testing.T) {
	for _, appID := range []string{clockAppID, ringAppID} {
		t.Run(appID, func(t *testing.T) {
			d := startEmptyDaemon(t, shortTempDir(t))
			waitFor(t, 5*time.Second, appID+" initial run", func() bool {
				_, ready := d.bus.ReadyApp(appID)
				return ready
			})
			if id := d.SystemAppRunID(appID); id != "" {
				if !d.sup.Stop(id) {
					t.Fatal("could not stop initial run")
				}
			}
			d.systemFailMu.Lock()
			if d.systemRestarting == nil {
				d.systemRestarting = map[string]bool{}
			}
			d.systemRestarting[appID] = true
			d.systemFailMu.Unlock()
			var resource *string
			if appID == clockAppID {
				resource = &d.builtins.clock.segmentID
			} else {
				resource = &d.builtins.ring.ringID
			}
			original := *resource
			*resource = "invalid.startup.resource"
			done := make(chan error, 1)
			go func() { _, err := d.startSystemApp(appID); done <- err }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("invalid baseline unexpectedly started")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("failed startup deadlocked")
			}
			if runs := d.sup.List(appID); len(runs) != 0 {
				t.Fatalf("failed run remains registered: %+v", runs)
			}
			if id, ready := d.bus.ReadyApp(appID); ready {
				t.Fatalf("failed run %q is routable", id)
			}
			*resource = original
			if _, err := d.startSystemApp(appID); err != nil {
				t.Fatalf("start after failure: %v", err)
			}
		})
	}
}

// A retry already waiting in backoff must not recreate a deselected provider
// after reconciliation has found no run to stop.
func TestBuiltinPendingRecoveryDoesNotUndoDeselection(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	if !d.sup.Stop(d.SystemAppRunID(ringAppID)) {
		t.Fatal("failed to stop ring")
	}
	d.systemFailMu.Lock()
	if d.systemFailures == nil {
		d.systemFailures = map[string]int{}
	}
	d.systemFailures[ringAppID] = 1 // The next retry waits one second.
	d.systemFailMu.Unlock()
	d.scheduleSystemRestart(ringAppID)
	if err := d.writeUserSettings([]string{"default_app_by_resource"}, func(v *settings.UserSettings) {
		v.DefaultAppByResource["light.ring.main"] = ""
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "ring deselection applied", func() bool {
		return d.router.Current("light.ring.main").SelectedAppID != ringAppID
	})
	time.Sleep(1500 * time.Millisecond)
	if runs := d.sup.List(ringAppID); len(runs) != 0 {
		t.Fatalf("deselected ring restarted: %+v", runs)
	}
	if id, ready := d.bus.ReadyApp(ringAppID); ready {
		t.Fatalf("deselected ring endpoint %q became routable", id)
	}
	assertNoPublicBuiltinRun(t, d, ringAppID)
	if err := d.writeUserSettings([]string{"default_app_by_resource"}, func(v *settings.UserSettings) {
		v.DefaultAppByResource["light.ring.main"] = ringAppID
	}); err != nil {
		t.Fatal(err)
	}
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
}

// Reconciliation can stop a recovery run while its Start is still in flight.
// Its unsuccessful completion is cancellation, not a new failure to retry.
func TestBuiltinRecoveryStoppedDuringStartupDoesNotRetry(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	if !d.sup.Stop(d.SystemAppRunID(ringAppID)) {
		t.Fatal("failed to stop ring")
	}
	app, _ := d.systemApp(ringAppID)
	start := app.Start
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	app.Start = func() error {
		err := start()
		once.Do(func() { close(entered) })
		<-release
		return err
	}
	released := false
	defer func() {
		if !released {
			close(release)
		}
		app.Start = start
	}()
	d.scheduleSystemRestart(ringAppID)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not enter Start")
	}
	runID := d.SystemAppRunID(ringAppID)
	if err := d.writeUserSettings([]string{"default_app_by_resource"}, func(v *settings.UserSettings) {
		v.DefaultAppByResource["light.ring.main"] = ""
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "recovery run stopping", func() bool {
		run, ok := d.sup.Get(runID)
		return ok && run.State == supervisor.Stopping
	})
	close(release)
	released = true
	waitFor(t, 3*time.Second, "recovery run stopped", func() bool {
		return len(d.sup.List(ringAppID)) == 0
	})
	time.Sleep(1500 * time.Millisecond)
	if runs := d.sup.List(ringAppID); len(runs) != 0 {
		t.Fatalf("deselected ring restarted after Stop: %+v", runs)
	}
	if id, ready := d.bus.ReadyApp(ringAppID); ready {
		t.Fatalf("deselected ring endpoint %q became routable", id)
	}
	assertNoPublicBuiltinRun(t, d, ringAppID)
	app.Start = start
	if err := d.writeUserSettings([]string{"default_app_by_resource"}, func(v *settings.UserSettings) {
		v.DefaultAppByResource["light.ring.main"] = ringAppID
	}); err != nil {
		t.Fatal(err)
	}
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
}

func TestBuiltinRecoveryStoppedWhileSelectedDoesNotRetry(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "display.segment.front", clockAppID)
	if !d.sup.Stop(d.SystemAppRunID(clockAppID)) {
		t.Fatal("failed to stop clock")
	}
	app, _ := d.systemApp(clockAppID)
	start := app.Start
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	app.Start = func() error {
		once.Do(func() { close(entered) })
		<-release
		return errors.New("startup failed after Stop")
	}
	released := false
	defer func() {
		if !released {
			close(release)
		}
		app.Start = start
	}()
	d.scheduleSystemRestart(clockAppID)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not enter Start")
	}
	runID := d.SystemAppRunID(clockAppID)
	stopped := make(chan bool, 1)
	go func() { stopped <- d.sup.Stop(runID) }()
	waitFor(t, time.Second, "selected recovery stopping", func() bool {
		run, ok := d.sup.Get(runID)
		return ok && run.State == supervisor.Stopping
	})
	close(release)
	released = true
	select {
	case ok := <-stopped:
		if !ok {
			t.Fatal("stop refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not complete")
	}
	time.Sleep(1500 * time.Millisecond)
	if runs := d.sup.List(clockAppID); len(runs) != 0 {
		t.Fatalf("stopped startup was retried: %+v", runs)
	}
	if id, ready := d.bus.ReadyApp(clockAppID); ready {
		t.Fatalf("stopped clock endpoint %q became routable", id)
	}
	assertNoPublicBuiltinRun(t, d, clockAppID)
}
