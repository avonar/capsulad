package daemon

import (
	"testing"
)

func TestFatPhysicalMicPreferencePreservation(t *testing.T) {
	d, cancel, _ := newTestDaemon(t)
	defer cancel()

	// Boot/unknown state fails closed.
	d.physicalMicMu.Lock()
	d.physicalMicKnown = false
	d.physicalMicMuted = true
	d.physicalMicMu.Unlock()
	if !d.effectiveMicMuted() {
		t.Fatal("unknown physical state must fail closed (muted)")
	}

	// Physical fail-closed must not overwrite the software preference.
	if err := d.applyMicrophoneMute(false); err != nil {
		t.Fatal(err)
	}
	if d.user.Get().Values.MicrophoneMuted {
		t.Fatal("software preference was overwritten")
	}
	if !d.effectiveMicMuted() {
		t.Fatal("effective mute lost physical fail-closed")
	}

	// Live enable persists preference while staying muted.
	if err := d.applyMicrophoneMute(true); err != nil {
		t.Fatal(err)
	}
	if !d.user.Get().Values.MicrophoneMuted {
		t.Fatal("software preference not persisted")
	}
	if !d.effectiveMicMuted() {
		t.Fatal("effective mute dropped")
	}

	// Physical switch events remain fail-closed (polarity unverified).
	d.handlePhysicalMicSwitch(0)
	if !d.user.Get().Values.MicrophoneMuted {
		t.Fatal("software preference lost on physical change")
	}
	if !d.effectiveMicMuted() {
		t.Fatal("fail-closed physical mute did not keep effective muted")
	}
}