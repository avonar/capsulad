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

func TestFatPartialContactObservation(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, ordinary := newFatManager(t, &mode, Handlers{})
	observed, err := m.SubscribeContacts("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer observed.Close()
	check := func(ids ...uint32) {
		t.Helper()
		select {
		case ev := <-observed.C:
			if ev.Report == nil || ev.Report.CoordinatesValid || len(ev.Report.Contacts) != len(ids) {
				t.Fatalf("snapshot: %+v, want IDs %v", ev, ids)
			}
			for _, id := range ids {
				found := false
				for _, c := range ev.Report.Contacts {
					found = found || (c.ID == id && c.Touching)
				}
				if !found { t.Fatalf("snapshot missing %d: %+v", id, ev.Report) }
			}
		case <-time.After(time.Second):
			t.Fatal("missing contact snapshot")
		}
	}
	check()
	send := func(id uint32, down bool) {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: id, X: .5, Y: .5, Touching: down}}}})
	}
	send(1, true)
	check(1)
	second, err := m.SubscribeContacts("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	initial := <-second.C
	if initial.Report == nil || len(initial.Report.Contacts) != 1 || initial.Report.Contacts[0].ID != 1 {
		t.Fatalf("new subscriber initial snapshot: %+v", initial)
	}
	select {
	case ev := <-observed.C:
		t.Fatalf("existing subscriber received duplicate initial snapshot: %+v", ev)
	default:
	}
	send(2, true)
	check(1, 2)
	send(1, false)
	check(2)
	send(2, false)
	// The second lift resolves a semantic double tap before its snapshot.
	for range 2 {
		select {
		case ev := <-observed.C:
			if ev.Key == nil || ev.Key.Key != "play_pause" { t.Fatalf("semantic event: %+v", ev) }
		case <-time.After(time.Second): t.Fatal("missing semantic edge")
		}
	}
	check()
	for range 2 {
		select {
		case ev := <-ordinary.C:
			if ev.Key == nil { t.Fatalf("ordinary subscriber received observation: %+v", ev) }
		case <-time.After(time.Second): t.Fatal("ordinary subscriber missed semantic edge")
		}
	}
}

func TestContactObserverRejectsUnsupportedCapture(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, _ := newFatManager(t, &mode, Handlers{})
	if _, err := m.SubscribeContacts("cap-1"); err != errContactObservationUnsupported {
		t.Fatalf("full capture observation error = %v", err)
	}
	mode.Store(int32(routing.TouchPartial))
	m.h.CoordinatePanel = false
	if _, err := m.SubscribeContacts("cap-1"); err != errContactObservationUnsupported {
		t.Fatalf("non-coordinate observation error = %v", err)
	}
}

func TestContactObserverDoesNotInheritPreviousOwner(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var owner atomic.Value
	owner.Store("old")
	state := func() (string, string, routing.TouchMode) {
		return owner.Load().(string), "app", routing.TouchPartial
	}
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true},
		state, Handlers{CoordinatePanel: true})
	defer m.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 9, Touching: true}}}})
	// Selection changes before its routing callback acquires panelExecMu.
	owner.Store("new")
	sub, err := m.SubscribeContacts("new")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	initial := <-sub.C
	if initial.Report == nil || len(initial.Report.Contacts) != 0 {
		t.Fatalf("new owner inherited old contact: %+v", initial)
	}
	m.OnRoutingChanged()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 9, Touching: false}}}})
	select {
	case ev := <-sub.C:
		t.Fatalf("old contact lift reached new owner: %+v", ev)
	default:
	}
}

func TestContactObserverDoesNotInheritPreviousMode(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, _ := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 4, Touching: true}}}})
	mode.Store(int32(routing.TouchPartial))
	sub, err := m.SubscribeContacts("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if ev := <-sub.C; ev.Report == nil || len(ev.Report.Contacts) != 0 {
		t.Fatalf("new mode inherited old contact: %+v", ev)
	}
}

