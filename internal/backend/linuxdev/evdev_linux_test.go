//go:build linux

package linuxdev

import (
	"encoding/binary"
	"testing"
	"time"

	"capsulad/internal/backend"
)

// The backend must carry the kernel event's real age, not the read time. This
// is the piece the input manager anchors to its own clock so a late dispatch
// preserves inter-contact gaps and hold deadlines.
func TestDecodeCarriesKernelEventAge(t *testing.T) {
	event := time.Now().Add(-95 * time.Millisecond)
	nanos := event.UnixNano()

	buf := make([]byte, 24)
	binary.LittleEndian.PutUint64(buf[0:8], uint64(nanos/1e9))
	binary.LittleEndian.PutUint64(buf[8:16], uint64((nanos%1e9)/1e3))
	binary.LittleEndian.PutUint16(buf[16:18], evKey)
	binary.LittleEndian.PutUint16(buf[18:20], KeyVolumeUp)
	binary.LittleEndian.PutUint32(buf[20:24], 1)

	d := &evdevDevice{} // CLOCK_REALTIME: the driver default without EVIOCSCLOCKID
	frame := d.decode(buf, 24)
	if frame.typ != evKey || frame.code != KeyVolumeUp || frame.value != 1 {
		t.Fatalf("frame = %+v", frame)
	}
	if frame.ageNS < uint64(90*time.Millisecond) || frame.ageNS > uint64(150*time.Millisecond) {
		t.Fatalf("kernel age = %v, want about 95 ms", time.Duration(frame.ageNS))
	}
}

// A 32-bit input_event has the same tail at a different offset. A zeroed or
// future timestamp is unusable and must fall back to read time.
func TestDecodeLayoutAndUnusableTimestamps(t *testing.T) {
	buf := make([]byte, 16)
	binary.LittleEndian.PutUint16(buf[8:10], evKey)
	binary.LittleEndian.PutUint16(buf[10:12], KeyVolumeDown)
	binary.LittleEndian.PutUint32(buf[12:16], 0)
	d := &evdevDevice{}
	frame := d.decode(buf, 16)
	if frame.typ != evKey || frame.code != KeyVolumeDown || frame.value != 0 {
		t.Fatalf("32-bit frame = %+v", frame)
	}
	if frame.ageNS != 0 {
		t.Fatalf("zeroed 32-bit timestamp produced age %v", time.Duration(frame.ageNS))
	}

	future := time.Now().Add(time.Minute).UnixNano()
	big := make([]byte, 24)
	binary.LittleEndian.PutUint64(big[0:8], uint64(future/1e9))
	binary.LittleEndian.PutUint64(big[8:16], uint64((future%1e9)/1e3))
	binary.LittleEndian.PutUint16(big[16:18], evKey)
	binary.LittleEndian.PutUint16(big[18:20], KeyVolumeUp)
	binary.LittleEndian.PutUint32(big[20:24], 1)
	if frame := d.decode(big, 24); frame.ageNS != 0 {
		t.Fatalf("future timestamp produced age %v", time.Duration(frame.ageNS))
	}

	old := time.Now().Add(-time.Hour).UnixNano()
	stale := make([]byte, 24)
	binary.LittleEndian.PutUint64(stale[0:8], uint64(old/1e9))
	binary.LittleEndian.PutUint64(stale[8:16], uint64((old%1e9)/1e3))
	binary.LittleEndian.PutUint16(stale[16:18], evKey)
	binary.LittleEndian.PutUint16(stale[18:20], KeyVolumeUp)
	binary.LittleEndian.PutUint32(stale[20:24], 1)
	if frame := d.decode(stale, 24); frame.ageNS != 0 {
		t.Fatalf("implausibly old timestamp produced age %v", time.Duration(frame.ageNS))
	}
}

