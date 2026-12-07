package daemon

import (
	"fmt"
	"math"

	"capsulad/internal/settings"
	"capsulad/internal/sounds"
)

// Canonical system control paths.
//
// App-facing RPCs, the physical volume/microphone keys and Bluetooth volume
// synchronization all mutate the same durable setting through these methods and
// then let the settings watcher drive the backend. Keeping one writer prevents
// a key press, an app call and an AVRCP event from racing into divergent
// hardware states or bypassing the muted-indicator policy.

// applyMasterVolume commits one validated master-volume level to the settings
// store and applies it to the local mixer immediately. The settings watcher
// also applies it, making the call idempotent. The store accepts a
// master-volume-only commit without waiting for flash and writes it behind
// (coalesced, at most one write per settings.VolumeFlushDelay), so a key ramp
// is not paced by fsync.
//
// volumeMu orders the callers that commit and apply in one step (physical keys
// and the Fat ring, Bluetooth adoption, the AudioService RPC used by the
// AirPlay 2 receiver, the assistant's ControlSpeaker), so two requests cannot
// race into divergent accepted or live states. SettingsService.UpdateSettings
// (Web UI, MCP) does not take volumeMu: it only commits, and the settings
// watcher then applies the newest accepted level under volumeMu through
// applyLatestMasterVolume, which converges the mixer on the same value.
func (d *Daemon) applyMasterVolume(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
		return fmt.Errorf("volume must be a finite value in [0,1]")
	}
	d.volumeMu.Lock()
	defer d.volumeMu.Unlock()
	return d.applyMasterVolumeLocked(v)
}

// applyMasterVolumeLocked is the commit boundary: the live level is applied
// only after the store accepted it, so the mixer never runs ahead of the
// accepted setting. The caller holds volumeMu from the mutation through the
// live apply, and v is already validated as a finite [0,1] level. check runs
// under the settings store lock immediately before the commit, so a queued
// request cannot commit after its context or AirPlay run identity went away
// while it waited for an independent settings writer.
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

// applyLatestMasterVolume applies the newest accepted master level to the
// mixer and Bluetooth gain. The settings watcher can still be holding an older
// queued snapshot when a physical key, a Bluetooth report or the AirPlay
// receiver has already committed a newer level; reading the accepted value
// under volumeMu keeps that queued snapshot from briefly restoring the older
// level. "Accepted" is the store's in-memory committed state, which may be up
// to one write-behind window ahead of settings.json. The watcher's unrelated
// settings reconciliation stays outside the lock.
func (d *Daemon) applyLatestMasterVolume() {
	d.volumeMu.Lock()
	defer d.volumeMu.Unlock()
	d.applyLiveMasterVolumeLocked(d.user.View().Values.MasterVolume)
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
	d.physicalMicMu.Lock()
	if err := d.writeUserSettings([]string{"microphone_muted"}, func(s *settings.UserSettings) {
		s.MicrophoneMuted = muted
	}); err != nil {
		d.physicalMicMu.Unlock()
		return err
	}
	if muted {
		d.wake.SetMuted(true)
		d.audio.BlockCapture()
	}
	d.physicalMicMu.Unlock()
	d.applyEffectiveMicMute()
	return nil
}

// handlePhysicalMicSwitch applies the read-only physical microphone switch.
// The calibrated switch reports 0 when muted and 1 when unmuted. Unknown,
// invalid, and disconnected states fail closed without changing the preference.
func (d *Daemon) handlePhysicalMicSwitch(raw int) {
	d.physicalMicMu.Lock()
	d.physicalMicKnown = raw == 0 || raw == 1
	d.physicalMicMuted = raw != 1
	if raw != 1 {
		d.wake.SetMuted(true)
		d.audio.BlockCapture()
	}
	d.physicalMicMu.Unlock()
	select {
	case d.micMuteRequests <- struct{}{}:
	default:
	}
	d.logs.Infof("daemon", "", "physical microphone switch raw=%d effective_muted=%v", raw, d.effectiveMicMuted())
}

// runPhysicalMicMute coalesces switch updates without blocking the evdev
// reader on a hardware mixer call. Restrictive transitions are applied in the
// callback before this worker is signalled.
func (d *Daemon) runPhysicalMicMute() {
	defer close(d.micMuteDone)
	for {
		select {
		case <-d.closing:
			return
		case <-d.ctx.Done():
			return
		case <-d.micMuteRequests:
			d.applyEffectiveMicMute()
		}
	}
}

// applyEffectiveMicMute is the single serialized application path for the
// effective mute state across audio, wakeword and indicator transitions.
func (d *Daemon) applyEffectiveMicMute() {
	d.micMuteApplyMu.Lock()
	defer d.micMuteApplyMu.Unlock()
	d.physicalMicMu.Lock()
	effective := d.effectiveMicMutedLocked()
	generation := d.audio.MuteGeneration()
	d.physicalMicMu.Unlock()
	if effective {
		d.wake.SetMuted(true)
		d.audio.SetMuted(true)
	} else {
		d.audio.UnmuteAtGeneration(generation)
	}
	d.physicalMicMu.Lock()
	effective = d.effectiveMicMutedLocked()
	known := d.physicalMicKnown
	if !effective && !d.audio.Muted() {
		d.wake.SetMuted(false)
	}
	d.physicalMicMu.Unlock()
	changed := effective != d.lastMuted
	initialResolution := known && !d.micPhysicalResolved
	if known {
		d.micPhysicalResolved = true
	}
	if changed {
		d.lastMuted = effective
		d.updateMicIndicator(effective)
		if d.micStateInitialized && !initialResolution {
			if effective {
				d.playFeedbackCue(sounds.MicrophoneMuted())
			} else {
				d.playFeedbackCue(sounds.MicrophoneLive())
			}
		}
	}
	d.micStateInitialized = true
}

// refreshMicIndicator reapplies an updated indication policy without racing a
// physical or software mute transition.
func (d *Daemon) refreshMicIndicator() {
	d.micMuteApplyMu.Lock()
	defer d.micMuteApplyMu.Unlock()
	if d.lastMuted {
		d.updateMicIndicator(true)
	}
}

// effectiveMicMuted is the canonical effective mute state.
func (d *Daemon) effectiveMicMuted() bool {
	d.physicalMicMu.Lock()
	defer d.physicalMicMu.Unlock()
	return d.effectiveMicMutedLocked()
}

func (d *Daemon) effectiveMicMutedLocked() bool {
	physicalMuted := d.physicalMicMuted
	if !d.physicalMicKnown {
		physicalMuted = true
	}
	software := false
	if d.user != nil {
		software = d.user.View().Values.MicrophoneMuted
	}
	return software || physicalMuted
}
