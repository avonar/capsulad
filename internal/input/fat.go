package input

import (
	"math"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/routing"
)

// The Fat Capsula panel is a coordinate-capable capacitive surface (hy46xx_ts)
// rather than five discrete keys, so a contact has a real position and the
// framework classifies it instead of inferring a gesture from ordered edges.
//
// What a capture receives follows the functional key contract:
//
//   - TouchPartial: a standalone tap is the centre key (press, release and a
//     tap gesture); a double tap is the play/pause key instead. A directional
//     swipe is an exclusive gesture: the contact that swiped is never also a
//     tap. Circular motion is not a gesture here; it steps system volume
//     through the canonical volume handlers, which the framework keeps in a
//     partial capture.
//   - TouchFull: every raw report plus the key a contact was classified as at
//     its own touchdown. A drag never re-classifies: the release is the same
//     key the press was. No system action runs.
//   - TouchNone: the framework owns the panel and applies its normal actions.
//
// Classification at touchdown is provisional. The centre radius and the
// direction sectors are policy values owned by the device profile and are
// pending human calibration on-device; the zero value falls back to
// fatDefaultCenterRadius.
const (
	// fatDefaultCenterRadius is the provisional radius, in normalized panel
	// units, inside which a touchdown is the centre key rather than a
	// cardinal one.
	fatDefaultCenterRadius = 0.22

	// fatSwipeDistance is how far a contact must travel before it stops
	// being a tap and becomes a directional swipe.
	fatSwipeDistance = 0.25

	// fatTapMaxHold bounds how long a contact may be down and still count as
	// a tap rather than a hold.
	fatTapMaxHold = 400 * time.Millisecond

	// fatDoubleTapGap bounds the time between two taps that make a double tap.
	fatDoubleTapGap = 350 * time.Millisecond

	// fatDoubleTapDistance bounds how far apart two taps may land and still
	// be the same double tap.
	fatDoubleTapDistance = 0.15

	// fatCircleStep is the angular travel that produces one volume step.
	fatCircleStep = math.Pi / 4

	// fatContactStitchGap bounds a lift-to-re-acquire gap that is a capture
	// artefact rather than a real lift. On the 2026-12-07 Fat bundles the
	// hy46xx controller split one continuous circle into several contacts with
	// 4.8-26.5 ms gaps, while a genuine release and a later deliberate contact
	// are at least tens of milliseconds apart. A larger gap is missing
	// evidence and is never bridged.
	fatContactStitchGap = 40 * time.Millisecond

	// fatContactStitchDistance bounds how far a re-acquired contact may land
	// from the lift and still be the same finger. The observed split contacts
	// moved at most 0.113 panel units across a gap.
	fatContactStitchDistance = 0.13

	// fatRelabelGap and fatRelabelDistance identify a tracking-ID change that
	// opens a second slot just before the old slot releases. The 2026-12-07
	// retest showed the same one-finger hold relabelled 0.164 units away 4 ms
	// before the first slot lifted; it is one physical contact, not a chord.
	fatRelabelGap      = 40 * time.Millisecond
	fatRelabelDistance = 0.20
)

// fatTapState remembers the contact that may become the first half of a
// double tap. It is cleared by anything that is not a second tap inside the
// window, so a stale tap can never pair with a later unrelated one.
type fatTapState struct {
	active bool
	endNS  uint64
	x, y   float32
	timer  *time.Timer
}

// fatTouchdownKey classifies a touchdown position to its functional key: the
// centre inside the profile's centre radius, otherwise the cardinal direction
// the position points to. It is the only place the provisional radius and the
// direction sectors are decided, so calibration replaces one function.
func fatTouchdownKey(x, y, centerRadius float32) string {
	dx, dy := float64(x-0.5), float64(y-0.5)
	if math.Hypot(dx, dy) <= float64(centerRadius) {
		return "center"
	}
	if math.Abs(dx) > math.Abs(dy) {
		if dx > 0 {
			return "right"
		}
		return "left"
	}
	if dy > 0 {
		return "down"
	}
	return "up"
}

