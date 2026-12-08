package audio

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// A supervised application may not receive microphone audio without both a
// visible presentation and an audible framework cue. Every denial happens
// before a capture exists, so no audio is ever published.
func TestApplicationCaptureRequiresVisibleAndAudibleIndication(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	dev := &fakeDevice{}
	newManager := func(opts Options) *Manager {
		return NewManager(context.Background(), clock, logs, dev, opts)
	}

	m := newManager(Options{})
	defer m.Close()
	if _, err := m.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", ""); err == nil || !strings.Contains(err.Error(), "visible and audible") {
		t.Fatalf("no indication policy error = %v", err)
	}

	invisible := newManager(Options{
		IndicationActive: func(string) bool { return false },
		IndicationCue:    func(string) error { return nil },
	})
	defer invisible.Close()
	if _, err := invisible.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", ""); err == nil || !strings.Contains(err.Error(), "visible") {
		t.Fatalf("invisible indication error = %v", err)
	}

	silent := newManager(Options{
		IndicationActive: func(string) bool { return true },
		IndicationCue:    func(string) error { return errCueUnavailable },
	})
	defer silent.Close()
	if _, err := silent.StartCapture("app", "run", RawCaptureEndpoint, backend.AudioFormat{}, 0, "", ""); err == nil || !strings.Contains(err.Error(), "not audible") {
		t.Fatalf("inaudible indication error = %v", err)
	}

	cued := 0
	ok := newManager(Options{
		IndicationActive: func(string) bool { return true },
		IndicationCue:    func(string) error { cued++; return nil },
	})
	defer ok.Close()
	capture, err := ok.StartCapture("app", "run", RawCaptureEndpoint, backend.AudioFormat{}, 0, "", "")
	if err != nil {
		t.Fatalf("indicated raw capture rejected: %v", err)
	}
	if cued != 1 {
		t.Fatalf("audible cue calls = %d, want 1", cued)
	}
	if !ok.StopCapture(capture.ID()) {
		t.Fatal("raw capture did not stop")
	}
}

type cueError string

func (e cueError) Error() string { return string(e) }

const errCueUnavailable = cueError("no cue")

// A freshly opened presentation is not physically visible until the output loop
// writes its first frame. Admission must wait for that bounded transition
// instead of rejecting a valid indication that is one output tick old.
func TestApplicationCaptureWaitsForIndicationToBecomeVisible(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()

	var visible atomic.Bool
	go func() {
		time.Sleep(25 * time.Millisecond)
		visible.Store(true)
	}()
	m := NewManager(context.Background(), clock, logs, &fakeDevice{}, Options{
		IndicationActive: func(string) bool { return visible.Load() },
		IndicationCue:    func(string) error { return nil },
		IndicationWaitMS: 1000,
	})
	defer m.Close()
	capture, err := m.StartCapture("app", "run", RawCaptureEndpoint, backend.AudioFormat{}, 0, "", "")
	if err != nil {
		t.Fatalf("capture rejected while the indication was becoming visible: %v", err)
	}
	if !m.StopCapture(capture.ID()) {
		t.Fatal("raw capture did not stop")
	}
}

type blockingMuteDevice struct {
	fakeDevice
	entered chan bool
	release chan struct{}
}

func (d *blockingMuteDevice) SetHardwareMute(muted bool) (bool, error) {
	d.entered <- muted
	<-d.release
	return false, nil
}

func TestMuteClosesAdmissionBeforeHardwareCompletes(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	dev := &blockingMuteDevice{entered: make(chan bool, 2), release: make(chan struct{}, 2)}
	m := NewManager(context.Background(), clock, logs, dev, Options{
		IndicationActive: func(string) bool { return true },
		IndicationCue:    func(string) error { return nil },
	})
	defer m.Close()
	capture, err := m.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	<-capture.Events() // Started
	done := make(chan struct{})
	go func() { m.SetMuted(true); close(done) }()
	if muted := <-dev.entered; !muted {
		t.Fatal("expected hardware mute")
	}
	if !m.Muted() {
		t.Fatal("admission remains open during hardware mute")
	}
	select {
	case ev := <-capture.Events():
		if ev.Notice == nil || ev.Notice.Code != "MICROPHONE_MUTED" {
			t.Fatalf("capture termination = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("capture not terminated before hardware mute")
	}
	if _, err := m.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", ""); err == nil {
		t.Fatal("capture admitted during hardware mute")
	}
	dev.release <- struct{}{}
	<-done

	done = make(chan struct{})
	go func() { m.SetMuted(false); close(done) }()
	if muted := <-dev.entered; muted {
		t.Fatal("expected hardware unmute")
	}
	if !m.Muted() {
		t.Fatal("admission reopened before hardware unmute completed")
	}
	dev.release <- struct{}{}
	<-done
	if m.Muted() {
		t.Fatal("admission did not reopen after hardware unmute")
	}
}

func TestCaptureAdmissionRejectsMuteCycleDuringCue(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	m := NewManager(context.Background(), clock, logs, &fakeDevice{}, Options{
		IndicationActive: func(string) bool { return true },
		IndicationCue: func(string) error {
			close(entered)
			<-release
			return nil
		},
	})
	defer m.Close()
	result := make(chan error, 1)
	go func() {
		_, err := m.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "activation", "")
		result <- err
	}()
	<-entered
	m.SetMuted(true)
	m.SetMuted(false)
	close(release)
	if err := <-result; err == nil {
		t.Fatal("capture was admitted after a mute cycle during its cue")
	}
}

