// Package presentations owns dynamic runtime presentations.
//
// Apps create a presentation for a display or ring resource and stream content
// into it. A presentation only becomes eligible for physical selection after
// its first valid content. There are no declared output ports or stable output
// IDs, and closing the stream destroys the presentation and its captures.
package presentations

import (
	"fmt"
	"math"
	"sync"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/presets"
)

type Kind int

const (
	Segment Kind = iota + 1
	Ring
)

func (k Kind) String() string {
	switch k {
	case Segment:
		return "segment"
	case Ring:
		return "ring"
	default:
		return "unknown"
	}
}

type ContentType int

const (
	ContentNone ContentType = iota
	ContentSegmentFrame
	ContentRingFrame
	ContentRingEffect
	ContentSegmentFace
	ContentBlank
)

// Content is one in-place presentation value. Replacing an effect with a raw
// frame does not change ownership.
type Content struct {
	Type        ContentType
	Cells       []uint16
	ColonTop    bool
	ColonBottom bool
	Pixels      []backend.RGB
	PresetID    string
	Params      presets.Params
}

// SegmentFrame lights both colon dots together.
func SegmentFrame(cells []uint16, colon bool) Content {
	return SegmentFrameDots(cells, colon, colon)
}

// SegmentFrameDots drives the two colon dots independently.
func SegmentFrameDots(cells []uint16, colonTop, colonBottom bool) Content {
	return Content{
		Type:        ContentSegmentFrame,
		Cells:       append([]uint16(nil), cells...),
		ColonTop:    colonTop,
		ColonBottom: colonBottom,
	}
}

func RingFrame(pixels []backend.RGB) Content {
	return Content{Type: ContentRingFrame, Pixels: append([]backend.RGB(nil), pixels...)}
}

func RingEffect(id string, params presets.Params) Content {
	return Content{Type: ContentRingEffect, PresetID: id, Params: params}
}

func SegmentFace(id string, params presets.Params) Content {
	return Content{Type: ContentSegmentFace, PresetID: id, Params: params}
}

func Blank() Content { return Content{Type: ContentBlank} }

type EventType int

const (
	EventReady EventType = iota + 1
	EventVisibility
)

type Event struct {
	Type       EventType
	Visible    bool
	Reason     string
	HasContent bool
}

type Presentation struct {
	ID          string
	ResourceID  string
	AppID       string
	RunID       string
	Kind        Kind
	CaptureOnly bool
	CreatedNS   uint64

	mu          sync.Mutex
	content     Content
	hasContent  bool
	lastUpdate  uint64
	effectStart uint64
	stockRing   map[string]*StockRingAnimation
	visible     bool
	visReason   string
	closed      bool
	subs        map[int]chan Event
	nextSub     int
	clock       *ids.Clock
}

func (p *Presentation) Info() (id, resourceID, appID, runID string, kind Kind) {
	return p.ID, p.ResourceID, p.AppID, p.RunID, p.Kind
}

// Ready reports whether the presentation has received valid content.
func (p *Presentation) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hasContent && !p.closed
}

// Closed reports whether the presentation stream has ended.
func (p *Presentation) Closed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// LastUpdateNS returns the monotonic time of the last content update.
func (p *Presentation) LastUpdateNS() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastUpdate
}

// Visible reports whether this presentation is currently selected.
func (p *Presentation) Visible() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.visible && !p.closed
}