// fatSwipeDirection reports the exclusive directional gesture for a contact's
// travel from its touchdown, or "" when the travel is not a swipe. The
// dominant axis decides, so a diagonal never produces two gestures.
func fatSwipeDirection(startX, startY, x, y float32) string {
	dx, dy := float64(x-startX), float64(y-startY)
	if math.Max(math.Abs(dx), math.Abs(dy)) < fatSwipeDistance {
		return ""
	}
	if math.Abs(dx) >= math.Abs(dy) {
		if dx > 0 {
			return "swipe_right"
		}
		return "swipe_left"
	}
	if dy > 0 {
		return "swipe_down"
	}
	return "swipe_up"
}

// fatContact is one tracked finger: where it landed, when, and how far it has
// turned around the centre so far.
type fatContact struct {
	x, y           float32
	startX, startY float32
	startNS        uint64
	angle          float64
	circle         bool
	turned         float64
	pathLength     float64
	hasAngle       bool
	// key is the functional key this contact was classified as at touchdown.
	// Full capture releases this key whatever the finger does afterwards.
	key string
	// pressed records that the touchdown key edge was already delivered.
	pressed bool
	// holdTimer fires the hold action at holdThreshold while the contact is
	// still down. holdFired records that it already ran, so the lift is a
	// release rather than a tap. holdCancelled invalidates a pending hold
	// after movement or a second contact. holdToken identifies this contact's
	// timer so a stale callback cannot act on a later contact.
	holdTimer     *time.Timer
	holdToken     *fatHoldToken
	holdFired     bool
	holdCancelled bool
	// consumed, framework and holdToTalk snapshot the press-time decision.
	// A later state change must not redirect that press's hold or release.
	consumed   bool
	framework  bool
	holdToTalk bool
	// recovered marks a contact that was rejoined across a short lift gap or
	// a tracking-ID relabel. It keeps its origin, and any hold is cancelled so
	// fragments cannot add up to one.
	recovered bool
	// relabelled marks a contact that changed tracking slot while the old
	// slot was still down. That identity change is the signature of the
	// controller losing track: the contact may never resolve a bare tap or
	// double tap, because the missing edges may belong to a truncated hold.
	relabelled bool
	// pendingLift holds a contact whose lift is waiting out the stitch window
	// so an immediate re-acquisition can cancel the release. liftTimer and
	// liftToken identify that wait; a stale callback cannot resolve a later
	// contact.
	pendingLift bool
	liftX       float32
	liftY       float32
	liftNS      uint64
	liftTimer   *time.Timer
	liftToken   *fatLiftToken
}

// fatHoldToken is allocated before its timer is scheduled; the callback
// compares it with the contact's current token.
type fatHoldToken struct{}

// fatLiftToken is the equivalent guard for a pending lift resolution.
type fatLiftToken struct{}

// fatCancelHold drops a pending hold on one contact. A hold that already
// fired is left alone: its release still belongs to the lift.
func fatCancelHold(fc *fatContact) {
	if fc.holdFired || fc.holdCancelled {
		return
	}
	if fc.holdTimer != nil {
		fc.holdTimer.Stop()
		fc.holdTimer = nil
	}
	fc.holdToken = nil
	fc.holdCancelled = true
}

// fatCancelPendingLift stops the stitch wait on a contact that re-appeared or
// whose owner changed, and clears the token so a late callback is inert.
func fatCancelPendingLift(fc *fatContact) {
	if fc.liftTimer != nil {
		fc.liftTimer.Stop()
		fc.liftTimer = nil
	}
	fc.liftToken = nil
	fc.pendingLift = false
}

// fatCentreRadius resolves the profile-owned provisional centre radius,
// falling back to the default when the profile did not set one.
func (m *Manager) fatCentreRadius() float32 {
	if m.h.CoordinateCenterRadius > 0 {
		return m.h.CoordinateCenterRadius
	}
	return fatDefaultCenterRadius
}

// dispatchFatKey delivers one key edge for a Fat contact. Under a capture the
// edge belongs to the app; with no capture the framework acts on it through
// the same per-key path the discrete panel uses, so a Fat tap and a Mini tap
// are the same key press.
func (m *Manager) dispatchFatKey(key string, pressed bool, ts uint64, captureID, appID string, mode routing.TouchMode) {
	if mode == routing.TouchPartial || mode == routing.TouchFull {
		m.deliver(captureID, backend.InputEvent{MonotonicNS: ts, Key: &backend.KeyEvent{Key: key, Pressed: pressed}})
		return
	}
	m.applySystemPanelKey(key, pressed, ts, captureID, appID, mode)
}

