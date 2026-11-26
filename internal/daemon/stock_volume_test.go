package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
)

func TestStockVolumeFrameMapping(t *testing.T) {
	colors := make([]string, 13)
	for i := range colors { colors[i] = fmt.Sprintf("#%02x%02x%02x", i+1, i+21, i+41) }
	data, err := json.Marshal([]stockVolumeFrame{{Colors: colors}})
	if err != nil { t.Fatal(err) }
	path := filepath.Join(t.TempDir(), "frames.json")
	if err := os.WriteFile(path, data, 0600); err != nil { t.Fatal(err) }
	frames, _, err := loadStockVolumeFrames(path, 1)
	if err != nil { t.Fatal(err) }
	// Entries 0–11 describe ring progress; the wrap companion is omitted.
	for pixel, entry := range [...]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11} {
		want := backend.RGB{R: uint8(entry + 1), G: uint8(entry + 21), B: uint8(entry + 41)}
		if got := frames[0][pixel]; got != want { t.Errorf("pixel %d = %+v, want %+v (asset entry %d)", pixel, got, want, entry) }
	}
}

func TestStockVolumeTargetAndLifetime(t *testing.T) {
	a := &stockVolumeAnimation{volume: make([][12]backend.RGB, 360), mute: make([][12]backend.RGB, 51)}
	a.muteTimes = make([]time.Duration, 51)
	for i := range a.muteTimes { a.muteTimes[i] = time.Duration(i) * 16600 * time.Microsecond }
	for i := range a.volume { a.volume[i][0] = backend.RGB{R: uint8(i / 2)} }
	frame, ok := a.frame(50, 330*time.Millisecond)
	if !ok || frame[0].R != 89 { t.Fatalf("50%% frame = %+v, %v", frame[0], ok) }
	if _, ok := a.frame(50, 1330*time.Millisecond); ok { t.Fatal("volume frame survived fade") }
	if _, ok := a.frame(0, 51*16600*time.Microsecond); ok { t.Fatal("mute frame survived animation") }
}

func TestStockVolumeRepeatPreservesFrameAndExtendsLifetime(t *testing.T) {
	a := &stockVolumeAnimation{volume: make([][12]backend.RGB, 360)}
	for i := range a.volume { a.volume[i][0].R = uint8(i / 2) }
	start := time.Unix(1, 0)
	var s stockVolumeState
	s.set(a, 50, start)
	before, ok := s.sample(a, start.Add(200*time.Millisecond))
	if !ok || before[0].R == 0 { t.Fatalf("initial fill = %+v", before[0]) }
	s.set(a, 55, start.Add(200*time.Millisecond))
	after, ok := s.sample(a, start.Add(200*time.Millisecond))
	if !ok || after != before { t.Fatalf("changed level reset visible frame: %+v -> %+v", before[0], after[0]) }
	before, _ = s.sample(a, start.Add(300*time.Millisecond))
	s.set(a, 55, start.Add(300*time.Millisecond))
	after, _ = s.sample(a, start.Add(300*time.Millisecond))
	if before != after { t.Fatalf("repeat reset visible frame: %+v -> %+v", before[0], after[0]) }
	s.set(a, 55, start.Add(750*time.Millisecond))
	if _, ok := s.sample(a, start.Add(1450*time.Millisecond)); !ok { t.Fatal("repeat did not extend lifetime") }
	if _, ok := s.sample(a, start.Add(1760*time.Millisecond)); ok { t.Fatal("refreshed indication did not expire") }
}

func TestStockVolumeCaptureExpiresAndCloses(t *testing.T) {
	const ring = "light.ring.main"
	d := feedbackTestDaemon(t, &frameworkv1.ResourceInfo{ResourceId: ring, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING})
	d.stockVolume = &stockVolumeAnimation{volume: make([][12]backend.RGB, 360)}
	d.stockVolume.volume[179][0].R = 100
	d.showStockVolumeOSD(50)
	if d.osdPres == nil || d.osdCapture == "" || d.osdTimer != nil { t.Fatal("stock capture not initialized or started a timer") }
	pres := d.osdPres
	start := d.stockVolumeState.start
	d.advanceStockVolume(start.Add(330 * time.Millisecond))
	var frame [12]backend.RGB
	if !d.stockVolumePixels(pres.ID, &frame) || frame[0].R != 100 { t.Fatalf("rendered frame = %+v", frame[0]) }
	d.advanceStockVolume(start.Add(1330 * time.Millisecond))
	if d.osdPres != nil || d.osdCapture != "" { t.Fatal("expired stock capture survived") }
	d.showStockVolumeOSD(50)
	d.hideVolumeOSD()
	if d.stockVolumeState.active || d.osdPres != nil || d.osdCapture != "" { t.Fatal("shutdown cleanup left stock capture") }
}

// Set CAPSULAD_STOCK_LED_DIR to a locally extracted vendor image to check the
// actual tables without distributing them as test fixtures.
func TestStockVolumeExtractedAssets(t *testing.T) {
	dir := os.Getenv("CAPSULAD_STOCK_LED_DIR")
	if dir == "" {
		t.Skip("stock LED assets not supplied")
	}
	a, err := loadStockVolumeAnimation(filepath.Join(dir, "volume.json"), filepath.Join(dir, "volume_mute.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Frame 3's leading entry 0, not its dimmer wrap companion 12,
	// must reach pixel 0 (channels 10–12).
	low, ok := a.frame(1, 330*time.Millisecond)
	if !ok || low[0] != (backend.RGB{G: 0x46, B: 0x3c}) || low[9] != (backend.RGB{}) {
		t.Fatalf("1%% stock pixels 0 and 9 = %+v, %+v, active=%v", low[0], low[9], ok)
	}
	// Sample the advancing front throughout the table, including entry 8,
	// which the stock hardware table sends to the separate indicator.
	for _, tc := range []struct{ frame, pixel int; color backend.RGB }{
		{35, 1, backend.RGB{G: 0x5b, B: 0x4b}},
		{71, 2, backend.RGB{R: 0x04, G: 0x9a, B: 0x5a}},
		{110, 3, backend.RGB{R: 0x0b, G: 0xd5, B: 0x41}},
		{130, 4, backend.RGB{R: 0x0a, G: 0x88, B: 0x16}},
		{179, 5, backend.RGB{R: 0x57, G: 0xcb}},
		{210, 6, backend.RGB{R: 0xa0, G: 0xaf}},
		{220, 7, backend.RGB{R: 0x6e, G: 0x64, B: 0x03}},
		{240, 8, backend.RGB{R: 0x09, G: 0x07, B: 0x02}},
		{270, 9, backend.RGB{R: 0x10, G: 0x09, B: 0x02}},
		{300, 10, backend.RGB{R: 0x15, G: 0x09, B: 0x03}},
		{330, 11, backend.RGB{R: 0x18, G: 0x08, B: 0x03}},
	} {
		if got := a.volume[tc.frame][tc.pixel]; got != tc.color {
			t.Errorf("frame %d pixel %d = %+v, want %+v", tc.frame, tc.pixel, got, tc.color)
		}
	}
	frame, ok := a.frame(50, 330*time.Millisecond)
	if !ok || frame[0] != (backend.RGB{R: 0x57, G: 0xcb}) {
		t.Fatalf("50%% stock pixel 0 = %+v, active=%v", frame[0], ok)
	}
	mute, ok := a.frame(0, 415*time.Millisecond)
	if !ok || mute[0] != (backend.RGB{G: 0x54, B: 0x48}) {
		t.Fatalf("stock mute pixel 0 = %+v, active=%v", mute[0], ok)
	}
}
