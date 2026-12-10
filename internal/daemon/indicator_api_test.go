package daemon

import (
	"context"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/presentations"
	"capsulad/internal/routing"
	"capsulad/internal/settings"
)

const indicatorResource = "light.indicator.top"

func simulatorOf(t *testing.T, d *Daemon) *backend.Simulator {
	t.Helper()
	sim, ok := d.dev.(*backend.Simulator)
	if !ok {
		t.Fatalf("backend is %T, want simulator", d.dev)
	}
	return sim
}

func TestIndicatorResourceIsCaptureOnly(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	info := d.resources[indicatorResource]
	if info == nil {
		t.Fatal("indicator resource is not registered")
	}
	if info.Kind != frameworkv1.ResourceKind_RESOURCE_INDICATOR {
		t.Fatalf("kind = %v, want indicator", info.Kind)
	}
	if info.Routing != frameworkv1.ResourceRouting_ROUTING_CAPTURE_ONLY {
		t.Fatalf("routing = %v, want capture-only", info.Routing)
	}
	if info.GetIndicator() == nil || !info.GetIndicator().GetSupportsRgb() {
		t.Fatalf("indicator capabilities = %v", info.GetIndicator())
	}
	if d.ringResourceID() == "" {
		t.Fatal("ring resource missing")
	}
}

func TestIndicatorSystemPresentationWritesColor(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	pres, err := d.openAppPresentation(routing.SystemAppID, "", indicatorResource)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.updateAppPresentation(routing.SystemAppID, "", pres, presentations.IndicatorFrame(backend.RGB{R: 12, G: 34, B: 56})); err != nil {
		t.Fatal(err)
	}
	if _, err := d.acquireAppCapture(routing.SystemAppID, "", indicatorResource, pres.ID, routing.TouchNone, false); err != nil {
		t.Fatal(err)
	}
	sim := simulatorOf(t, d)
	waitFor(t, 5*time.Second, "indicator colour", func() bool {
		return sim.IndicatorSnapshot().Color == (backend.RGB{R: 12, G: 34, B: 56})
	})
}

func TestRingAppExtensionMirrorsExtraPixel(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	d.builtins.ring.applySettings(0, []settings.AppSettingView{
		{Key: "effect", Value: `"static"`, HasValue: true},
		{Key: "palette", Value: `"#336699"`, HasValue: true},
		{Key: "brightness", Value: "1", HasValue: true},
		{Key: "extend_to_indicator", Value: "true", HasValue: true},
	})
	sim := simulatorOf(t, d)
	waitFor(t, 5*time.Second, "indicator mirrors the ring", func() bool {
		return sim.IndicatorSnapshot().Color == (backend.RGB{R: 0x33, G: 0x66, B: 0x99})
	})
	d.builtins.ring.applySettings(0, []settings.AppSettingView{
		{Key: "extend_to_indicator", Value: "false", HasValue: true},
	})
	waitFor(t, 5*time.Second, "indicator clears when extension is off", func() bool {
		return sim.IndicatorSnapshot().Color == (backend.RGB{})
	})
}

func TestMicMuteLightsIndicatorRedAndReleases(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	d.startMicIndicator()
	sim := simulatorOf(t, d)
	waitFor(t, 5*time.Second, "red mute indication", func() bool {
		return sim.IndicatorSnapshot().Color == (backend.RGB{R: 255})
	})
	d.indicatorMu.Lock()
	d.releaseMicIndicatorLocked("test")
	d.indicatorMu.Unlock()
	waitFor(t, 5*time.Second, "mute indication released", func() bool {
		return sim.IndicatorSnapshot().Color == (backend.RGB{})
	})
}

func TestIndicatorFrameConversion(t *testing.T) {
	content, err := contentFromProto(&frameworkv1.PresentationFrame{
		Payload: &frameworkv1.PresentationFrame_Indicator{Indicator: &frameworkv1.IndicatorFrame{
			Color: &frameworkv1.RgbPixel{Red: 300, Green: 7, Blue: 8},
		}},
	}, presentations.Indicator)
	if err != nil {
		t.Fatal(err)
	}
	if content.Type != presentations.ContentIndicatorFrame || content.Color != (backend.RGB{R: 255, G: 7, B: 8}) {
		t.Fatalf("content = %+v", content)
	}
	if _, err := contentFromProto(&frameworkv1.PresentationFrame{
		Payload: &frameworkv1.PresentationFrame_Indicator{Indicator: &frameworkv1.IndicatorFrame{}},
	}, presentations.Ring); err == nil {
		t.Fatal("indicator frame accepted on a ring presentation")
	}
}

func TestIndicatorHasNoPresets(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	svc := &presentationService{d: d}
	resp, err := svc.ListPresets(context.Background(), &frameworkv1.ListPresentationPresetsRequest{
		ResourceId: indicatorResource,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetPresets()) != 0 {
		t.Fatalf("indicator presets = %v", resp.GetPresets())
	}
}