// handleFatReport interprets one coordinate report. A raw copy always
// reaches a full capture; the same contacts also produce that capture's key
// edges, classified once at touchdown. Every other mode arms a hold timer at
// touchdown and resolves the contact on its own lift. The whole report runs
// under panelExecMu, so a capture takeover cannot split a contact from its
// action.
func (m *Manager) handleFatReport(e backend.InputEvent) {
	m.panelExecMu.Lock()
	defer m.panelExecMu.Unlock()
	captureID, appID, mode := m.state()
	if e.ContactsCancelled {
		// Contacts the backend could no longer follow: end them without
		// interpreting the lift, and leave the next owner a clean slate.
		if m.fatMode == routing.TouchFull && m.fatOwner != "" {
			now := eventNS(m.clock, e.MonotonicNS)
			if len(m.fatDown) > 0 {
				m.deliver(m.fatOwner, backend.InputEvent{MonotonicNS: now,
					Gesture: &backend.GestureEvent{ID: "cancelled", Phase: "cancelled"}})
			}
			if e.Report != nil {
				m.deliver(m.fatOwner, backend.InputEvent{MonotonicNS: now, Report: e.Report})
			}
			for _, fc := range m.fatDown {
				if fc.pressed {
					m.deliver(m.fatOwner, backend.InputEvent{MonotonicNS: now, Key: &backend.KeyEvent{Key: fc.key, Pressed: false}})
				}
			}
			clear(m.fatDown)
		}
		m.resetFatContactsLocked(captureID)
		if mode == routing.TouchPartial {
			m.deliverContactSnapshot(captureID, backend.InputEvent{MonotonicNS: eventNS(m.clock, e.MonotonicNS), Report: &backend.RawReport{}})
		}
		clear(m.fatSwallow)
		return
	}
	if e.Report == nil {
		return
	}
	if m.fatOwner != captureID || m.fatMode != mode {
		m.resetFatContactsLocked(captureID)
		m.fatMode = mode
	}
	now := eventNS(m.clock, e.MonotonicNS)
	if mode == routing.TouchFull {
		m.deliver(captureID, backend.InputEvent{MonotonicNS: now, Report: e.Report})
	}
	changed := false
	for _, c := range e.Report.Contacts {
		if m.fatSwallow[c.ID] {
			if !c.Touching {
				delete(m.fatSwallow, c.ID)
			}
			continue
		}
		prev, wasDown := m.fatDown[c.ID]
		changed = changed || wasDown != c.Touching || (c.Touching && prev.pendingLift)
		if c.Touching {
			m.fatTouch(c, now, captureID, appID, mode)
			continue
		}
		m.fatLift(c, now, captureID, appID, mode)
	}
	if mode == routing.TouchPartial && changed {
		m.fatContactSnapshot(captureID, now)
	}
}

func (m *Manager) fatContactSnapshot(captureID string, now uint64) {
	m.mu.Lock()
	observed := len(m.contactSubs) != 0
	m.mu.Unlock()
	if !observed {
		return
	}
	report := &backend.RawReport{}
	for id, fc := range m.fatDown {
		if fc.pendingLift {
			// A lift inside the stitch window is already reported gone; a
			// re-acquisition emits a fresh snapshot when it re-appears.
			continue
		}
		report.Contacts = append(report.Contacts, backend.Contact{ID: id, Touching: true})
	}
	m.deliverContactSnapshot(captureID, backend.InputEvent{MonotonicNS: now, Report: report})
}