// Subscribe returns buffered presentation events.
func (p *Presentation) Subscribe(buffer int) *Subscription {
	if buffer <= 0 {
		buffer = 8
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextSub++
	ch := make(chan Event, buffer)
	p.subs[p.nextSub] = ch
	return &Subscription{p: p, id: p.nextSub, C: ch}
}

type Subscription struct {
	p    *Presentation
	id   int
	C    <-chan Event
	once sync.Once
}

func (s *Subscription) Close() {
	s.once.Do(func() {
		s.p.mu.Lock()
		if ch, ok := s.p.subs[s.id]; ok {
			close(ch)
			delete(s.p.subs, s.id)
		}
		s.p.mu.Unlock()
	})
}

func (p *Presentation) emitLocked(e Event) {
	for _, ch := range p.subs {
		select {
		case ch <- e:
		default:
			// A slow presentation consumer must not stall routing.
		}
	}
}

// RenderSegment resolves segment content for the given geometry. Effects are
// not valid on segment presentations; only faces, frames and blanks are.
func (p *Presentation) RenderSegment(caps backend.SegmentCaps) ([]uint16, bool, bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.hasContent || p.closed {
		return nil, false, false, false
	}
	switch p.content.Type {
	case ContentSegmentFrame:
		return append([]uint16(nil), p.content.Cells...), p.content.ColonTop,
			p.content.ColonBottom, true
	case ContentSegmentFace:
		cells, colon, err := presets.SegmentMask(p.content.PresetID, caps)
		if err != nil {
			return nil, false, false, true
		}
		return cells, colon, colon, true
	case ContentBlank:
		return make([]uint16, caps.DigitCount), false, false, true
	default:
		return nil, false, false, false
	}
}

// RingSchedule says when a rendered ring frame can next differ from the one
// just rendered without a content update. The zero value means never: the
// frame is fixed until the presentation's content or selection changes.
type RingSchedule struct {
	// Continuous content changes with every instant (a framework effect such
	// as breathe); the writer samples it at its frame rate.
	Continuous bool
	// NextNS is the monotonic time of the next discrete change of a timed
	// table, or zero when there is none.
	NextNS uint64
}

// RenderRing resolves ring content at nowNS. Built-in effects are rendered by
// the framework so apps do not stream every animation frame.
func (p *Presentation) RenderRing(caps backend.RingCaps, nowNS uint64) ([]backend.RGB, bool) {
	px, ok, _ := p.RenderRingScheduled(caps, nowNS)
	return px, ok
}

// RenderRingScheduled is RenderRing plus the time the rendered frame can next
// change on its own, so the physical writer need not wake while it cannot.
// Rendering stays a pure function of content and nowNS: the schedule only
// tells the caller when sampling again can produce something different.
func (p *Presentation) RenderRingScheduled(caps backend.RingCaps, nowNS uint64) ([]backend.RGB, bool, RingSchedule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.hasContent || p.closed {
		return nil, false, RingSchedule{}
	}
	switch p.content.Type {
	case ContentRingFrame:
		return fitPixels(p.content.Pixels, caps.PixelCount), true, RingSchedule{}
	case ContentRingEffect:
		t := float64(nowNS-p.effectStart) / 1e9
		stock := p.stockRing[p.content.PresetID]
		if px, ok := stock.render(caps.PixelCount, t, stockRingLevel(p.content.Params)); ok {
			var schedule RingSchedule
			if wait, timed := stock.nextChange(t); timed {
				schedule.NextNS = nowNS + uint64(math.Ceil(wait*1e9))
			}
			if p.content.PresetID == "system.ring.assistant.listening" {
				visible := false
				for _, pixel := range px {
					visible = visible || pixel != (backend.RGB{})
				}
				if !visible {
					for i := range px {
						px[i] = backend.RGB{G: 13, B: 13}
					}
				}
			}
			return px, true, schedule
		}
		px, err := presets.RingFrame(p.content.PresetID, p.content.Params, caps.PixelCount, t)
		if err != nil {
			return make([]backend.RGB, caps.PixelCount), true, RingSchedule{}
		}
		settle := presets.RingEffectSettle(p.content.PresetID, p.content.Params)
		return px, true, RingSchedule{Continuous: settle < 0 || t < settle}
	case ContentBlank:
		return make([]backend.RGB, caps.PixelCount), true, RingSchedule{}
	default:
		return nil, false, RingSchedule{}
	}
}

// ContentKind describes the current content for diagnostics.
func (p *Presentation) ContentKind() ContentType {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.content.Type
}

func fitPixels(in []backend.RGB, n int) []backend.RGB {
	out := make([]backend.RGB, n)
	copy(out, in)
	return out
}

// stockRingLevel reads the normalized level argument without rejecting other
// preset arguments; malformed values degrade to the quietest stock palette
// entry instead of failing the presentation.
func stockRingLevel(params presets.Params) float64 {
	switch v := params["level"].(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int32:
		return float64(v)
	case int64:
		return float64(v)
	case uint32:
		return float64(v)
	case uint64:
		return float64(v)
	default:
		return 0
	}
}

// Manager owns all live presentations and notifies the router when eligibility
// or existence changes.
type Manager struct {
	clock     *ids.Clock
	logs      *logbus.Bus
	mu        sync.Mutex
	byID      map[string]*Presentation
	byRes     map[string][]*Presentation
	stockRing map[string]*StockRingAnimation
	onChange  func(resourceID string)
	onUpdate  func(resourceID string)
}

func NewManager(clock *ids.Clock, logs *logbus.Bus, onChange func(resourceID string)) *Manager {
	return &Manager{
		clock: clock, logs: logs,
		byID: map[string]*Presentation{}, byRes: map[string][]*Presentation{},
		onChange: onChange,
	}
}

// SetStockRingAnimations configures optional immutable stock assets before
// presentations are opened. Missing entries use framework-generated effects.
func (m *Manager) SetStockRingAnimations(animations map[string]*StockRingAnimation) {
	m.stockRing = animations
}

// OnChange replaces the eligibility/removal callback. Used during wiring so the
// router and manager can reference each other safely.
func (m *Manager) OnChange(fn func(resourceID string)) { m.onChange = fn }

// OnUpdate sets a callback run after every accepted content update, once the
// new content is visible to renderers. The physical writer uses it to wake
// instead of polling presentations. It is set during wiring, before use.
func (m *Manager) OnUpdate(fn func(resourceID string)) { m.onUpdate = fn }

func (m *Manager) Open(resourceID, appID, runID string, kind Kind) *Presentation {
	p := &Presentation{
		ID: ids.New("prs"), ResourceID: resourceID, AppID: appID, RunID: runID,
		Kind: kind, CreatedNS: m.clock.NowNS(), subs: map[int]chan Event{},
		stockRing: m.stockRing,
	}
	m.mu.Lock()
	m.byID[p.ID] = p
	m.byRes[resourceID] = append(m.byRes[resourceID], p)
	m.mu.Unlock()
	return p
}

func (m *Manager) Get(id string) (*Presentation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byID[id]
	return p, ok
}

func (m *Manager) ListResource(resourceID string) []*Presentation {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]*Presentation(nil), m.byRes[resourceID]...)
	return out
}