func TestFatPartialCaptureReceivesTap(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var toggles atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{MediaToggle: func() { toggles.Add(1) }})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	for _, want := range []string{"center-down", "center-up", "tap"} {
		select {
		case ev := <-sub.C:
			if want == "tap" {
				if ev.Gesture == nil || ev.Gesture.ID != want {
					t.Fatalf("unexpected event: %+v", ev)
				}
			} else if ev.Key == nil || ev.Key.Key != "center" || ev.Key.Pressed != (want == "center-down") {
				t.Fatalf("unexpected event for %s: %+v", want, ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing %s", want)
		}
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

func TestFatPartialDoubleTapIsExclusive(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	for id := uint32(1); id <= 2; id++ {
		for _, touching := range []bool{true, false} {
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: id, X: 0.8, Y: 0.5, Touching: touching}}}})
		}
	}
	for _, pressed := range []bool{true, false} {
		select {
		case ev := <-sub.C:
			if ev.Key == nil || ev.Key.Key != "play_pause" || ev.Key.Pressed != pressed {
				t.Fatalf("unexpected double tap edge: %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("missing double tap edge")
		}
	}
	select {
	case ev := <-sub.C:
		t.Fatalf("double tap also produced %+v", ev)
	case <-time.After(fatDoubleTapGap + 50*time.Millisecond):
	}
}

func TestFatFullTouchdownClassificationAndRelease(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, sub := newFatManager(t, &mode, Handlers{CoordinateCenterRadius: 0.1})
	for _, tc := range []struct { x, y float32; key string }{
		{0.5, 0.5, "center"}, {0.5, 0.1, "up"}, {0.5, 0.9, "down"},
		{0.1, 0.5, "left"}, {0.9, 0.5, "right"}, {0.65, 0.5, "right"},
	} {
		for _, c := range []backend.Contact{{ID: 1, X: tc.x, Y: tc.y, Touching: true}, {ID: 1, X: 0.5, Y: 0.5}} {
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{c}}})
			raw, edge := <-sub.C, <-sub.C
			if raw.Report == nil || edge.Key == nil || edge.Key.Key != tc.key || edge.Key.Pressed != c.Touching {
				t.Fatalf("key %s: raw=%+v edge=%+v", tc.key, raw, edge)
			}
		}
	}
}

func TestFatCircleOnlyAdjustsVolume(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var up, down atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{
		VolumeUp: func() bool { up.Add(1); return true },
		VolumeDown: func() bool { down.Add(1); return true },
	})
	for _, c := range []backend.Contact{
		{ID: 1, X: 0.9, Y: 0.5, Touching: true},
		{ID: 1, X: 0.8, Y: 0.8, Touching: true},
		{ID: 1, X: 0.5, Y: 0.9, Touching: true},
		{ID: 1, X: 0.2, Y: 0.8, Touching: true},
		{ID: 1, X: 0.2, Y: 0.8},
	} {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{c}}})
	}
	if up.Load() == 0 || down.Load() != 0 {
		t.Fatalf("volume steps up=%d down=%d", up.Load(), down.Load())
	}
	select {
	case ev := <-sub.C:
		t.Fatalf("circle produced app event: %+v", ev)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestFatPartialSwipesAreExclusive(t *testing.T) {
	for _, tc := range []struct { x, y float32; want string }{
		{0.9, 0.5, "swipe_right"}, {0.1, 0.5, "swipe_left"},
		{0.5, 0.1, "swipe_up"}, {0.5, 0.9, "swipe_down"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			var mode atomic.Int32
			mode.Store(int32(routing.TouchPartial))
			m, sub := newFatManager(t, &mode, Handlers{})
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: tc.x, Y: tc.y}}}})
			select {
			case ev := <-sub.C:
				if ev.Gesture == nil || ev.Gesture.ID != tc.want {
					t.Fatalf("unexpected swipe: %+v", ev)
				}
			case <-time.After(time.Second):
				t.Fatal("missing swipe")
			}
			select {
			case ev := <-sub.C:
				t.Fatalf("swipe also produced %+v", ev)
			case <-time.After(20 * time.Millisecond):
			}
		})
	}
}

func TestFatCancellationWithoutReport(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{ContactsCancelled: true})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "cancelled" {
			t.Fatalf("unexpected cancellation: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing cancellation")
	}
}

func TestFatUncapturedTapUsesFrameworkPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name string
		dismiss, primary bool
		wantMedia, wantPrimary int32
	}{
		{"media", false, false, 1, 0},
		{"dismiss", true, false, 0, 0},
		{"primary", false, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mode, media, primary atomic.Int32
			mode.Store(int32(routing.TouchNone))
			m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
				DismissAlert: func() bool { return tc.dismiss },
				PrimaryActive: func() bool { return tc.primary },
				PrimaryGesture: func(kind string) bool { if kind == "tap" { primary.Add(1) }; return true },
				MediaToggle: func() { media.Add(1) },
			})
			for _, touching := range []bool{true, false} {
				m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.8, Y: 0.5, Touching: touching}}}})
			}
			if media.Load() != tc.wantMedia || primary.Load() != tc.wantPrimary {
				t.Fatalf("media=%d primary=%d", media.Load(), primary.Load())
			}
		})
	}
}

func newFatManagerWithoutSubscription(t *testing.T, mode *atomic.Int32, h Handlers) (*Manager, *ids.Clock) {
	t.Helper()
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	h.CoordinatePanel = true
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, func() (string, string, routing.TouchMode) {
		return "", "", routing.TouchMode(mode.Load())
	}, h)
	t.Cleanup(m.Close)
	return m, clock
}

func TestFatOffCenterStraightSwipeDoesNotChangeVolume(t *testing.T) {
	var mode, volume atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{
		VolumeUp: func() bool { volume.Add(1); return true },
		VolumeDown: func() bool { volume.Add(1); return true },
	})
	for _, x := range []float32{0.1, 0.3, 0.5, 0.7, 0.9} {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: x, Y: 0.68, Touching: true}}}})
	}
	if volume.Load() != 0 {
		t.Fatalf("straight swipe changed volume before lift: %d", volume.Load())
	}
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.9, Y: 0.68}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "swipe_right" { t.Fatalf("unexpected event: %+v", ev) }
	case <-time.After(time.Second):
		t.Fatal("missing swipe")
	}
	if volume.Load() != 0 { t.Fatalf("straight swipe changed volume: %d", volume.Load()) }
}

func TestFatFullCancellationEndsRawAndKey(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, sub := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	<-sub.C
	press := <-sub.C
	if press.Key == nil || press.Key.Key != "center" || !press.Key.Pressed { t.Fatalf("unexpected press: %+v", press) }
	m.Handle(backend.InputEvent{ContactsCancelled: true, Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
	cancelled, raw, release := <-sub.C, <-sub.C, <-sub.C
	if cancelled.Gesture == nil || cancelled.Gesture.ID != "cancelled" || cancelled.Gesture.Phase != "cancelled" {
		t.Fatalf("missing cancellation before contact ends: %+v", cancelled)
	}
	if raw.Report == nil || len(raw.Report.Contacts) != 1 || raw.Report.Contacts[0].Touching {
		t.Fatalf("missing raw contact end: %+v", raw)
	}
	if release.Key == nil || release.Key.Key != "center" || release.Key.Pressed {
		t.Fatalf("missing matching release: %+v", release)
	}
}

func TestFatSwipeBreaksDoubleTap(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	send := func(id uint32, x, y float32, down bool) {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: id, X: x, Y: y, Touching: down}}}})
	}
	send(1, 0.5, 0.5, true); send(1, 0.5, 0.5, false)
	send(2, 0.5, 0.5, true); send(2, 0.9, 0.5, false)
	send(3, 0.5, 0.5, true); send(3, 0.5, 0.5, false)
	for _, want := range []string{"center-down", "center-up", "tap", "swipe_right", "center-down", "center-up", "tap"} {
		select {
		case ev := <-sub.C:
			if want == "center-down" || want == "center-up" {
				if ev.Key == nil || ev.Key.Key != "center" || ev.Key.Pressed != (want == "center-down") { t.Fatalf("want %s: %+v", want, ev) }
			} else if ev.Gesture == nil || ev.Gesture.ID != want { t.Fatalf("want %s: %+v", want, ev) }
		case <-time.After(time.Second):
			t.Fatalf("missing %s", want)
		}
	}
}