// fatTouch records a new contact or advances an existing one. A new contact
// is classified and arms its hold; in a full capture its press edge is
// delivered at once. A held contact accumulates travel and turn, and a swipe
// or circle cancels the pending hold. A contact that reappears inside the
// stitch window is the same finger: it keeps its original origin, travel and
// press-time decision instead of starting a second tap.
func (m *Manager) fatTouch(c backend.Contact, now uint64, captureID, appID string, mode routing.TouchMode) {
	fc, ok := m.fatDown[c.ID]
	if ok && fc.pendingLift {
		if now >= fc.liftNS && now-fc.liftNS <= uint64(fatContactStitchGap) {
			oldID, gap := c.ID, now-fc.liftNS
			fc = m.resumeFatContact(fc, c)
			m.fatDown[c.ID] = fc
			m.logs.Debugf("input", "", "fat contact stitched slot %d after %d ms", oldID, gap/uint64(time.Millisecond))
			m.advanceFatContact(fc, c, captureID, mode)
			return
		}
		// The stitch window closed before the delayed resolution ran. Finalize
		// the real lift on its own timestamp, then treat this as a new contact.
		delete(m.fatDown, c.ID)
		lx, ly := fc.liftX, fc.liftY
		fatCancelPendingLift(&fc)
		m.resolveFatLift(c.ID, fc, lx, ly, fc.liftNS, captureID, appID, mode)
		ok = false
	}
	if !ok {
		if resumed, oldID, gap, found := m.matchPendingFatLift(c, now); found {
			delete(m.fatDown, oldID)
			fc = m.resumeFatContact(resumed, c)
			m.fatDown[c.ID] = fc
			m.logs.Debugf("input", "", "fat contact stitched slot %d -> %d after %d ms", oldID, c.ID, gap/uint64(time.Millisecond))
			m.advanceFatContact(fc, c, captureID, mode)
			return
		}
		fc = fatContact{
			x: c.X, y: c.Y, startX: c.X, startY: c.Y, startNS: now,
			key:      fatTouchdownKey(c.X, c.Y, m.fatCentreRadius()),
			angle:    math.Atan2(float64(c.Y-0.5), float64(c.X-0.5)),
			hasAngle: math.Hypot(float64(c.X-0.5), float64(c.Y-0.5)) >= 0.15,
		}
		if mode == routing.TouchNone {
			if len(m.fatDown) != 0 {
				// Two contacts are not one hold. Drop the pending hold of the
				// contact that landed first; a long two-finger press must not
				// summon the assistant.
				fc.holdCancelled = true
				for id, other := range m.fatDown {
					fatCancelHold(&other)
					m.fatDown[id] = other
				}
			} else {
				fc.holdToTalk = m.h.HoldToTalk != nil && m.h.HoldToTalk()
				if m.dismissAlert() || m.dismissAssistant() {
					// A dismissing press is consumed with its hold and
					// release; it must not also summon the assistant.
					fc.consumed = true
					fc.holdCancelled = true
				} else if m.primaryActive() {
					fc.framework = true
				}
			}
		}
		m.fatDown[c.ID] = fc
		if mode == routing.TouchFull {
			fc.pressed = true
			m.fatDown[c.ID] = fc
			m.dispatchFatKey(fc.key, true, now, captureID, appID, mode)
			return
		}
		if !fc.holdCancelled {
			m.armFatHold(c.ID, now, captureID, appID, mode)
		}
		return
	}
	m.advanceFatContact(fc, c, captureID, mode)
}

// advanceFatContact updates one already-tracked contact: angular turn, travel,
// circle stepping and hold cancellation. resumption callers pass the recovered
// contact with its original origin so the path continues across the gap.
func (m *Manager) advanceFatContact(fc fatContact, c backend.Contact, captureID string, mode routing.TouchMode) {
	// Angles near the centre are unstable and must not turn a drag into a circle.
	ang := math.Atan2(float64(c.Y-0.5), float64(c.X-0.5))
	if math.Hypot(float64(c.X-0.5), float64(c.Y-0.5)) < 0.15 {
		fc.hasAngle = false
	} else if !fc.hasAngle {
		fc.angle, fc.hasAngle = ang, true
	} else {
		delta := ang - fc.angle
		for delta > math.Pi {
			delta -= 2 * math.Pi
		}
		for delta < -math.Pi {
			delta += 2 * math.Pi
		}
		fc.turned += delta
		fc.angle = ang
	}
	fc.pathLength += math.Hypot(float64(c.X-fc.x), float64(c.Y-fc.y))
	fc.x, fc.y = c.X, c.Y
	m.fatDown[c.ID] = fc
	// Volume is a framework control even under a partial capture; a full
	// capture suppresses every action, so its app sees only the raw turn.
	chord := math.Hypot(float64(c.X-fc.startX), float64(c.Y-fc.startY))
	if mode != routing.TouchFull && len(m.fatDown) == 1 &&
		(fc.circle || (math.Abs(fc.turned) >= math.Pi/2 && fc.pathLength-chord >= 0.04)) {
		if !fc.circle {
			m.flushFatTap(captureID)
		}
		fc.circle = true
		m.fatStepVolume(&fc)
	}
	if !fc.holdFired && (fc.circle || fatSwipeDirection(fc.startX, fc.startY, fc.x, fc.y) != "") {
		fatCancelHold(&fc)
	}
	m.fatDown[c.ID] = fc
}