func TestGuardedCaptureAdmissionRejectsRoleCycleDuringCue(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	var eligible atomic.Bool
	eligible.Store(true)
	var m *Manager
	m = NewManager(context.Background(), clock, logs, &fakeDevice{}, Options{
		DefaultAssistantEligible: func(string) bool { return eligible.Load() },
		IndicationActive:         func(string) bool { return true },
		IndicationCue: func(string) error {
			eligible.Store(false)
			m.RevokeDefaultAssistantCaptures("role changed to another assistant")
			eligible.Store(true)
			m.RevokeDefaultAssistantCaptures("role changed back")
			return nil
		},
	})
	defer m.Close()

	capture, err := m.StartDefaultAssistantCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0)
	if capture != nil || err == nil || !strings.Contains(err.Error(), "role changed during capture admission") {
		t.Fatalf("guarded capture after a role cycle during its cue: capture started = %t, error = %v", capture != nil, err)
	}
}

func TestBlockedUnmuteCannotOverrideNewMute(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	dev := &blockingMuteDevice{entered: make(chan bool, 1), release: make(chan struct{}, 1)}
	m := NewManager(context.Background(), clock, logs, dev, Options{})
	defer m.Close()
	m.BlockCapture()
	done := make(chan struct{})
	go func() { m.SetMuted(false); close(done) }()
	if muted := <-dev.entered; muted {
		t.Fatal("expected hardware unmute")
	}
	m.BlockCapture()
	dev.release <- struct{}{}
	<-done
	if !m.Muted() {
		t.Fatal("superseded hardware unmute reopened admission")
	}
	stale := m.MuteGeneration()
	m.BlockCapture()
	m.UnmuteAtGeneration(stale)
	if !m.Muted() {
		t.Fatal("stale unmute reopened admission")
	}
}

// A started capture stops delivering as soon as the visible indication or the
// master volume is lost, not only when the termination watchdog later fires.
func TestStartedCaptureWithholdsWhenIndicationOrVolumeDrops(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	source := &gatedSource{sizes: make(chan int), entered: make(chan struct{}, 1)}
	var visible atomic.Bool
	visible.Store(true)
	m := NewManager(context.Background(), clock, logs, &gatedDevice{source: source}, Options{
		StockVolumeCurve: true,
		IndicationActive: func(string) bool { return visible.Load() },
		IndicationCue:    func(string) error { return nil },
		WatchdogPollMS:   50,
		WatchdogGraceMS:  500,
	})
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetMasterVolume(0.001)
	if _, err := m.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", ""); err == nil {
		t.Fatal("capture admitted with positive position but zero applied gain")
	}
	m.SetMasterVolume(0.6)

	cap, err := m.StartCapture("app", "run", CaptureEndpoint, backend.AudioFormat{}, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if ev := <-cap.Events(); ev.Started == nil {
		t.Fatalf("first event = %+v, want Started", ev)
	}

	visible.Store(false)
	advanceCapture(t, source, 640)
	select {
	case ev := <-cap.Events():
		t.Fatalf("withheld chunk delivered while the indication was lost: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
	visible.Store(true)
	advanceCapture(t, source, 640)
	select {
	case ev := <-cap.Events():
		if ev.Chunk == nil || (!ev.Chunk.Discontinuity && ev.Chunk.DroppedFrames == 0) {
			t.Fatalf("resumed chunk did not report the withheld audio: %+v", ev.Chunk)
		}
	case <-time.After(time.Second):
		t.Fatal("capture did not resume after the indication returned")
	}

	m.SetMasterVolume(0.001) // positive position, but the Fat taper quantizes to silence
	advanceCapture(t, source, 640)
	select {
	case ev := <-cap.Events():
		t.Fatalf("chunk delivered at zero applied gain: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
	m.SetMasterVolume(0.6)
	advanceCapture(t, source, 640)
	select {
	case ev := <-cap.Events():
		if ev.Chunk == nil {
			t.Fatalf("resumed event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("capture did not resume after volume returned")
	}
	if !m.StopCapture(cap.ID()) {
		t.Fatal("capture did not stop")
	}
}
