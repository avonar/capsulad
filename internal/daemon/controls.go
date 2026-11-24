package daemon

import (
	"fmt"
	"math"

	"capsulad/internal/settings"
)

// Canonical system control paths.
//
// App-facing RPCs, the physical volume/microphone keys and Bluetooth volume
// synchronization all mutate the same durable setting through these methods and
// then let the settings watcher drive the backend. Keeping one writer prevents
// a key press, an app call and an AVRCP event from racing into divergent
// hardware states or bypassing the muted-indicator policy.

// applyMasterVolume persists one validated master-volume level and applies it
// to the local mixer immediately. The settings watcher also applies it, making
// the call idempotent. volumeMu orders every canonical caller (physical keys,
// Bluetooth adoption, the Web UI's audio control and the AirPlay 2 receiver), so
// two identical requests cannot race into divergent durable or live states.
func (d *Daemon) applyMasterVolume(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
		return fmt.Errorf("volume must be a finite value in [0,1]")
	}
	d.volumeMu.Lock()
	defer d.volumeMu.Unlock()
	return d.applyMasterVolumeLocked(v)
}

// applyMasterVolumeLocked is the durable-write boundary. The caller holds
// volumeMu from the mutation through the live apply, and v is already validated
// as a finite [0,1] level. check runs under the settings store lock immediately
// before the commit, so a queued request cannot persist after its context or
// AirPlay run identity went away while it waited for an independent settings
// writer.
func (d *Daemon) applyMasterVolumeLocked(v float64) error {
	return d.applyMasterVolumeCheckedLocked(v, nil)
}

func (d *Daemon) applyMasterVolumeCheckedLocked(v float64, check func() error) error {
	if _, err := d.user.SetMasterVolume(v, check); err != nil {
		return err
	}
	d.applyLiveMasterVolumeLocked(v)
	return nil
}

// applyLiveMasterVolumeLocked applies one level to the mixer and then to the
// Bluetooth gain. Callers hold volumeMu so the durable value and both live
// consumers always observe the same order.
func (d *Daemon) applyLiveMasterVolumeLocked(v float64) {
	d.audio.SetMasterVolume(v)
	d.applyBluetoothGain(v)
}

// applyLatestMasterVolume applies the newest durable master level to the mixer
// and Bluetooth gain. The settings watcher can still be holding an older
// queued snapshot when a physical key, a Bluetooth report or the AirPlay
// receiver has already committed a newer level; reading the durable value
// under volumeMu keeps that queued snapshot from briefly restoring the older
// level. The watcher's unrelated settings reconciliation stays outside the
// lock.
func (d *Daemon) applyLatestMasterVolume() {
	d.volumeMu.Lock()
	defer d.volumeMu.Unlock()
	d.applyLiveMasterVolumeLocked(d.user.Get().Values.MasterVolume)
}

// restoreVolumeAfterFullSwipe undoes the leading volume step of a full-panel
// swipe through the same canonical master path as the step itself, so the
// persisted value, the local mixer and the Bluetooth gain stay consistent. The
// media command is dispatched separately; this only removes the audible step.
func (d *Daemon) restoreVolumeAfterFullSwipe(level float64) {
	if err := d.applyMasterVolume(level); err != nil {
		d.logs.Warnf("daemon", "", "could not revert the full-panel swipe volume step: %v", err)
		return
	}
	// The step being undone was never the user's level, so it does not deserve
	// an overlay: a crossing must not flash the volume number on the display for
	// a step it immediately takes back. A pending overlay is closed instead.
	d.hideVolumeOSD()
	d.logs.Infof("daemon", "", "full-panel swipe reverted the leading volume step to %d%%", int(math.Round(level*100)))
}

// applyMicrophoneMute persists the software microphone preference. The
// physical switch state is independent: the effective mute is the OR of the
// preference and the (fail-closed) physical state, so a settings write never
// reopens a physically muted microphone. All live application is serialized.
func (d *Daemon) applyMicrophoneMute(muted bool) error {
	if err := d.writeUserSettings([]string{"microphone_muted"}, func(s *settings.UserSettings) {
		s.MicrophoneMuted = muted
	}); err != nil {
		return err
	}
	d.applyEffectiveMicMute()
	return nil
}

// handlePhysicalMicSwitch applies a Fat physical microphone switch state.
// raw < 0 means unknown/disconnected and fails closed. The device tree declares
// the mute node active-high (gpio-keys flags 0), so a set bit means muted. The
// software preference is never overwritten. All live application is serialized.
func (d *Daemon) handlePhysicalMicSwitch(raw int) {
	// Polarity is unverified: no labelled trace or stock code flow proves
	// whether a set bit means muted. Fail closed on every state.
	d.physicalMicMu.Lock()
	d.physicalMicKnown = false
	d.physicalMicMuted = true
	d.physicalMicMu.Unlock()
	d.applyEffectiveMicMute()
	d.logs.Infof("daemon", "", "physical microphone switch raw=%d effective_muted=%v (polarity unverified, fail-closed)", raw, d.effectiveMicMuted())
}

// applyEffectiveMicMute is the single serialized application path for the
// effective mute state across audio, wakeword and indicator transitions.
func (d *Daemon) applyEffectiveMicMute() {
	d.micMuteApplyMu.Lock()
	defer d.micMuteApplyMu.Unlock()
	effective := d.effectiveMicMuted()
	d.audio.SetMuted(effective)
	d.wake.SetMuted(effective)
}

// effectiveMicMuted is the canonical effective mute state.
func (d *Daemon) effectiveMicMuted() bool {
	d.physicalMicMu.Lock()
	defer d.physicalMicMu.Unlock()
	physicalMuted := d.physicalMicMuted
	if !d.physicalMicKnown {
		physicalMuted = true
	}
	software := false
	if d.user != nil {
		software = d.user.Get().Values.MicrophoneMuted
	}
	return software || physicalMuted
}