// resumeFatContact rejoins a contact that lifted and reappeared inside the
// stitch window. It keeps the original origin, gesture state and press-time
// decision and cancels the pending hold, so fragments cannot add up to one.
// A short-gap split may still resolve a single tap; a tracking-ID relabel is
// handled separately and never does.
func (m *Manager) resumeFatContact(fc fatContact, c backend.Contact) fatContact {
	fatCancelPendingLift(&fc)
	fc.recovered = true
	fc.holdCancelled = true
	if fc.holdTimer != nil {
		fc.holdTimer.Stop()
		fc.holdTimer = nil
	}
	fc.holdToken = nil
	return fc
}

// matchPendingFatLift finds a contact whose lift is still waiting out the
// stitch window and whose last position is close to this new touchdown.
func (m *Manager) matchPendingFatLift(c backend.Contact, now uint64) (fatContact, uint32, uint64, bool) {
	var best fatContact
	var bestID uint32
	var bestGap uint64
	found := false
	for id, fc := range m.fatDown {
		if id == c.ID || !fc.pendingLift {
			continue
		}
		if now < fc.liftNS || now-fc.liftNS > uint64(fatContactStitchGap) {
			continue
		}
		if math.Hypot(float64(c.X-fc.liftX), float64(c.Y-fc.liftY)) > fatContactStitchDistance {
			continue
		}
		gap := now - fc.liftNS
		if !found || gap < bestGap {
			best, bestID, bestGap, found = fc, id, gap, true
		}
	}
	return best, bestID, bestGap, found
}

// fatStepVolume applies whole circle steps accumulated on a contact through
// the canonical volume handlers, one step per fatCircleStep turned.
func (m *Manager) fatStepVolume(fc *fatContact) {
	for fc.turned >= fatCircleStep {
		fc.turned -= fatCircleStep
		if m.h.VolumeUp != nil {
			m.h.VolumeUp()
		}
	}
	for fc.turned <= -fatCircleStep {
		fc.turned += fatCircleStep
		if m.h.VolumeDown != nil {
			m.h.VolumeDown()
		}
	}
}

// fatLift handles a reported lift. A full capture and an already-fired hold
// resolve at once: their release is real and must not be delayed. Every other
// lift waits out the stitch window, because the hy46xx controller fragments a
// continuous contact into short contacts separated by a few milliseconds and
// sometimes relabels it into another slot just before the old slot releases.
// A re-acquisition inside that window cancels the release and keeps one
// physical contact; only an unrejoined lift reaches resolveFatLift.
func (m *Manager) fatLift(c backend.Contact, now uint64, captureID, appID string, mode routing.TouchMode) {
	fc, ok := m.fatDown[c.ID]
	if !ok {
		return
	}
	if fc.holdTimer != nil {
		fc.holdTimer.Stop()
		fc.holdTimer = nil
	}
	fc.holdToken = nil
	if mode == routing.TouchFull || fc.holdFired {
		delete(m.fatDown, c.ID)
		m.resolveFatLift(c.ID, fc, c.X, c.Y, now, captureID, appID, mode)
		return
	}
	// A new slot can open a few milliseconds before the old one lifts. When
	// that newer contact is the same finger, this lift is a relabel, not a
	// release: carry the original press into the new slot and drop the old.
	if victimID, victim, found := m.relabelTarget(c.ID, fc, now); found {
		victim = mergeFatRelabel(fc, victim)
		delete(m.fatDown, c.ID)
		m.fatDown[victimID] = victim
		m.logs.Infof("input", "", "fat contact relabelled slot %d -> %d, %d ms after touchdown; one physical contact",
			c.ID, victimID, (now-fc.startNS)/uint64(time.Millisecond))
		return
	}
	fc.pendingLift = true
	fc.liftX, fc.liftY = c.X, c.Y
	fc.liftNS = now
	token := &fatLiftToken{}
	fc.liftToken = token
	fc.liftTimer = time.AfterFunc(fatContactStitchGap, func() {
		m.fatLiftElapsed(c.ID, token)
	})
	m.fatDown[c.ID] = fc
}