// Update replaces presentation content in place. A first valid frame makes
// the presentation eligible and notifies the router.
func (m *Manager) Update(p *Presentation, c Content) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return fmt.Errorf("presentation %s is closed", p.ID)
	}
	if !validFor(p.Kind, c) {
		p.mu.Unlock()
		return fmt.Errorf("content type %d is not valid for a %s presentation", c.Type, p.Kind)
	}
	first := !p.hasContent
	if c.Type == ContentRingEffect && (p.content.Type != ContentRingEffect || p.content.PresetID != c.PresetID) {
		p.effectStart = m.clock.NowNS()
	}
	p.content = c
	p.hasContent = true
	p.lastUpdate = m.clock.NowNS()
	p.mu.Unlock()

	if first {
		if m.onChange != nil {
			m.onChange(p.ResourceID)
		}
		p.mu.Lock()
		p.emitLocked(Event{Type: EventReady, HasContent: true})
		p.mu.Unlock()
	}
	m.checkBaselineContract(p)
	if m.onUpdate != nil {
		m.onUpdate(p.ResourceID)
	}
	return nil
}

func validFor(kind Kind, c Content) bool {
	switch kind {
	case Segment:
		return c.Type == ContentSegmentFrame || c.Type == ContentSegmentFace || c.Type == ContentBlank
	case Ring:
		return c.Type == ContentRingFrame || c.Type == ContentRingEffect || c.Type == ContentBlank
	default:
		return false
	}
}

// checkBaselineContract logs (does not arbitrate) when a provider offers more
// than one eligible baseline candidate for the same resource.
func (m *Manager) checkBaselineContract(p *Presentation) {
	if p.AppID == "" {
		return
	}
	m.mu.Lock()
	var others int
	for _, other := range m.byRes[p.ResourceID] {
		if other == p || other.AppID != p.AppID {
			continue
		}
		if other.Ready() {
			others++
		}
	}
	m.mu.Unlock()
	if others > 0 && m.logs != nil {
		m.logs.Warnf("presentations", p.AppID,
			"contract error: app holds %d eligible presentations on %s; only the earliest is the baseline",
			others+1, p.ResourceID)
	}
}

// Close destroys a presentation. Captures referring to it are cleaned up by
// the router through the change callback.
func (m *Manager) Close(p *Presentation) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.visible = false
	p.mu.Unlock()

	m.mu.Lock()
	delete(m.byID, p.ID)
	list := m.byRes[p.ResourceID]
	for i, cand := range list {
		if cand == p {
			m.byRes[p.ResourceID] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(m.byRes[p.ResourceID]) == 0 {
		delete(m.byRes, p.ResourceID)
	}
	m.mu.Unlock()

	p.mu.Lock()
	p.emitLocked(Event{Type: EventVisibility, Visible: false, Reason: "closed"})
	for id, ch := range p.subs {
		close(ch)
		delete(p.subs, id)
	}
	p.mu.Unlock()

	if m.onChange != nil {
		m.onChange(p.ResourceID)
	}
}

// RemoveRun closes every presentation owned by a process run.
func (m *Manager) RemoveRun(runID string) {
	m.mu.Lock()
	var doomed []*Presentation
	for _, p := range m.byID {
		if p.RunID == runID {
			doomed = append(doomed, p)
		}
	}
	m.mu.Unlock()
	for _, p := range doomed {
		m.Close(p)
	}
}

// SetVisible updates selection state and notifies the owning app.
func (m *Manager) SetVisible(p *Presentation, visible bool, reason string) {
	p.mu.Lock()
	if p.closed || p.visible == visible {
		p.mu.Unlock()
		return
	}
	p.visible = visible
	p.visReason = reason
	p.mu.Unlock()
	p.mu.Lock()
	p.emitLocked(Event{Type: EventVisibility, Visible: visible, Reason: reason})
	p.mu.Unlock()
}

// VisibleReason returns the last visibility reason (diagnostics).
func (p *Presentation) VisibleReason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.visReason
}

// CloseAll closes every presentation (daemon shutdown).
func (m *Manager) CloseAll() {
	m.mu.Lock()
	all := make([]*Presentation, 0, len(m.byID))
	for _, p := range m.byID {
		all = append(all, p)
	}
	m.mu.Unlock()
	for _, p := range all {
		m.Close(p)
	}
}