func TestMTMultiFingerRelease(t *testing.T) {
	d := &evdevDevice{hasAbs: true, hasMT: true, maxSlots: 2, slots: make([]mtSlotState, 2)}
	for i := range d.slots {
		d.slots[i].tracking = -1
	}
	d.x = axis{min: 0, max: 100}
	d.y = axis{min: 0, max: 100}
	// slot 0 down
	d.slot = 0
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTSlot, value: 0}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTTracking, value: 1}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTPosX, value: 10}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTPosY, value: 20}, func(backend.InputEvent) {})
	// slot 1 down
	d.slot = 1
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTSlot, value: 1}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTTracking, value: 2}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTPosX, value: 30}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTPosY, value: 40}, func(backend.InputEvent) {})
	var got []backend.Contact
	d.handleFrame(evdevFrame{typ: evSyn, code: synReport}, func(e backend.InputEvent) {
		if e.Report != nil {
			got = e.Report.Contacts
		}
	})
	if len(got) != 2 {
		t.Fatalf("contacts=%d, want 2", len(got))
	}
	// release slot 0
	d.slot = 0
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTSlot, value: 0}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTTracking, value: -1}, func(backend.InputEvent) {})
	var got2 []backend.Contact
	d.handleFrame(evdevFrame{typ: evSyn, code: synReport}, func(e backend.InputEvent) {
		if e.Report != nil {
			got2 = e.Report.Contacts
		}
	})
	// The release SYN reports both the released slot and the still-active slot.
	if len(got2) != 2 {
		t.Fatalf("release SYN contacts=%d, want 2", len(got2))
	}
	var released, active bool
	var releasedCoord bool
	for _, c := range got2 {
		if c.ID == 0 && !c.Touching {
			released = true
			if c.X == 0.1 && c.Y == 0.2 {
				releasedCoord = true
			}
		}
		if c.ID == 1 && c.Touching {
			active = true
		}
	}
	if !released || !active {
		t.Fatalf("release SYN missing released/active contact: %+v", got2)
	}
	if !releasedCoord {
		t.Fatalf("released contact lost coordinates: %+v", got2)
	}
	// A following SYN must not repeat the released slot.
	var got3 []backend.Contact
	d.handleFrame(evdevFrame{typ: evSyn, code: synReport}, func(e backend.InputEvent) {
		if e.Report != nil {
			got3 = e.Report.Contacts
		}
	})
	if len(got3) != 1 || got3[0].ID != 1 || !got3[0].Touching {
		t.Fatalf("follow-up SYN contacts=%+v, want only active slot 1", got3)
	}
}

func TestMTDroppedResync(t *testing.T) {
	d := &evdevDevice{hasAbs: true, hasMT: true, maxSlots: 1, slots: make([]mtSlotState, 1), hasSwitch: true, switchKnown: true, switchState: 1, fd: -1}
	d.x = axis{min: 0, max: 100}
	d.y = axis{min: 0, max: 100}
	d.slots[0].tracking = 1
	d.slots[0].x = 0.5
	d.slots[0].y = 0.5
	d.slots[0].touching = true
	// dropped frame should clear slots and attempt switch re-read; on ioctl
	// failure it must emit an explicit unknown-state sentinel.
	gotUnknown := false
	gotCancelled := false
	d.handleFrame(evdevFrame{typ: evSyn, code: synDropped}, func(e backend.InputEvent) {
		if e.Switch != nil && e.Switch.Value == -1 {
			gotUnknown = true
		}
		if e.ContactsCancelled {
			gotCancelled = true
		}
	})
	if !d.dropped {
		t.Fatal("dropped not set")
	}
	if !gotUnknown {
		t.Fatal("unknown switch sentinel not emitted")
	}
	if !gotCancelled {
		t.Fatal("ContactsCancelled not set on overflow")
	}
	if d.switchKnown {
		t.Fatal("switchKnown should be false after failed re-read")
	}
	// queued EV_SW after drop must be ignored
	swCalled := false
	d.handleFrame(evdevFrame{typ: evSw, code: swMicInsert, value: 0}, func(e backend.InputEvent) {
		if e.Switch != nil {
			swCalled = true
		}
	})
	if swCalled {
		t.Fatal("queued EV_SW emitted after drop, want ignored")
	}
	// next syn report skipped
	reportCalled := false
	d.handleFrame(evdevFrame{typ: evSyn, code: synReport}, func(e backend.InputEvent) {
		if e.Report != nil {
			reportCalled = true
		}
	})
	if reportCalled {
		t.Fatal("report emitted after dropped, want skip")
	}
	if d.dropped {
		t.Fatal("dropped not cleared")
	}
	// subsequent tracking usable
	d.slot = 0
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTSlot, value: 0}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTTracking, value: 2}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTPosX, value: 25}, func(backend.InputEvent) {})
	d.handleFrame(evdevFrame{typ: evAbs, code: absMTPosY, value: 35}, func(backend.InputEvent) {})
	var got2 []backend.Contact
	d.handleFrame(evdevFrame{typ: evSyn, code: synReport}, func(e backend.InputEvent) {
		if e.Report != nil {
			got2 = e.Report.Contacts
		}
	})
	if len(got2) != 1 || got2[0].ID != 0 || !got2[0].Touching {
		t.Fatalf("subsequent tracking not usable: %+v", got2)
	}
	if got2[0].X != 0.25 || got2[0].Y != 0.35 {
		t.Fatalf("subsequent coords wrong: %+v", got2)
	}
}