// relabelTarget returns a live contact that opened within the relabel window
// just before this lift and is close enough to be the same finger in a new
// slot. A stationary two-finger chord holds both contacts for longer than the
// window, so its first finger is not mistaken for a relabel.
func (m *Manager) relabelTarget(id uint32, fc fatContact, now uint64) (uint32, fatContact, bool) {
	for otherID, other := range m.fatDown {
		if otherID == id || other.pendingLift || other.startNS <= fc.startNS {
			continue
		}
		// A chord lands both fingers together. A relabel needs the old label
		// to have been established for longer than one stitch window before
		// the new slot appeared.
		if other.startNS-fc.startNS < uint64(fatContactStitchGap) {
			continue
		}
		if now < other.startNS || now-other.startNS > uint64(fatRelabelGap) {
			continue
		}
		if math.Hypot(float64(other.x-fc.x), float64(other.y-fc.y)) <= fatRelabelDistance {
			return otherID, other, true
		}
	}
	return 0, fatContact{}, false
}

// mergeFatRelabel folds the older label into the newer contact. The touchdown
// key, origin, travel and press-time decision belong to the first label; the
// merged contact is recovered, so it cannot resolve a bare tap.
func mergeFatRelabel(old, next fatContact) fatContact {
	// Keep the newer label's touchdown as the spatial origin: the position
	// jump between the two labels is a tracking artefact and must not count
	// as swipe travel. The older touchdown time is kept so a hold still cannot
	// fire across the relabel.
	next.startNS = old.startNS
	next.key = old.key
	next.turned += old.turned
	next.pathLength += old.pathLength
	next.circle = next.circle || old.circle
	next.consumed = next.consumed || old.consumed
	next.framework = next.framework || old.framework
	next.holdToTalk = old.holdToTalk
	if !next.hasAngle && old.hasAngle {
		next.angle, next.hasAngle = old.angle, true
	}
	next.recovered = true
	next.relabelled = true
	next.holdCancelled = true
	if next.holdTimer != nil {
		next.holdTimer.Stop()
		next.holdTimer = nil
	}
	next.holdToken = nil
	return next
}

// fatLiftElapsed finalizes a lift whose stitch window passed without a
// re-acquisition. Resolution uses the original lift timestamp, so a real
// release keeps its physical time.
func (m *Manager) fatLiftElapsed(id uint32, token *fatLiftToken) {
	m.panelExecMu.Lock()
	defer m.panelExecMu.Unlock()
	fc, ok := m.fatDown[id]
	if !ok || !fc.pendingLift || fc.liftToken != token {
		return
	}
	owner, app, mode := m.state()
	if m.fatOwner != owner || m.fatMode != mode {
		return
	}
	delete(m.fatDown, id)
	fc.pendingLift = false
	fc.liftTimer = nil
	fc.liftToken = nil
	m.resolveFatLift(id, fc, fc.liftX, fc.liftY, fc.liftNS, owner, app, mode)
}

