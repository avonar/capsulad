package input

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/routing"
)

func newFatManager(t *testing.T, mode *atomic.Int32, h Handlers) (*Manager, *Subscription) {
	t.Helper()
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	state := func() (string, string, routing.TouchMode) {
		return "cap-1", "app.game", routing.TouchMode(mode.Load())
	}
	h.CoordinatePanel = true
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{PartialGestures: true, FullRaw: true, Coordinates: true}, state, h)
	t.Cleanup(func() { m.Close() })
	sub, err := m.Subscribe("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	return m, sub
}

func TestFatPartialCaptureReceivesTap(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var toggles atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{MediaToggle: func() { toggles.Add(1) }})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "tap" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("partial capture did not receive tap")
	}
	if toggles.Load() != 0 {
		t.Fatalf("framework media toggled during partial capture: %d", toggles.Load())
	}
}

func TestFatPartialCaptureReceivesSwipe(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.1, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.9, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "swipe_right" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("partial capture did not receive swipe")
	}
}

func TestFatPartialCaptureReceivesHold(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	start := m.clock.NowNS()
	m.Handle(backend.InputEvent{MonotonicNS: start, Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	end := start + uint64(800*time.Millisecond)
	m.Handle(backend.InputEvent{MonotonicNS: end, Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "hold" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("partial capture did not receive hold")
	}
}

func TestFatFrameworkTapConsumedReleaseNoMedia(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	state := func() (string, string, routing.TouchMode) { return "cap-1", "app.game", routing.TouchMode(mode.Load()) }
	var toggles atomic.Int32
	var dismissed atomic.Bool
	dismissed.Store(true)
	h := Handlers{DismissAlert: func() bool { return dismissed.Load() }, MediaToggle: func() { toggles.Add(1) }, CoordinatePanel: true}
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, state, h)
	defer m.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	time.Sleep(50 * time.Millisecond)
	if toggles.Load() != 0 {
		t.Fatalf("media toggled after consumed release: %d", toggles.Load())
	}
}

func TestFatOptInFlagRequired(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	state := func() (string, string, routing.TouchMode) { return "cap-1", "app.game", routing.TouchMode(mode.Load()) }
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, state, Handlers{CoordinatePanel: false})
	defer m.Close()
	sub, err := m.Subscribe("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		t.Fatalf("event delivered without opt-in: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestFatOwnerChangeCancelsContact(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	state := func() (string, string, routing.TouchMode) { return "cap-1", "app.game", routing.TouchMode(mode.Load()) }
	h := Handlers{CoordinatePanel: true}
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, state, h)
	defer m.Close()
	sub, err := m.Subscribe("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	// simulate owner change
	mode.Store(int32(routing.TouchNone))
	m.OnRoutingChanged()
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "cancelled" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("contact not cancelled on owner change")
	}
	// stale release must not deliver another gesture
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		t.Fatalf("stale release leaked: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}
