package daemon

import (
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/presentations"
	"capsulad/internal/routing"
	"capsulad/internal/settings"
	"capsulad/internal/uichanges"
	"capsulad/internal/wakeword"
)

// applyRouting reacts to capture/selection changes. Visibility is owned by the
// router; this method handles touch ownership cancellation, diagnostics and
// the internal clock/ring baseline state.
func (d *Daemon) applyRouting(resourceID string) {
	sel := d.router.Current(resourceID)
	d.selMu.Lock()
	prev := d.lastSel[resourceID]
	signature := sel.SelectedAppID + "\x00" + sel.SelectedPresentation + "\x00" + sel.SelectedCaptureID
	d.lastSel[resourceID] = signature
	d.selMu.Unlock()
	// Wake the physical writer and any WatchRouting stream for this resource;
	// both re-read the router's current state.
	d.output.kick()
	d.output.routing.notify(resourceID)
	if prev != signature {
		d.logs.Infof("routing", sel.SelectedAppID,
			"%s selected app=%s presentation=%s reason=%s capture=%s",
			resourceID, emptyDash(sel.SelectedAppID), emptyDash(sel.SelectedPresentation), sel.Reason, emptyDash(sel.SelectedCaptureID))
	}
	if resourceID == "touch.panel.main" {
		d.input.OnRoutingChanged()
	}
	if resourceID == "role.voice_assistant" {
		d.audio.RevokeDefaultAssistantCaptures("configured assistant role changed")
	}
}

func emptyDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

type lastWrite struct {
	cells        []uint16
	pixels       []backend.RGB
	blankCells   []uint16
	blankPixels  []backend.RGB
	stockPixels  [12]backend.RGB
	stockLast    [12]backend.RGB
	colonTop     bool
	colonBottom  bool
	brightness   float64
	presentation string
	updateNS     uint64
	capture      string
	valid        bool
	errAt        time.Time
	traceAt      time.Time
}

// ringSubmission identifies exactly the routed content and brightness that
// the Fat ring driver accepted with at least one nonzero hardware channel.
type ringSubmission struct {
	resource, presentation, capture string
	updateNS                        uint64
	brightness                      float64
	pending                         bool
}

type ringSubmissionState struct {
	current atomic.Pointer[ringSubmission]
}

// writeFatRing invalidates the previous proof before starting hardware I/O.
// Readers never wait for a slow or stuck driver.
func (s *ringSubmissionState) writeFatRing(ring backend.RingDevice, frame backend.RingFrame, submission ringSubmission) error {
	pending := submission
	pending.pending = true
	s.current.Store(&pending)
	writer, ok := ring.(interface {
		WriteRingVisible(backend.RingFrame) (bool, error)
	})
	if !ok {
		s.current.Store(nil)
		return backend.ErrUnavailable
	}
	visible, err := writer.WriteRingVisible(frame)
	if err == nil && visible {
		s.current.Store(&submission)
	} else {
		s.current.Store(nil)
	}
	return err
}

type indicationStatus uint8

const (
	indicationLost indicationStatus = iota
	indicationPending
	indicationReady
)

func (s *ringSubmissionState) status(expected ringSubmission) indicationStatus {
	current := s.current.Load()
	if current == nil {
		return indicationLost
	}
	submission := *current
	pending := submission.pending
	submission.pending = false
	if submission != expected {
		return indicationLost
	}
	if pending {
		return indicationPending
	}
	return indicationReady
}

// Output pacing. The loop writes only when something it renders can have
// changed: a state-change wake (routing, content, brightness, settings, the
// volume indication), the next frame of content that animates by itself, the
// next boundary of a timed table, a retry after a failed write, or the
// liveness beat. It never steps faster than outputMinInterval.
const (
	// outputFrameInterval samples continuously animated framework effects
	// (breathe, spinner, …). It is the writer's historical rate on every
	// platform without a stock volume table.
	outputFrameInterval = 33 * time.Millisecond
	// outputStockVolumeInterval is the stock volume tables' recorded 16.6 ms
	// cadence. The writer runs at it only while that indication is active.
	outputStockVolumeInterval = 16600 * time.Microsecond
	// outputBeat bounds how long the writer may sleep. Every step beats the
	// liveness gauge the hardware watchdog gates on, so an idle speaker keeps
	// proving progress; outputBeatInterval clamps it to the stall window.
	outputBeat = time.Second
	// outputTimelineSlack lands a timed-table wake just after the boundary it
	// targets, so a timer that fires on time never samples the old frame.
	outputTimelineSlack = 500 * time.Microsecond
)

