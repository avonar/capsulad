package bluetooth

import (
	"context"
	"testing"

	"github.com/godbus/dbus/v5"
)

const resumeDevice = dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")

func resumeTransport(state string) map[string]map[string]dbus.Variant {
	return obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant(state), "Device": dbus.MakeVariant(resumeDevice),
	})
}

// The reported card failure: the sink recorded fd0, the source reconfigured,
// fd0 left the tree and fd1 carries the resumed stream, while MediaPlayer1
// says playing. A recorded path that is gone is not ownership, so the sink's
// (absent) receipts must not report the source paused; the status decides.
// The same holds for a recorded transport the source suspended (idle: BlueZ
// dropped the owner) or restarted (pending: waiting for a new Acquire).
func TestReceiptEvidenceNeedsThePresentActiveOwnedTransport(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	fd0, fd1 := resumeDevice+"/fd0", resumeDevice+"/fd1"
	player := resumeDevice + "/player0"
	silent := func(string) bool { return false }

	for _, tc := range []struct {
		name  string
		objs  func() map[dbus.ObjectPath]map[string]map[string]dbus.Variant
		owned bool
	}{
		{"recorded transport removed, replacement pending", func() map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
			objs := playerObjects(true)
			objs[fd1] = resumeTransport("pending")
			return objs
		}, false},
		{"recorded transport removed, replacement active", func() map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
			objs := playerObjects(true)
			objs[fd1] = resumeTransport("active")
			return objs
		}, false},
		{"recorded transport suspended", func() map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
			objs := playerObjects(true)
			objs[fd0] = resumeTransport("idle")
			return objs
		}, false},
		{"recorded transport restarted", func() map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
			objs := playerObjects(true)
			objs[fd0] = resumeTransport("pending")
			return objs
		}, false},
		{"recorded transport streaming", func() map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
			objs := playerObjects(true)
			objs[fd0] = resumeTransport("active")
			return objs
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &BlueZ{}
			b.transport = fd0
			b.SetAudioStreamProbe(silent)
			objs := tc.objs()
			if got := b.ownsA2DPTransportFor(objs, addr); got != tc.owned {
				t.Fatalf("ownsA2DPTransportFor = %v, want %v", got, tc.owned)
			}
			playing, evidence := b.playingFor(objs, objs[player]["org.bluez.MediaPlayer1"], addr)
			if tc.owned {
				// Owned and active but silent: receipts say paused, which is
				// the established behaviour after our own Pause.
				if playing || evidence != EvidenceReceipt {
					t.Fatalf("owned silent transport = %v/%s, want paused from receipts", playing, evidence)
				}
				return
			}
			if !playing || evidence != EvidenceStatus {
				t.Fatalf("playingFor = %v/%s, want playing from the source status", playing, evidence)
			}
		})
	}
}

// The transport transition is published in both directions: a suspend (no
// usable transport) is an event with an empty path, a replacement carries the
// new path, and an unchanged observation publishes nothing. The transport this
// sink owns wins while usable, so a second pending transport does not
// displace it; otherwise the lowest path wins regardless of map order.
func TestTransportTransitionPublishesSuspendAndReplacement(t *testing.T) {
	b := &BlueZ{}
	media := MediaState{Present: true, DeviceAddress: "AA:BB:CC:DD:EE:FF"}
	fd0, fd1 := resumeDevice+"/fd0", resumeDevice+"/fd1"
	tree := func(transports map[dbus.ObjectPath]string) map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
		objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{}
		for path, state := range transports {
			objs[path] = resumeTransport(state)
		}
		return objs
	}
	step := func(transports map[dbus.ObjectPath]string, wantEvent bool, wantPath dbus.ObjectPath, wantState string) {
		t.Helper()
		ev, ok := b.transportTransitionLocked(tree(transports), media)
		if ok != wantEvent {
			t.Fatalf("%v: event published = %v, want %v", transports, ok, wantEvent)
		}
		if !ok {
			return
		}
		if ev.Kind != EventTransport || ev.TransportPath != string(wantPath) || ev.TransportState != wantState {
			t.Fatalf("%v: event = %+v, want %s %q", transports, ev, wantPath, wantState)
		}
		if ev.DeviceAddress != media.DeviceAddress {
			t.Fatalf("event address = %q", ev.DeviceAddress)
		}
		if path, state := b.UsableA2DPTransport(); path != string(wantPath) || state != wantState {
			t.Fatalf("UsableA2DPTransport = %s %q, want %s %q", path, state, wantPath, wantState)
		}
	}
	step(map[dbus.ObjectPath]string{fd0: "idle"}, false, "", "")
	step(map[dbus.ObjectPath]string{fd0: "pending"}, true, fd0, "pending")
	b.transport = fd0 // acquired
	step(map[dbus.ObjectPath]string{fd0: "active"}, true, fd0, "active")
	step(map[dbus.ObjectPath]string{fd0: "active"}, false, "", "")
	// A second source's pending transport does not displace the owned one.
	step(map[dbus.ObjectPath]string{fd0: "active", resumeDevice + "/fa": "pending"}, false, "", "")
	// Suspend: no usable transport is itself a transition.
	step(map[dbus.ObjectPath]string{fd0: "idle"}, true, "", "")
	// Reconfigured: fd0 gone, fd1 pending.
	step(map[dbus.ObjectPath]string{fd1: "pending"}, true, fd1, "pending")
	// Gone entirely (disconnect): withdrawn again.
	step(map[dbus.ObjectPath]string{}, true, "", "")
}

// A late release from a superseded handle must not reach BlueZ: BlueZ keys
// ownership by D-Bus sender, so a Release after a re-Acquire of the same
// object would end the newer stream. The BlueZ connection is nil here, so any
// D-Bus call would panic.
func TestReleaseA2DPIgnoresASupersededHandle(t *testing.T) {
	fd0 := resumeDevice + "/fd0"
	old := &A2DPTransport{Path: string(fd0)}
	newer := &A2DPTransport{Path: string(fd0)}
	b := &BlueZ{}
	b.owners = map[dbus.ObjectPath]*A2DPTransport{fd0: newer}
	b.transport = fd0
	if err := b.ReleaseA2DP(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if b.owners[fd0] != newer || b.transport != fd0 {
		t.Fatal("a superseded handle's release dropped the newer ownership record")
	}
	if err := b.ReleaseA2DP(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}