// resolveFatLift interprets one lift that was not rejoined to a later
// contact. A full capture releases the key the contact was classified as at
// touchdown, whatever the finger did since; no other mode delivers that key.
// A hold already acted at the threshold, so the lift releases it
// (hold-to-talk) instead of resolving a tap. A lift that arrives before its
// threshold timer still resolves from elapsed time. A short-gap rejoin may
// still resolve one tap; a tracking-ID relabel never resolves a bare tap,
// because its missing edges may belong to a truncated hold and a media toggle
// is not recoverable.
func (m *Manager) resolveFatLift(id uint32, fc fatContact, x, y float32, now uint64, captureID, appID string, mode routing.TouchMode) {
	if mode == routing.TouchFull {
		if fc.pressed {
			m.dispatchFatKey(fc.key, false, now, captureID, appID, mode)
		}
		return
	}
	if fc.circle {
		return
	}
	if !fc.holdFired {
		if swipe := fatSwipeDirection(fc.startX, fc.startY, x, y); swipe != "" {
			m.flushFatTap(captureID)
			if mode == routing.TouchPartial {
				m.deliver(captureID, backend.InputEvent{MonotonicNS: now,
					Gesture: &backend.GestureEvent{ID: swipe, Phase: "end"}})
				return
			}
			m.dispatchPanelGesture(swipe, mode, captureID)
			return
		}
	}
	elapsed := uint64(0)
	if now >= fc.startNS {
		elapsed = now - fc.startNS
	}
	held := elapsed >= uint64(holdThreshold)
	if held && !fc.holdFired && !fc.holdCancelled {
		// A delayed report can reach the lift before its threshold timer
		// ran. Resolve the hold from elapsed time so a long press never
		// falls through to a media tap.
		fc.holdFired = true
		m.fatHoldAction(fc, now, captureID, appID, mode)
	}
	if fc.holdFired {
		if mode == routing.TouchPartial {
			m.deliver(captureID, backend.InputEvent{MonotonicNS: now,
				Gesture: &backend.GestureEvent{ID: "hold", Phase: "end"}})
			return
		}
		if mode == routing.TouchNone && !fc.framework && !fc.consumed {
			if fc.holdToTalk && m.h.Release != nil {
				m.logs.Infof("input", "", "fat centre hold release: requesting turn release (hold-to-talk)")
				m.h.Release()
			}
		}
		return
	}
	if fc.consumed {
		return
	}
	if fc.holdCancelled && held {
		// Movement, a second contact or a recovered stream invalidated the
		// hold; it is not a tap.
		return
	}
	if fc.relabelled {
		m.logs.Debugf("input", "", "fat relabelled contact ended without a bare tap")
		return
	}
	m.fatTapLift(fc, backend.Contact{ID: id, X: x, Y: y}, now, captureID, appID, mode)
}

// armFatHold schedules the hold action at the threshold measured from the
// physical touchdown. The token is allocated before the timer runs, so a
// stale callback cannot act on a later contact, a new owner or a new mode.
func (m *Manager) armFatHold(id uint32, startNS uint64, captureID, appID string, mode routing.TouchMode) {
	token := &fatHoldToken{}
	timer := time.AfterFunc(remainingHold(m.clock, startNS, holdThreshold), func() {
		m.fatHoldElapsed(id, token, captureID, appID, mode)
	})
	fc := m.fatDown[id]
	fc.holdToken = token
	fc.holdTimer = timer
	m.fatDown[id] = fc
}

func (m *Manager) fatHoldElapsed(id uint32, token *fatHoldToken, captureID, appID string, mode routing.TouchMode) {
	m.panelExecMu.Lock()
	defer m.panelExecMu.Unlock()
	fc, ok := m.fatDown[id]
	if !ok || fc.holdToken != token || fc.holdFired || fc.holdCancelled || fc.pendingLift {
		return
	}
	owner, currentApp, currentMode := m.state()
	if owner != captureID || currentMode != mode || m.fatOwner != captureID || m.fatMode != mode {
		return
	}
	if mode == routing.TouchNone && len(m.fatDown) != 1 {
		fc.holdCancelled = true
		fc.holdTimer = nil
		fc.holdToken = nil
		m.fatDown[id] = fc
		return
	}
	fc.holdFired = true
	fc.holdTimer = nil
	fc.holdToken = nil
	m.fatDown[id] = fc
	m.fatHoldAction(fc, m.clock.NowNS(), captureID, currentApp, mode)
}

// fatHoldAction performs the hold at the threshold, while the finger is still
// down. A partial capture receives the start of its hold and its lift will
// deliver the end; with no capture the framework drives its interaction or
// activates the assistant. A full capture never arms this timer.
func (m *Manager) fatHoldAction(fc fatContact, now uint64, captureID, appID string, mode routing.TouchMode) {
	switch mode {
	case routing.TouchPartial:
		m.flushFatTap(captureID)
		m.deliver(captureID, backend.InputEvent{MonotonicNS: now,
			Gesture: &backend.GestureEvent{ID: "hold", Phase: "start"}})
	case routing.TouchNone:
		if fc.framework {
			m.primaryGesture("hold")
			return
		}
		if m.h.Activation != nil {
			m.logs.Infof("input", "", "fat centre hold: requesting assistant activation (touch)")
			m.h.Activation("touch")
		}
	}
}

