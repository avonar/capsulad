package daemon

import (
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/backend/profile"
	"capsulad/internal/settings"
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

	// A physical unmute cannot override the software preference.
	d.handlePhysicalMicSwitch(1)
	if !d.user.Get().Values.MicrophoneMuted || !d.audio.Muted() {
		t.Fatal("physical unmute lost the software mute")
	}
	if err := d.applyMicrophoneMute(false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw   int
		muted bool
	}{
		{0, true}, {1, false}, {-1, true}, {1, false},
		{2, true}, {-2, true}, {1, false},
	} {
		d.handlePhysicalMicSwitch(tc.raw)
		waitFor(t, 3*time.Second, "physical mute transition", func() bool {
			_, wakeMuted, _, _ := d.wake.State()
			return d.effectiveMicMuted() == tc.muted && d.audio.Muted() == tc.muted && wakeMuted == tc.muted
		})
		if d.user.Get().Values.MicrophoneMuted {
			t.Fatalf("raw %d changed software preference", tc.raw)
		}
	}
}

func TestPhysicalSwitchRemainsResponsiveWhileReconciliationBlocked(t *testing.T) {
	d, cancel, _ := newTestDaemon(t)
	defer cancel()
	d.handlePhysicalMicSwitch(0)
	d.micMuteApplyMu.Lock()
	done := make(chan struct{})
	go func() {
		d.handlePhysicalMicSwitch(1)
		d.handlePhysicalMicSwitch(0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		d.micMuteApplyMu.Unlock()
		t.Fatal("switch reader blocked behind hardware reconciliation")
	}
	_, wakeMuted, _, _ := d.wake.State()
	if !d.audio.Muted() || !wakeMuted {
		d.micMuteApplyMu.Unlock()
		t.Fatal("mute edge did not immediately close admission and wakeword")
	}
	d.micMuteApplyMu.Unlock()
	waitFor(t, 3*time.Second, "coalesced physical mute", func() bool {
		_, wakeMuted, _, _ := d.wake.State()
		return d.effectiveMicMuted() && d.audio.Muted() && wakeMuted
	})
}

func TestPhysicalMuteIndicator(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	if err := d.writeUserSettings([]string{"muted_microphone_indicator"}, func(v *settings.UserSettings) {
		v.MutedIndicator = settings.MutedUntilUnmute
	}); err != nil {
		t.Fatal(err)
	}
	d.handlePhysicalMicSwitch(1)
	d.handlePhysicalMicSwitch(0)
	waitFor(t, 3*time.Second, "physical mute indicator", func() bool {
		d.indicatorMu.Lock()
		defer d.indicatorMu.Unlock()
		return d.micCaptureID != ""
	})
	d.handlePhysicalMicSwitch(1)
	waitFor(t, 3*time.Second, "physical unmute releases indicator", func() bool {
		d.indicatorMu.Lock()
		defer d.indicatorMu.Unlock()
		return d.micCaptureID == ""
	})
}

// The physical switch and software preference share one effective state.
// The ring capture uses the Fat geometry, and releases directly to the
// baseline on unmute rather than leaving a fading privacy indication.
func TestFatMuteRingFrames(t *testing.T) {
	d, cancel, _ := newTestDaemonPrepared(t, func(d *Daemon) {
		p := profile.RK3308FatStock
		d.cfg.Profile = &p
	})
	defer cancel()
	if err := d.writeUserSettings([]string{"muted_microphone_indicator"}, func(v *settings.UserSettings) {
		v.MutedIndicator = settings.MutedUntilUnmute
	}); err != nil {
		t.Fatal(err)
	}
	d.handlePhysicalMicSwitch(1)
	waitFor(t, 3*time.Second, "physical unmute", func() bool {
		d.micMuteApplyMu.Lock()
		defer d.micMuteApplyMu.Unlock()
		return d.micStateInitialized && d.micPhysicalResolved && !d.lastMuted && !d.audio.Muted()
	})
	d.handlePhysicalMicSwitch(0)
	sim := d.dev.(*backend.Simulator)
	waitFor(t, 3*time.Second, "four red mute pixels submitted", func() bool {
		frame := sim.RingSnapshot()
		if len(frame.Pixels) != 12 {
			return false
		}
		for i, px := range frame.Pixels {
			if i >= 4 && i <= 7 {
				if px != (backend.RGB{R: 255}) {
					return false
				}
			} else if px != (backend.RGB{}) {
				return false
			}
		}
		return true
	})
	d.indicatorMu.Lock()
	fade := d.micParams["fade_in"]
	d.indicatorMu.Unlock()
	if fade != float64(0) {
		t.Fatalf("Fat mute fade-in = %v, want zero", fade)
	}
	d.handlePhysicalMicSwitch(1)
	waitFor(t, 3*time.Second, "mute capture released", func() bool {
		d.indicatorMu.Lock()
		defer d.indicatorMu.Unlock()
		return d.micCaptureID == ""
	})
}