// wakeSignal wakes one sleeping loop after a state change. The zero value is
// ready: the buffered channel is created on first use, so a test daemon built
// as a literal needs no wiring. One pending token is enough because the loop
// re-reads all state on every step; a change made while a step runs leaves a
// token behind, so no change is lost between reading and sleeping.
type wakeSignal struct {
	once sync.Once
	ch   chan struct{}
}

func (s *wakeSignal) wait() <-chan struct{} {
	s.once.Do(func() { s.ch = make(chan struct{}, 1) })
	return s.ch
}

// kick requests one loop step. It never blocks.
func (s *wakeSignal) kick() {
	s.once.Do(func() { s.ch = make(chan struct{}, 1) })
	select {
	case s.ch <- struct{}{}:
	default:
	}
}

// outputSignal wakes the physical writer after a state change.
type outputSignal struct {
	wakeSignal
	// steps counts completed writer steps (diagnostics and tests).
	steps atomic.Uint64
	// routing is closed per resource on every routing recompute, so
	// WatchRouting streams follow changes without polling.
	routing changeSignal
}

// changeSignal is a per-key broadcast: wait returns a channel closed by the
// next notify for that key. Callers take the channel before reading state, so
// a change between the read and the wait is never missed, and any number of
// notifications coalesce into one wake-up; nothing is queued, so nothing can
// be dropped.
type changeSignal struct {
	mu sync.Mutex
	ch map[string]chan struct{}
}

func (s *changeSignal) wait(key string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = map[string]chan struct{}{}
	}
	ch := s.ch[key]
	if ch == nil {
		ch = make(chan struct{})
		s.ch[key] = ch
	}
	return ch
}

func (s *changeSignal) notify(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch := s.ch[key]; ch != nil {
		close(ch)
		delete(s.ch, key)
	}
}

// outputPlan is what one writer step learned about when output can next
// change without a state-change wake.
type outputPlan struct {
	// continuous: some selected content animates by itself.
	continuous bool
	// stockVolume: the stock volume indication is active and advances at its
	// recorded cadence.
	stockVolume bool
	// nextNS: earliest d.clock time a selected timed table changes; 0 none.
	nextNS uint64
	// retry: a write (or the ring baseline push) failed and must be retried.
	retry bool
}

// outputMinInterval is the platform's fastest writer step: the stock volume
// cadence where that table can play, the historical 33 ms everywhere else.
func (d *Daemon) outputMinInterval() time.Duration {
	if d.stockVolume != nil {
		return outputStockVolumeInterval
	}
	return outputFrameInterval
}

// outputBeatInterval is the longest the writer sleeps. It stays at a quarter
// of the hardware watchdog's stall window (itself at most half the armed
// timeout), so an idle but healthy speaker is never reset.
func (d *Daemon) outputBeatInterval() time.Duration {
	beat := outputBeat
	if quarter := d.wd.livenessWindow() / 4; quarter < beat {
		beat = quarter
	}
	if floor := d.outputMinInterval(); beat < floor {
		beat = floor
	}
	return beat
}

// outputState is the writer's private bookkeeping across steps.
type outputState struct {
	last map[string]*lastWrite
	// frameAt is the next frame-grid deadline while content animates; it
	// keeps a ticker's cadence across early state-change wakes and is
	// cleared when nothing animates.
	frameAt time.Time
	// reassertAt is when the ring baseline was last re-checked.
	reassertAt time.Time
}