func TestSwitchReconcilesQueuedEdges(t *testing.T) {
	current, readable := 0, true // physically muted, despite an earlier unmute
	d := &evdevDevice{
		hasSwitch: true, switchKnown: true, switchState: 1,
		switchReader: func(int, int) (int, bool) { return current, readable },
	}
	var values []int
	emit := func(e backend.InputEvent) {
		if e.Switch != nil {
			values = append(values, e.Switch.Value)
		}
	}
	// Startup must sample the current state, not the cached open-time state.
	d.emitSwitchState(emit)
	// A queued old unmute cannot override the current physical mute.
	d.handleFrame(evdevFrame{typ: evSw, code: swMicInsert, value: 1}, emit)
	// A failed current-state read is unknown, never a queued unmute.
	readable = false
	d.handleFrame(evdevFrame{typ: evSw, code: swMicInsert, value: 1}, emit)
	// Once the current physical state is unmuted it may be reported.
	current, readable = 1, true
	d.handleFrame(evdevFrame{typ: evSw, code: swMicInsert, value: 0}, emit)
	want := []int{0, 0, -1, 1}
	if len(values) != len(want) {
		t.Fatalf("switch values = %v, want %v", values, want)
	}
	for i := range want {
		if values[i] != want[i] {
			t.Fatalf("switch values = %v, want %v", values, want)
		}
	}
}

func TestTouchOrientation(t *testing.T) {
	for _, multi := range []bool{false, true} {
		for _, rotate := range []bool{false, true} {
			name := "single"
			if multi {
				name = "multitouch"
			}
			if rotate {
				name += "/rotated"
			} else {
				name += "/identity"
			}
			t.Run(name, func(t *testing.T) {
				d := &evdevDevice{hasAbs: true, hasMT: multi, rotateTouch: rotate, maxSlots: 1,
					x: axis{min: 0, max: 100}, y: axis{min: 0, max: 100}}
				if multi {
					d.slots = []mtSlotState{{tracking: -1}}
				}
				var events []backend.InputEvent
				emit := func(e backend.InputEvent) { events = append(events, e) }
				frame := func(typ, code uint16, value int32) {
					d.handleFrame(evdevFrame{typ: typ, code: code, value: value}, emit)
				}
				press := func() {
					if multi {
						frame(evAbs, absMTTracking, 42)
						frame(evAbs, absMTPosX, 25)
						frame(evAbs, absMTPosY, 50)
					} else {
						frame(evKey, btnTouch, 1)
						frame(evAbs, absX, 25)
						frame(evAbs, absY, 50)
					}
					frame(evSyn, synReport, 0)
				}
				check := func(touching, cancelled bool) {
					t.Helper()
					if len(events) != 1 || events[0].Report == nil || len(events[0].Report.Contacts) != 1 {
						t.Fatalf("events = %+v", events)
					}
					c := events[0].Report.Contacts[0]
					x, y := float32(0.25), float32(0.5)
					if rotate {
						x, y = 0.5, 0.75
					}
					if c.ID != 0 || c.Touching != touching || c.X != x || c.Y != y || events[0].ContactsCancelled != cancelled {
						t.Fatalf("contact = %+v, cancelled = %v; want id 0, touching %v, (%v,%v), cancelled %v",
							c, events[0].ContactsCancelled, touching, x, y, cancelled)
					}
					events = nil
				}
				press()
				check(true, false)
				if multi {
					frame(evAbs, absMTTracking, -1)
				} else {
					frame(evKey, btnTouch, 0)
				}
				frame(evSyn, synReport, 0)
				check(false, false)
				press()
				check(true, false)
				frame(evSyn, synDropped, 0)
				check(false, true)
			})
		}
	}
}
