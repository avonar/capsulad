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
// edges, classified once at touchdown. Every other mode resolves each contact
// on its own lift. The whole report runs under panelExecMu, so a capture
// takeover cannot split a contact from its action.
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
		_, wasDown := m.fatDown[c.ID]
		changed = changed || wasDown != c.Touching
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
	for id := range m.fatDown {
		report.Contacts = append(report.Contacts, backend.Contact{ID: id, Touching: true})
	}
	m.deliverContactSnapshot(captureID, backend.InputEvent{MonotonicNS: now, Report: report})
}

// fatTouch records a new contact or advances an existing one. A new contact
// is classified and, in a full capture, its press edge is delivered at once;
// a held contact only accumulates travel and turn.
func (m *Manager) fatTouch(c backend.Contact, now uint64, captureID, appID string, mode routing.TouchMode) {
	fc, ok := m.fatDown[c.ID]
	if !ok {
		fc = fatContact{
			x: c.X, y: c.Y, startX: c.X, startY: c.Y, startNS: now,
			key: fatTouchdownKey(c.X, c.Y, m.fatCentreRadius()),
			angle: math.Atan2(float64(c.Y-0.5), float64(c.X-0.5)),
			hasAngle: math.Hypot(float64(c.X-0.5), float64(c.Y-0.5)) >= 0.15,
		}
		m.fatDown[c.ID] = fc
		if mode == routing.TouchFull {
			fc.pressed = true
			m.fatDown[c.ID] = fc
			m.dispatchFatKey(fc.key, true, now, captureID, appID, mode)
		}
		return
	}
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
		m.fatDown[c.ID] = fc
	}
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

// fatLift resolves a contact on its own lift. A full capture releases the key
// the contact was classified as at touchdown, whatever the finger did since;
// no other mode delivers that key, because a lift is where a contact turns
// out to have been a swipe, a hold or a tap instead.
func (m *Manager) fatLift(c backend.Contact, now uint64, captureID, appID string, mode routing.TouchMode) {
	fc, ok := m.fatDown[c.ID]
	if !ok {
		return
	}
	delete(m.fatDown, c.ID)
	if mode == routing.TouchFull {
		if fc.pressed {
			m.dispatchFatKey(fc.key, false, now, captureID, appID, mode)
		}
		return
	}
	if fc.circle {
		return
	}
	if swipe := fatSwipeDirection(fc.startX, fc.startY, c.X, c.Y); swipe != "" {
		m.flushFatTap(captureID)
		if mode == routing.TouchPartial {
			m.deliver(captureID, backend.InputEvent{MonotonicNS: now,
				Gesture: &backend.GestureEvent{ID: swipe, Phase: "end"}})
			return
		}
		m.dispatchPanelGesture(swipe, mode, captureID)
		return
	}
	held := now-fc.startNS >= uint64(holdThreshold)
	if held {
		m.flushFatTap(captureID)
		if mode == routing.TouchPartial {
			m.deliver(captureID, backend.InputEvent{MonotonicNS: now,
				Gesture: &backend.GestureEvent{ID: "hold", Phase: "end"}})
			return
		}
		m.fatFrameworkHold()
		return
	}
	m.fatTapLift(fc, c, now, captureID, appID, mode)
}

// fatTapLift delays partial taps until they can no longer become a double tap.
func (m *Manager) fatTapLift(fc fatContact, c backend.Contact, now uint64, captureID, appID string, mode routing.TouchMode) {
	if mode != routing.TouchPartial {
		if m.dismissAlert() || m.dismissAssistant() {
			return
		}
		if m.primaryActive() {
			m.primaryGesture("tap")
		} else if m.h.MediaToggle != nil {
			m.h.MediaToggle()
		} else if m.h.Activation != nil {
			m.h.Activation("touch")
		}
		return
	}
	if m.fatTap.active && now >= m.fatTap.endNS && now-m.fatTap.endNS <= uint64(fatDoubleTapGap) &&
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

// fatFrameworkHold performs the framework's hold action when it owns the
// panel, in the same precedence order as every other framework control.
func (m *Manager) fatFrameworkHold() {
	if m.dismissAlert() || m.dismissAssistant() {
		return
	}
	if m.primaryActive() {
		m.primaryGesture("hold")
		return
	}
	if m.h.Activation != nil {
		m.h.Activation("touch")
	}
}

// resetFatContacts abandons every tracked Fat contact and the pending tap.
// The owner that held a contact is told it was cancelled, so it never waits
// for a lift that will not arrive. The caller holds panelExecMu.
func (m *Manager) resetFatContactsLocked(captureID string) {
	prev := m.fatOwner
	had := len(m.fatDown) > 0
	for id := range m.fatDown {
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
}

// resetFatContacts is resetFatContactsLocked for callers that do not already
// hold panelExecMu.
func (m *Manager) resetFatContacts(captureID string) {
	m.panelExecMu.Lock()
	defer m.panelExecMu.Unlock()
	m.resetFatContactsLocked(captureID)
}