// fatTapLift delays partial taps until they can no longer become a double tap.
func (m *Manager) fatTapLift(fc fatContact, c backend.Contact, now uint64, captureID, appID string, mode routing.TouchMode) {
	if mode != routing.TouchPartial {
		if fc.framework {
			m.primaryGesture("tap")
		} else if m.h.MediaToggle != nil {
			m.h.MediaToggle()
		} else if m.h.Activation != nil {
			m.h.Activation("touch")
		}
		return
	}
	// Lifts resolve through independent stitch timers, so the later contact
	// can resolve first. Pair on the absolute lift-time difference instead of
	// assuming resolution order; the two contacts are still distinct taps.
	if m.fatTap.active && absUint64(now, m.fatTap.endNS) <= uint64(fatDoubleTapGap) &&
		math.Max(math.Abs(float64(c.X-m.fatTap.x)), math.Abs(float64(c.Y-m.fatTap.y))) <= fatDoubleTapDistance {
		m.fatTap.timer.Stop()
		m.fatTap = fatTapState{}
		m.dispatchFatKey("play_pause", true, now, captureID, appID, mode)
		m.dispatchFatKey("play_pause", false, now, captureID, appID, mode)
		return
	}
	m.flushFatTap(captureID)
	m.fatTap = fatTapState{active: true, endNS: now, x: c.X, y: c.Y}
	var timer *time.Timer
	timer = time.AfterFunc(fatDoubleTapGap, func() {
		m.panelExecMu.Lock()
		defer m.panelExecMu.Unlock()
		if m.fatTap.timer != timer {
			return
		}
		m.fatTap = fatTapState{}
		owner, _, currentMode := m.state()
		if owner == captureID && currentMode == routing.TouchPartial {
			m.emitFatTap(now, captureID)
		}
	})
	m.fatTap.timer = timer
}

// absUint64 returns the absolute difference of two timestamps.
func absUint64(a, b uint64) uint64 {
	if a > b {
		return a - b
	}
	return b - a
}

func (m *Manager) flushFatTap(captureID string) {
	if !m.fatTap.active {
		return
	}
	m.fatTap.timer.Stop()
	ts := m.fatTap.endNS
	m.fatTap = fatTapState{}
	m.emitFatTap(ts, captureID)
}

func (m *Manager) emitFatTap(now uint64, captureID string) {
	m.deliver(captureID, backend.InputEvent{MonotonicNS: now, Key: &backend.KeyEvent{Key: "center", Pressed: true}})
	m.deliver(captureID, backend.InputEvent{MonotonicNS: now, Key: &backend.KeyEvent{Key: "center", Pressed: false}})
	m.deliver(captureID, backend.InputEvent{MonotonicNS: now, Gesture: &backend.GestureEvent{ID: "tap", Phase: "end"}})
}

// resetFatContacts abandons every tracked Fat contact and the pending tap.
// The owner that held a contact is told it was cancelled, so it never waits
// for a lift that will not arrive. A hold-to-talk turn that already started
// ends here too: its matching release belongs to a press the new owner never
// saw. The caller holds panelExecMu.
func (m *Manager) resetFatContactsLocked(captureID string) {
	prev := m.fatOwner
	prevMode := m.fatMode
	had := len(m.fatDown) > 0
	release := false
	for id, fc := range m.fatDown {
		if fc.holdTimer != nil {
			fc.holdTimer.Stop()
		}
		if fc.liftTimer != nil {
			fc.liftTimer.Stop()
		}
		if prevMode == routing.TouchNone && fc.holdFired && fc.holdToTalk && !fc.framework && !fc.consumed {
			release = true
		}
		m.fatSwallow[id] = true
	}
	if m.fatTap.timer != nil {
		m.fatTap.timer.Stop()
	}
	m.fatDown = map[uint32]fatContact{}
	m.fatOwner = captureID
	m.fatTap = fatTapState{}
	if had && prev != "" {
		m.deliver(prev, backend.InputEvent{MonotonicNS: m.clock.NowNS(),
			Gesture: &backend.GestureEvent{ID: "cancelled", Phase: "cancelled"}})
	}
	if release && m.h.Release != nil {
		m.logs.Infof("input", "", "fat hold cancelled: requesting turn release (hold-to-talk)")
		m.h.Release()
	}
}

// resetFatContacts is resetFatContactsLocked for callers that do not already
// hold panelExecMu.
func (m *Manager) resetFatContacts(captureID string) {
	m.panelExecMu.Lock()
	defer m.panelExecMu.Unlock()
	m.resetFatContactsLocked(captureID)
}
