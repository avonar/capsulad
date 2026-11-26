package daemon

import (
	"errors"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/presentations"
	"capsulad/internal/presets"
	"capsulad/internal/routing"
)

func TestMicrophoneIndicationRequiresLitContent(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	for _, tc := range []struct {
		name     string
		resource string
		kind     presentations.Kind
		content  presentations.Content
		visible  bool
	}{
		{"blank ring", "light.ring.main", presentations.Ring, presentations.Blank(), false},
		{"black ring", "light.ring.main", presentations.Ring, presentations.RingFrame([]backend.RGB{{}}), false},
		{"lit ring", "light.ring.main", presentations.Ring, presentations.RingFrame([]backend.RGB{{G: 100}}), true},
		{"invisible effect", "light.ring.main", presentations.Ring, presentations.RingEffect("system.ring.pulse", mustParams("system.ring.pulse", presets.Params{"speed": 1.0, "color": backend.RGB{}, "min_intensity": 0.0})), false},
		{"pulse dark phase", "light.ring.main", presentations.Ring, presentations.RingEffect("system.ring.pulse", mustParams("system.ring.pulse", presets.Params{"speed": 1.0, "color": backend.RGB{B: 255}, "min_intensity": 0.0})), true},
		{"blank segment", "display.segment.front", presentations.Segment, presentations.Blank(), false},
		{"black segment", "display.segment.front", presentations.Segment, presentations.SegmentFrame([]uint16{0, 0, 0, 0}, false), false},
		{"lit segment", "display.segment.front", presentations.Segment, presentations.SegmentFrame([]uint16{1, 0, 0, 0}, false), true},
		{"lit colon", "display.segment.front", presentations.Segment, presentations.SegmentFrame([]uint16{0, 0, 0, 0}, true), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := d.pres.Open(tc.resource, "test.indication", "indication-run", tc.kind)
			defer d.pres.Close(p)
			if err := d.pres.Update(p, tc.content); err != nil {
				t.Fatal(err)
			}
			if _, err := d.router.Acquire(tc.resource, p.AppID, p.RunID, p.ID, routing.TouchNone); err != nil {
				t.Fatal(err)
			}
			if got := d.indicationActive(p.AppID); got != tc.visible {
				t.Fatalf("indication active = %v, want %v", got, tc.visible)
			}
		})
	}
}

type fatIndicationBackend struct {
	backend.Backend
	ring backend.RingDevice
}

func (b fatIndicationBackend) Platform() backend.Platform { return backend.PlatformFatCapsulaStock }
func (b fatIndicationBackend) Ring() backend.RingDevice   { return b.ring }

type fatIndicationRing struct {
	visible bool
	err     error
	entered chan struct{}
	release chan struct{}
}

func (r *fatIndicationRing) Caps() backend.RingCaps { return backend.RingCaps{PixelCount: 1} }
func (r *fatIndicationRing) ResourceID() string     { return "light.ring.main" }
func (r *fatIndicationRing) WriteRing(f backend.RingFrame) error {
	_, err := r.WriteRingVisible(f)
	return err
}
func (r *fatIndicationRing) WriteRingVisible(backend.RingFrame) (bool, error) {
	if r.entered != nil {
		close(r.entered)
		<-r.release
	}
	return r.visible, r.err
}

func TestFatIndicationRequiresCurrentSuccessfulNonzeroSubmission(t *testing.T) {
	const resource = "light.ring.main"
	d := feedbackTestDaemon(t, &frameworkv1.ResourceInfo{
		ResourceId: resource, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING,
	})
	ring := &fatIndicationRing{visible: true}
	d.dev = fatIndicationBackend{ring: ring}
	d.user = mustUserStore(t, d.logs)
	p := d.pres.Open(resource, "capture.app", "run", presentations.Ring)
	if err := d.pres.Update(p, presentations.RingFrame([]backend.RGB{{R: 1}})); err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Acquire(resource, p.AppID, p.RunID, p.ID, routing.TouchNone); err != nil {
		t.Fatal(err)
	}
	sel := d.router.Current(resource)
	b, present := d.effectiveBrightness(resource)
	if !present {
		b = 1
	}
	submission := ringSubmission{resource: resource, presentation: p.ID, capture: sel.SelectedCaptureID, updateNS: p.LastUpdateNS(), brightness: b}
	frame := backend.RingFrame{Pixels: []backend.RGB{{R: 1}}, Brightness: b}
	check := func(want bool) {
		t.Helper()
		if got := d.indicationActive(p.AppID); got != want {
			t.Fatalf("indication active = %v, want %v", got, want)
		}
	}
	check(false)
	if err := d.ringSubmission.writeFatRing(ring, frame, submission); err != nil {
		t.Fatal(err)
	}
	check(true)

	// A failed write must revoke an earlier successful submission.
	ring.err = errors.New("write failed")
	if err := d.ringSubmission.writeFatRing(ring, frame, submission); err == nil {
		t.Fatal("expected write failure")
	}
	check(false)

	// The driver can accept a frame whose scaled channels all round to zero.
	ring.err, ring.visible = nil, false
	if err := d.ringSubmission.writeFatRing(ring, frame, submission); err != nil {
		t.Fatal(err)
	}
	check(false)
	ring.visible = true
	if err := d.ringSubmission.writeFatRing(ring, frame, submission); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := d.pres.Update(p, presentations.RingFrame([]backend.RGB{{G: 1}})); err != nil {
		t.Fatal(err)
	}
	check(false)

	// A blocked hardware write must not hold up admission or delivery checks.
	ring.entered, ring.release = make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		_ = d.ringSubmission.writeFatRing(ring, frame, submission)
		close(done)
	}()
	<-ring.entered
	checked := make(chan bool, 1)
	go func() { checked <- d.indicationActive(p.AppID) }()
	select {
	case active := <-checked:
		if active {
			t.Error("indication active during blocked write")
		}
	case <-time.After(time.Second):
		t.Error("indication check blocked on hardware write")
	}
	close(ring.release)
	<-done
}
