package main

import (
	"context"
	"log"
	"math"
	"sync"
	"time"

	"capsulad/sdk/capsulad"
)

// ringResource is the assistant's capture indication resource. The framework
// withholds microphone audio unless this app both publishes a visible, non-blank
// ring frame and holds the router's capture for that ring: the presentation is
// the content, the capture is the selection that makes it the indication.
const ringResource = "light.ring.main"

const (
	// Level updates are smoothed at this cadence.
	ringPeriod = 33 * time.Millisecond
)

type ringMode int

const (
	ringListen ringMode = iota
	ringThinking
	ringSpeaking
	ringFailed
)

// ringIndicator owns the capture indication for one turn: the presentation, the
// routing capture that selects it, the rendered phase and the measured level.
// The turn reports phase and level; rendering and capture events stay here.
// ringClient, ringPresentation and ringCapture are the framework surface the
// indication needs. They exist so a unit test can prove the capture obligation
// (presentation, then its first frame, then the routing capture that selects
// it) without the framework runtime; production is sdkRing.
type ringClient interface {
	OpenPresentation(ctx context.Context, resourceID string) (ringPresentation, error)
	OpenCapture(ctx context.Context, resourceID, presentationID string, mode capsulad.CaptureMode) (ringCapture, error)
}

type ringPresentation interface {
	ID() string
	Effect(effectID string, params map[string]any) error
	Close() error
}

type ringCapture interface {
	Events() <-chan capsulad.CaptureEvent
	Close()
}

// sdkRing adapts *capsulad.Client (concrete returns) to the testable seam.
type sdkRing struct{ c *capsulad.Client }

func (s sdkRing) OpenPresentation(ctx context.Context, resourceID string) (ringPresentation, error) {
	return s.c.OpenPresentation(ctx, resourceID)
}

func (s sdkRing) OpenCapture(ctx context.Context, resourceID, presentationID string,
	mode capsulad.CaptureMode) (ringCapture, error) {
	return s.c.OpenCapture(ctx, resourceID, presentationID, mode)
}

type ringIndicator struct {
	client ringClient
	log    *log.Logger

	mu    sync.Mutex
	pres  ringPresentation
	cap   ringCapture
	mode  ringMode
	level float64 // target 0..1, from the last captured chunk
	shown float64 // smoothed level actually rendered
	stop  chan struct{}
	done  chan struct{}
}

func newRingIndicator(client ringClient, logger *log.Logger) *ringIndicator {
	return &ringIndicator{client: client, log: logger}
}

// Open publishes the first frame and then acquires the ring capture. Both steps
// are required: without the capture the daemon's indication check fails and
// every microphone open is refused.
func (r *ringIndicator) Open(ctx context.Context) error {
	r.mu.Lock()
	if r.pres != nil || r.cap != nil {
		r.mu.Unlock()
		return nil
	}
	r.mode = ringListen
	r.level, r.shown = 0, 0
	r.mu.Unlock()

	pres, err := r.client.OpenPresentation(ctx, ringResource)
	if err != nil {
		return err
	}
	// Content before capture: a capture over a blank presentation is not a
	// valid indication.
	if err := pres.Effect("system.ring.assistant.listening", map[string]any{"level": 0.0}); err != nil {
		_ = pres.Close()
		return err
	}
	capture, err := r.client.OpenCapture(ctx, ringResource, pres.ID(), capsulad.CaptureModeUnspecified)
	if err != nil {
		_ = pres.Close()
		return err
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	r.mu.Lock()
	r.pres, r.cap = pres, capture
	r.stop, r.done = stop, done
	r.mu.Unlock()

	go r.render(pres, stop, done)
	go r.watchCapture(capture, stop)
	return nil
}

// EnterListen marks the phase in which capture level drives brightness.
func (r *ringIndicator) EnterListen() {
	r.mu.Lock()
	r.mode = ringListen
	r.mu.Unlock()
}

// Level updates the measured capture level. It never changes the phase: while
// the reply plays the microphone is still open for a follow-up, and its room
// level must not repaint the speaking/thinking indication.
func (r *ringIndicator) Level(level float64) {
	r.mu.Lock()
	r.level = level
	r.mu.Unlock()
}

func (r *ringIndicator) Thinking() {
	r.mu.Lock()
	r.mode = ringThinking
	r.mu.Unlock()
}

func (r *ringIndicator) Speaking() {
	r.mu.Lock()
	r.mode = ringSpeaking
	r.mu.Unlock()
}

func (r *ringIndicator) Failed() {
	r.mu.Lock()
	r.mode = ringFailed
	r.mu.Unlock()
}

// Close stops rendering, releases the capture and then closes the
// presentation. The order matters: the capture owns the selection.
func (r *ringIndicator) Close() {
	r.mu.Lock()
	pres, capture, stop, done := r.pres, r.cap, r.stop, r.done
	r.pres, r.cap, r.stop, r.done = nil, nil, nil, nil
	r.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	if capture != nil {
		capture.Close()
	}
	if pres != nil {
		if err := pres.Close(); err != nil {
			r.log.Printf("indication_close: %v", err)
		}
	}
}

// watchCapture follows the router's selection. A lost selection means the
// indication is no longer valid (for example the framework's muted indicator
// took the ring); the daemon then withholds audio and ends the capture, which
// the turn sees as a capture notice. The event is logged here so the cause is
// visible.
func (r *ringIndicator) watchCapture(capture ringCapture, stop chan struct{}) {
	lost := false
	for {
		select {
		case <-stop:
			return
		case ev, ok := <-capture.Events():
			if !ok {
				return
			}
			if !ev.Selected && !lost {
				lost = true
				r.log.Printf("indication_lost reason=%s", ev.Reason)
			}
		}
	}
}

func (r *ringIndicator) render(pres ringPresentation, stop, done chan struct{}) {
	defer close(done)
	tick := time.NewTicker(ringPeriod)
	defer tick.Stop()
	var lastMode ringMode = -1
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			r.advance()
			r.mu.Lock()
			mode, level := r.mode, r.shown
			r.mu.Unlock()
			effect := "system.ring.assistant.listening"
			var params map[string]any
			switch mode {
			case ringThinking:
				effect = "system.ring.assistant.thinking"
			case ringSpeaking:
				effect = "system.ring.assistant.speaking"
			case ringFailed:
				effect = "system.ring.assistant.error"
			default:
				params = map[string]any{"level": clamp01(level)}
			}
			if mode == lastMode && mode != ringListen {
				continue
			}
			lastMode = mode
			if err := pres.Effect(effect, params); err != nil {
				// The stream can end under us (daemon shutdown, mute, app stop);
				// the turn's own teardown reports the reason.
				return
			}
		}
	}
}

// advance smooths the level: fast attack so speech is visible immediately, slow
// release so the ring does not flicker between syllables.
func (r *ringIndicator) advance() {
	r.mu.Lock()
	defer r.mu.Unlock()
	const attack, release = 0.6, 0.18
	if r.level > r.shown {
		r.shown += (r.level - r.shown) * attack
	} else {
		r.shown += (r.level - r.shown) * release
	}
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