// outputLoop renders the selected presentation into the physical backend.
// Effects are executed here so apps do not need to stream animation frames.
// Rendering is a function of state and time, so the step rate changes only
// how often output is sampled, never an effect's phase.
func (d *Daemon) outputLoop() {
	var settingsCh <-chan settings.UserSnapshot
	if d.user != nil {
		// Brightness lives in the settings store; the subscription only wakes
		// the writer, which re-reads current values rather than the snapshot.
		_, ch, cancel := d.user.Watch()
		defer cancel()
		settingsCh = ch
	}
	wake := d.output.wait()
	minGap := d.outputMinInterval()
	// Seed the gauge with the loop's own start so a slow daemon bootstrap does
	// not read as a hung runtime before the first step.
	d.live.beat()
	st := &outputState{last: map[string]*lastWrite{}}
	timer := time.NewTimer(minGap)
	defer timer.Stop()
	var lastStep time.Time
	var seen brightnessSettings
	for {
		fired := false
		select {
		case <-d.ctx.Done():
			return
		case <-timer.C:
			fired = true
		case <-wake:
		case snap, ok := <-settingsCh:
			if !ok {
				settingsCh = nil
				continue
			}
			// Every committed volume step publishes a snapshot too. Only the
			// brightness fields affect output (routing changes wake through
			// the router), so other snapshots leave the timer running. The
			// store keeps the newest snapshot when its queue is full, so a
			// brightness change is never hidden behind a volume burst; the
			// step still re-reads the current values through View.
			if !seen.changed(snap.Values) {
				continue
			}
		}
		if !fired && !timer.Stop() {
			// Pre-1.23 timer semantics (go.mod): drain a concurrent expiry so
			// the Reset below cannot leave a stale value behind.
			select {
			case <-timer.C:
			default:
			}
		}
		now := time.Now()
		if !lastStep.IsZero() {
			// Cap the step rate at the platform's writer interval: content
			// streamed faster than that is sampled, as it always was.
			if early := lastStep.Add(minGap).Sub(now); early > 0 {
				timer.Reset(early)
				continue
			}
		}
		lastStep = now
		// The hardware watchdog reads this as the daemon's liveness: the output
		// loop is the physical writer, so a step that stops completing is
		// exactly the failure the timer exists to end.
		d.live.beat()
		plan := d.outputStep(st, now)
		d.output.steps.Add(1)
		timer.Reset(d.outputDelay(st, plan, now))
	}
}

// brightnessSettings remembers the settings fields the writer renders with,
// so snapshots that change anything else (a volume step, a provider choice)
// do not wake it.
type brightnessSettings struct {
	valid  bool
	levels map[string]float64
	modes  map[string]string
}

// changed reports whether v differs in a field the writer reads and records
// it. The snapshot's maps are the watcher's own copies, safe to keep.
func (b *brightnessSettings) changed(v settings.UserSettings) bool {
	if b.valid && maps.Equal(b.levels, v.DisplayBrightness) && maps.Equal(b.modes, v.BrightnessMode) {
		return false
	}
	b.valid, b.levels, b.modes = true, v.DisplayBrightness, v.BrightnessMode
	return true
}

// outputDelay turns a step's plan into the time until the next step: the
// earliest of the next animation frame, the next timed-table boundary, a
// failed-write retry and the liveness beat.
func (d *Daemon) outputDelay(st *outputState, plan outputPlan, now time.Time) time.Duration {
	wait := d.outputBeatInterval()
	if plan.retry && outputFrameInterval < wait {
		wait = outputFrameInterval
	}
	if plan.continuous || plan.stockVolume {
		interval := outputFrameInterval
		if plan.stockVolume {
			interval = outputStockVolumeInterval
		}
		if st.frameAt.IsZero() || st.frameAt.Sub(now) > interval {
			st.frameAt = now.Add(interval)
		}
		// Keep the grid like a ticker: skip missed frames, never bunch them.
		for !st.frameAt.After(now) {
			st.frameAt = st.frameAt.Add(interval)
		}
		if until := st.frameAt.Sub(now); until < wait {
			wait = until
		}
	} else {
		st.frameAt = time.Time{}
	}
	if plan.nextNS != 0 {
		var until time.Duration
		if nowNS := d.clock.NowNS(); plan.nextNS > nowNS {
			until = time.Duration(plan.nextNS - nowNS)
		}
		if until += outputTimelineSlack; until < wait {
			wait = until
		}
	}
	if floor := d.outputMinInterval(); wait < floor {
		wait = floor
	}
	return wait
}

