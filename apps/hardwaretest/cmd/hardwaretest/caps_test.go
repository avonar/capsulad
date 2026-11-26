package main

import (
	"fmt"
	"testing"

	"capsulad/sdk/capsulad"
)

func TestCapabilitySelection(t *testing.T) {
	resources := []resourceInfo{
		{ResourceID: segmentResource, Kind: "RESOURCE_SEGMENT_DISPLAY", Available: true, Segment: &segmentCaps{DigitCount: 4}},
		{ResourceID: ringResource, Kind: "RESOURCE_LED_RING", Available: true, Ring: &ringCaps{PixelCount: 12}},
		{ResourceID: touchResource, Kind: "RESOURCE_TOUCH", Available: true, Touch: &touchCaps{FullPanel: true}},
	}
	if !hasSegment(findResource(resources, segmentResource, "RESOURCE_SEGMENT_DISPLAY")) {
		t.Fatal("Mini segment should be available")
	}
	if !hasRing(findResource(resources, ringResource, "RESOURCE_LED_RING")) {
		t.Fatal("Mini ring should be available")
	}
	if !hasTouch(findResource(resources, touchResource, "RESOURCE_TOUCH")) {
		t.Fatal("Mini touch should be available")
	}

	fat := []resourceInfo{
		{ResourceID: ringResource, Kind: "RESOURCE_LED_RING", Available: true, Ring: &ringCaps{PixelCount: 24, SupportsRGB: true}},
		{ResourceID: touchResource, Kind: "RESOURCE_TOUCH", Available: true, Touch: &touchCaps{FullPanel: true}},
	}
	if hasSegment(findResource(fat, segmentResource, "RESOURCE_SEGMENT_DISPLAY")) {
		t.Fatal("Fat segment should be skipped")
	}
	if !hasRing(findResource(fat, ringResource, "RESOURCE_LED_RING")) {
		t.Fatal("Fat ring should be available")
	}
	if !hasTouch(findResource(fat, touchResource, "RESOURCE_TOUCH")) {
		t.Fatal("Fat touch should be available")
	}
}

func TestReportToneFailureWithoutRing(t *testing.T) {
	a := &app{}
	a.reportToneFailure("microphone capture unavailable: %v", fmt.Errorf("denied"))
	if !a.redStart.IsZero() || !a.redUntil.IsZero() {
		t.Fatal("failure indicator state changed without a ring")
	}
}

func TestMuteModeAndSafety(t *testing.T) {
	for _, tc := range []struct {
		values []appSettingState
		want bool
		bad bool
	}{
		{nil, false, false},
		{[]appSettingState{{Key: "mute_observe", ValueJSON: "false", HasValue: true}}, false, false},
		{[]appSettingState{{Key: "mute_observe", ValueJSON: "true", HasValue: true}}, true, false},
		{[]appSettingState{{Key: "mute_observe", ValueJSON: "invalid", HasValue: true}}, false, true},
	} {
		got, err := muteObservation(tc.values)
		if got != tc.want || (err != nil) != tc.bad {
			t.Fatalf("settings %+v: got %v, %v", tc.values, got, err)
		}
	}
	for _, tc := range []struct {
		state capsulad.AudioState
		allowed bool
	}{
		{capsulad.AudioState{}, true},
		{capsulad.AudioState{MicrophoneMuted: true}, false},
		{capsulad.AudioState{MicrophoneMuteIsHardware: true}, false},
	} {
		if muteAllowed(tc.state) != tc.allowed {
			t.Fatalf("state %+v: wrong safety decision", tc.state)
		}
	}
	if selectedCapture(capsulad.CaptureInfo{}) || !selectedCapture(capsulad.CaptureInfo{Selected: true}) {
		t.Fatal("capture selection not enforced")
	}
}