// outputStep writes every resource whose physical state differs from what it
// should be now, and reports when that can next change by itself.
func (d *Daemon) outputStep(st *outputState, now time.Time) outputPlan {
	var plan outputPlan
	if d.stockVolume != nil {
		plan.stockVolume = d.advanceStockVolume(now)
	}
	if ring := d.systemRing(); ring != nil {
		// The ring app pushes its baseline itself whenever its state changes;
		// the writer retries a push that failed and re-checks on the liveness
		// beat instead of on every frame.
		if ring.retryPending() || now.Sub(st.reassertAt) >= outputBeat {
			st.reassertAt = now
			ring.reassert()
		}
		plan.retry = ring.retryPending()
	}
	last := st.last
	for _, info := range d.resources {
		var (
			key  string
			seg  backend.SegmentDevice
			ring backend.RingDevice
		)
		switch info.Kind {
		case frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY:
			seg = d.dev.Segment()
			key = info.ResourceId
		case frameworkv1.ResourceKind_RESOURCE_LED_RING:
			ring = d.dev.Ring()
			key = info.ResourceId
		default:
			continue
		}
		if seg == nil && ring == nil {
			continue
		}
		b, present := d.effectiveBrightness(key)
		if !present {
			b = 1 // missing entries default to full brightness
		}
		sel := d.router.Current(info.ResourceId)
		p, _ := d.pres.Get(sel.SelectedPresentation)
		var updateNS uint64
		if p != nil {
			updateNS = p.LastUpdateNS()
		}
		lw := last[key]
		if lw == nil {
			lw = &lastWrite{}
			last[key] = lw
		}
		ownershipChanged := !lw.valid || lw.presentation != sel.SelectedPresentation || lw.capture != sel.SelectedCaptureID
		brightnessChanged := !lw.valid || lw.brightness != b
		if seg != nil {
			var cells []uint16
			var colonTop, colonBottom, rendered bool
			if p != nil {
				cells, colonTop, colonBottom, rendered = p.RenderSegment(seg.Caps())
			}
			if !rendered {
				if lw.blankCells == nil {
					lw.blankCells = make([]uint16, seg.Caps().DigitCount)
				}
				cells, colonTop, colonBottom = lw.blankCells, false, false
			}
			if !ownershipChanged && !brightnessChanged &&
				colonTop == lw.colonTop && colonBottom == lw.colonBottom &&
				slices.Equal(cells, lw.cells) {
				continue
			}
			if err := seg.WriteSegment(backend.SegmentFrame{
				Cells: cells, Colon: colonTop && colonBottom,
				ColonTop: colonTop, ColonBottom: colonBottom, Brightness: b,
			}); err != nil {
				plan.retry = true
				d.logWriteError(lw, info.ResourceId, err)
				continue
			}
			lw.cells, lw.colonTop, lw.colonBottom = cells, colonTop, colonBottom
		}
		if ring != nil {
			var pixels []backend.RGB
			var rendered bool
			stock := d.stockVolume != nil && d.stockVolumePixels(sel.SelectedPresentation, &lw.stockPixels)
			if stock {
				pixels, rendered = lw.stockPixels[:], true
			} else if p != nil {
				var schedule presentations.RingSchedule
				pixels, rendered, schedule = p.RenderRingScheduled(ring.Caps(), d.clock.NowNS())
				plan.continuous = plan.continuous || schedule.Continuous
				if schedule.NextNS != 0 && (plan.nextNS == 0 || schedule.NextNS < plan.nextNS) {
					plan.nextNS = schedule.NextNS
				}
			}
			if !rendered {
				if lw.blankPixels == nil {
					lw.blankPixels = make([]backend.RGB, ring.Caps().PixelCount)
				}
				pixels = lw.blankPixels
			}
			fat := d.dev.Platform() == backend.PlatformFatCapsulaStock
			if !ownershipChanged && !brightnessChanged && slices.Equal(pixels, lw.pixels) &&
				(!fat || lw.updateNS == updateNS) {
				continue
			}
			frame := backend.RingFrame{Pixels: pixels, Brightness: b}
			var err error
			if fat {
				err = d.ringSubmission.writeFatRing(ring, frame, ringSubmission{
					resource: key, presentation: sel.SelectedPresentation,
					capture: sel.SelectedCaptureID, updateNS: updateNS, brightness: b,
				})
			} else {
				err = ring.WriteRing(frame)
			}
			if err != nil {
				lw.valid = false
				plan.retry = true
				d.logWriteError(lw, info.ResourceId, err)
				continue
			}
			if stock {
				lw.stockLast = lw.stockPixels
				lw.pixels = lw.stockLast[:]
			} else {
				lw.pixels = pixels
			}
		}
		lw.valid = true
		lw.brightness = b
		lw.updateNS = updateNS
		lw.presentation, lw.capture = sel.SelectedPresentation, sel.SelectedCaptureID
		// Ownership and brightness transitions are always recorded. Opt-in
		// animation samples are bounded to four records/second/resource;
		// the normal rotating log remains bounded on the device.
		if ownershipChanged || brightnessChanged || (d.cfg.OutputTrace && time.Since(lw.traceAt) >= 250*time.Millisecond) {
			lw.traceAt = time.Now()
			if ring != nil {
				d.logs.Infof("output", sel.SelectedAppID,
					"%s wrote presentation=%s capture=%s brightness=%.4f pixels=%v",
					key, emptyDash(sel.SelectedPresentation), emptyDash(sel.SelectedCaptureID), b, lw.pixels)
			} else {
				d.logs.Infof("output", sel.SelectedAppID,
					"%s wrote presentation=%s capture=%s brightness=%.4f cells=%v colon_top=%v colon_bottom=%v",
					key, emptyDash(sel.SelectedPresentation), emptyDash(sel.SelectedCaptureID), b, lw.cells, lw.colonTop, lw.colonBottom)
			}
		}
	}
	return plan
}

func (d *Daemon) logWriteError(lw *lastWrite, resourceID string, err error) {
	if time.Since(lw.errAt) < 5*time.Second {
		return
	}
	lw.errAt = time.Now()
	d.logs.Warnf("output", "", "write %s failed: %v", resourceID, err)
}

// indicationActive implements the microphone watchdog's visible-indication
// check. Only a presentation actually selected on a ring/segment resource,
// visible at non-zero brightness, counts.
func (d *Daemon) indicationActive(appID string) bool {
	if appID == "" {
		return false
	}
	for _, info := range d.resources {
		if info.Kind != frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY && info.Kind != frameworkv1.ResourceKind_RESOURCE_LED_RING {
			continue
		}
		if b, present := d.effectiveBrightness(info.ResourceId); present && b <= 0 {
			continue
		}
		sel := d.router.Current(info.ResourceId)
		if sel.SelectedAppID != appID || sel.SelectedPresentation == "" {
			continue
		}
		p, ok := d.pres.Get(sel.SelectedPresentation)
		if !ok || !p.Ready() || !p.Visible() || p.CaptureOnly {
			continue
		}
		kind := p.ContentKind()
		if kind == presentations.ContentBlank {
			continue
		}
		now := d.clock.NowNS()
		if kind != presentations.ContentRingEffect && now-p.LastUpdateNS() >= uint64(2*time.Second) {
			continue
		}
		if d.dev.Platform() == backend.PlatformFatCapsulaStock {
			if info.Kind != frameworkv1.ResourceKind_RESOURCE_LED_RING {
				continue
			}
			b, present := d.effectiveBrightness(info.ResourceId)
			if !present {
				b = 1
			}
			if d.ringSubmission.status(ringSubmission{
				resource: info.ResourceId, presentation: sel.SelectedPresentation,
				capture: sel.SelectedCaptureID, updateNS: p.LastUpdateNS(), brightness: b,
			}) == indicationReady {
				return true
			}
			continue
		}
		if info.Kind == frameworkv1.ResourceKind_RESOURCE_LED_RING && d.dev.Ring() != nil {
			// Check a second phase for effects so the dark instant of a
			// pulse is not mistaken for a permanently invisible indicator.
			for _, offset := range [...]uint64{0, uint64(137 * time.Millisecond)} {
				pixels, rendered := p.RenderRing(d.dev.Ring().Caps(), now+offset)
				if rendered {
					for _, pixel := range pixels {
						if pixel != (backend.RGB{}) {
							return true
						}
					}
				}
				if kind != presentations.ContentRingEffect {
					break
				}
			}
		} else if d.dev.Segment() != nil {
			cells, colonTop, colonBottom, rendered := p.RenderSegment(d.dev.Segment().Caps())
			if rendered {
				if colonTop || colonBottom {
					return true
				}
				for _, cell := range cells {
					if cell != 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

func (d *Daemon) touchState() (captureID, appID string, mode routing.TouchMode) {
	if _, ok := d.resources["touch.panel.main"]; !ok {
		return "", "", routing.TouchNone
	}
	sel, _ := d.router.State("touch.panel.main")
	return sel.SelectedCaptureID, sel.SelectedAppID, sel.TouchMode
}

func (d *Daemon) assistantAppID() string {
	sel := d.router.Current("role.voice_assistant")
	if sel.SelectedAppID != "" {
		return sel.SelectedAppID
	}
	return d.user.Get().Values.DefaultAssistantAppID
}

func (d *Daemon) deliverActivation(act wakeword.Activation) {
	// A real detector activation advanced the bounded detection history even
	// when there is no ready app to receive it; refresh the browser view.
	if act.Origin == "wakeword" {
		d.publishUI(uichanges.Wakeword)
	}
	// A word bound to an app is delivered to that app only. Falling back to the
	// selected assistant here would turn a misconfigured binding into a
	// second-best reroute the user did not ask for, so an unready target is an
	// explicit drop with its own reason.
	appID, reason := wakewordDeliveryTarget(act.AppID, d.assistantAppID(), func(appID string) bool {
		_, ready := d.bus.ReadyApp(appID)
		return ready
	})
	if appID == "" {
		switch reason {
		case dropNoSelection:
			d.logs.Warnf("wakeword", "", "activation=%s dropped: no selected assistant", act.ID)
		case dropBoundUnready:
			d.logs.Warnf("wakeword", act.AppID, "activation=%s dropped: word %s is bound to %s, which is not ready (not rerouted)", act.ID, act.ModelID, act.AppID)
		default:
			d.logs.Warnf("wakeword", "", "activation=%s dropped: selected assistant is not ready", act.ID)
		}
		return
	}
	msg := &frameworkv1.AssistantActivation{
		ActivationId: act.ID, Origin: frameworkv1.ActivationOrigin_ACTIVATION_WAKEWORD,
		MatchedModelId: act.ModelID, MonotonicTimeNs: act.TimeNS, ExpiresMonotonicNs: act.ExpiresNS,
		AppId: appID,
	}
	if wakeword.ManualOrigin(act.Origin) {
		msg.Origin = frameworkv1.ActivationOrigin_ACTIVATION_TOUCH
		// A manual trigger uses a placeholder model id internally (the
		// wake-word manager needs a non-empty identity for its own bookkeeping).
		// It must not reach an app as a matched model: an app that treats a
		// model id as wake-word evidence would then claim it heard a keyword on
		// a key press, which is what made a touch turn fail the service's
		// keyword check.
		msg.MatchedModelId = ""
		msg.HoldToTalk = d.user.Get().Values.TouchHoldMode == settings.HoldToTalk
	}
	// Record the grant before delivery so an app that opens the microphone
	// immediately after receiving the activation still gets its pre-roll. Only
	// the app that received this activation can attach it; it is one-shot and
	// expires with the activation's delivery window.
	runID, _ := d.bus.ReadyApp(appID)
	d.recordActivationGrant(act.ID, appID, runID, act.ModelID, act.AppID != "", act.ExpiresNS)
	if err := d.bus.SendApp(appID, &frameworkv1.AppInbound{Message: &frameworkv1.AppInbound_Activation{Activation: msg}}); err != nil {
		d.actMu.Lock()
		delete(d.activations, act.ID)
		d.actMu.Unlock()
		d.logs.Warnf("wakeword", appID, "activation=%s delivery failed: %v", act.ID, err)
		return
	}
	if wakeword.ManualOrigin(act.Origin) {
		d.touchActMu.Lock()
		d.touchActivation, d.touchAssistant = act.ID, appID
		d.touchActMu.Unlock()
	}
	d.logs.Infof("wakeword", appID, "activation=%s delivered", act.ID)
}

// Reasons an activation reaches no app. A bound word never falls back to the
// selected assistant: that would reroute a turn the user bound to one app.
const (
	dropNoSelection     = "no-selected-assistant"
	dropBoundUnready    = "bound-app-not-ready"
	dropSelectedUnready = "selected-assistant-not-ready"
)

// wakewordDeliveryTarget resolves the app an activation must reach. A bound app
// wins; an empty binding means the selected assistant. It never substitutes one
// app for another, so the caller can report an explicit drop reason.
func wakewordDeliveryTarget(boundApp, selectedApp string, ready func(string) bool) (string, string) {
	appID := boundApp
	reason := dropBoundUnready
	if appID == "" {
		appID = selectedApp
		reason = dropSelectedUnready
	}
	if appID == "" {
		return "", dropNoSelection
	}
	if !ready(appID) {
		return "", reason
	}
	return appID, ""
}

type activationGrant struct {
	appID, runID, modelID            string
	expiresNS                        uint64
	bound                            bool
	captureConsumed, speakerConsumed bool
}

// recordActivationGrant bounds the table to the live activation window so a
// stream of undelivered turns cannot grow memory without limit.
func (d *Daemon) recordActivationGrant(activationID, appID, runID, modelID string, bound bool, expiresNS uint64) {
	if activationID == "" {
		return
	}
	now := d.clock.NowNS()
	d.actMu.Lock()
	defer d.actMu.Unlock()
	if d.activations == nil {
		d.activations = map[string]activationGrant{}
	}
	for id, grant := range d.activations {
		if now > grant.expiresNS {
			delete(d.activations, id)
		}
	}
	d.activations[activationID] = activationGrant{appID: appID, runID: runID, modelID: modelID, bound: bound, expiresNS: expiresNS}
}

// activationGrantAllowed reports whether activationID was issued to appID and
// is still live, without consuming it. Capture startup may yet fail (for
// example when the visible indication is absent), so the grant is consumed
// only after a successful open.
func (d *Daemon) activationGrantAllowed(appID, activationID string) bool {
	if activationID == "" || appID == "" {
		return false
	}
	now := d.clock.NowNS()
	d.actMu.Lock()
	defer d.actMu.Unlock()
	grant, ok := d.activations[activationID]
	return ok && !grant.captureConsumed && grant.appID == appID && now <= grant.expiresNS
}

// consumeActivationGrant makes an activation grant one-shot: the pre-roll
// buffer cannot be replayed by reusing the ID.
func (d *Daemon) consumeActivationGrant(appID, activationID string) bool {
	if activationID == "" || appID == "" {
		return false
	}
	now := d.clock.NowNS()
	d.actMu.Lock()
	defer d.actMu.Unlock()
	grant, ok := d.activations[activationID]
	if !ok || grant.captureConsumed || grant.appID != appID || now > grant.expiresNS {
		return false
	}
	// Keep an independently consumable speaker grant until expiry.
	grant.captureConsumed = true
	d.activations[activationID] = grant
	return true
}

func (d *Daemon) sendTouchRelease() {
	d.touchActMu.Lock()
	actID, appID := d.touchActivation, d.touchAssistant
	d.touchActivation, d.touchAssistant = "", ""
	d.touchActMu.Unlock()
	if appID == "" || actID == "" {
		return
	}
	if err := d.bus.SendApp(appID, &frameworkv1.AppInbound{Message: &frameworkv1.AppInbound_TouchReleased{
		TouchReleased: &frameworkv1.AssistantInputReleased{ActivationId: actID},
	}}); err != nil {
		d.logs.Warnf("input", appID, "touch release delivery failed: %v", err)
	}
}
