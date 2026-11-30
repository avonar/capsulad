package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/presentations"
	"capsulad/internal/routing"
)

func writeStockVolumeJSON(t *testing.T, name string, frames any) string {
	t.Helper()
	data, err := json.Marshal(frames)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStockVolumeFrameMapping(t *testing.T) {
	colors := make([]string, 13)
	for i := range colors {
		colors[i] = fmt.Sprintf("#%02x%02x%02x", i+1, i+21, i+41)
	}
	path := writeStockVolumeJSON(t, "frames.json", []map[string]any{{"seconds": 0.0, "colors": colors}})
	frames, _, err := loadStockVolumeFrames(path, stockVolumeLayout{frames: 1, entries: 13, mapping: stockVolumeRingMapping[:]})
	if err != nil {
		t.Fatal(err)
	}
	// Entries 0–11 map in order to logical pixels; the wrap companion 12 is
	// omitted. Volume tables do not use the assistant ring's channel table.
	for pixel := range 12 {
		want := backend.RGB{R: uint8(pixel + 1), G: uint8(pixel + 21), B: uint8(pixel + 41)}
		if got := frames[0][pixel]; got != want {
			t.Errorf("pixel %d = %+v, want %+v (asset entry %d)", pixel, got, want, pixel)
		}
	}

	mini := make([]string, 12)
	for i := range mini {
		mini[i] = fmt.Sprintf("#%02x%02x00", i+1, 16-i)
	}
	path = writeStockVolumeJSON(t, "mini.json", []map[string]any{{"duration": 16.6, "colors": mini}})
	frames, _, err = loadStockVolumeFrames(path, stockVolumeLayout{frames: 1, entries: 12, mapping: stockVolumeMiniMapping[:], durations: true})
	if err != nil {
		t.Fatal(err)
	}
	for pixel := range 12 {
		want := backend.RGB{R: uint8(pixel + 1), G: uint8(16 - pixel)}
		if got := frames[0][pixel]; got != want {
			t.Errorf("Mini pixel %d = %+v, want %+v", pixel, got, want)
		}
	}
}

func TestStockVolumeMiniLoader(t *testing.T) {
	miniVolume := func() []map[string]any {
		frames := make([]map[string]any, 101)
		for i := range frames {
			colors := make([]string, 12)
			for j := range colors {
				colors[j] = fmt.Sprintf("#%02x%02x00", i, j)
			}
			frames[i] = map[string]any{"duration": 16.6, "colors": colors}
		}
		return frames
	}
	miniMute := func() []map[string]any {
		frames := make([]map[string]any, 51)
		for i := range frames {
			colors := make([]string, 13)
			for j := range colors {
				colors[j] = "#000000"
			}
			colors[0], colors[8], colors[12] = "#00806e", "#010203", "#00806e"
			frames[i] = map[string]any{"seconds": float64(i) * 0.0166, "colors": colors}
		}
		return frames
	}
	validVolume := writeStockVolumeJSON(t, "volume.json", miniVolume())
	validMute := writeStockVolumeJSON(t, "mute.json", miniMute())
	a, err := loadStockVolumeAnimation(validVolume, validMute, 12)
	if err != nil {
		t.Fatal(err)
	}
	if !a.mini || len(a.volume) != 101 || len(a.mute) != 51 {
		t.Fatalf("Mini layout = mini %v, volume %d, mute %d", a.mini, len(a.volume), len(a.mute))
	}
	if got := a.volume[50][6]; got != (backend.RGB{R: 50, G: 6}) {
		t.Fatalf("Mini frame 50 pixel 6 = %+v", got)
	}
	// Mini mute entries are logical pixels: entry 8 reaches pixel 8 and the
	// wrap companion 12 is ignored.
	if got := a.mute[1][8]; got != (backend.RGB{R: 1, G: 2, B: 3}) {
		t.Fatalf("Mini mute pixel 8 = %+v", got)
	}
	if got := a.mute[1][0]; got != (backend.RGB{G: 0x80, B: 0x6e}) {
		t.Fatalf("Mini mute pixel 0 = %+v", got)
	}
	if got := a.mute[1][2]; got != (backend.RGB{}) {
		t.Fatalf("Mini mute invented pixel 2 = %+v", got)
	}

	cases := []struct {
		name   string
		volume []map[string]any
		mute   []map[string]any
	}{
		{"short volume", miniVolume()[:100], miniMute()},
		{"missing duration", miniVolume(), miniMute()},
		{"non-uniform duration", miniVolume(), miniMute()},
		{"short mute", miniVolume(), miniMute()[:50]},
	}
	delete(cases[1].volume[0], "duration")
	cases[2].volume[1]["duration"] = 17.0
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadStockVolumeAnimation(
				writeStockVolumeJSON(t, "bad-volume.json", tc.volume),
				writeStockVolumeJSON(t, "bad-mute.json", tc.mute), 12); err == nil {
				t.Fatal("invalid Mini assets accepted")
			}
		})
	}
	if _, err := loadStockVolumeAnimation(validVolume, validMute, 13); err == nil {
		t.Fatal("Mini table accepted as Fat")
	}
	if _, err := loadStockVolumeAnimation(validVolume, validMute, 0); err == nil {
		t.Fatal("missing profile layout accepted")
	}
}

func TestStockVolumeMiniLevelAndMute(t *testing.T) {
	a := &stockVolumeAnimation{volume: make([][12]backend.RGB, 101), mute: make([][12]backend.RGB, 51), mini: true}
	for i := range a.volume {
		a.volume[i][6].R = uint8(i)
	}
	a.muteTimes = make([]time.Duration, 51)
	for i := range a.muteTimes {
		a.muteTimes[i] = time.Duration(i) * 16600 * time.Microsecond
	}
	a.mute[25][0] = backend.RGB{G: 0x54, B: 0x48}
	for _, tc := range []struct{ pct, want int }{{1, 1}, {50, 50}, {100, 100}} {
		frame, ok := a.frame(tc.pct, 330*time.Millisecond)
		if !ok || frame[6].R != uint8(tc.want) {
			t.Fatalf("%d%% frame = %+v, active=%v", tc.pct, frame[6], ok)
		}
	}
	mute, ok := a.frame(0, 415*time.Millisecond)
	if !ok || mute[0] != (backend.RGB{G: 0x54, B: 0x48}) {
		t.Fatalf("Mini mute frame = %+v, active=%v", mute[0], ok)
	}
	if _, ok := a.frame(0, 51*16600*time.Microsecond); ok {
		t.Fatal("Mini mute frame survived its timestamps")
	}
}

func TestStockVolumeTargetAndLifetime(t *testing.T) {
	a := &stockVolumeAnimation{volume: make([][12]backend.RGB, 360), mute: make([][12]backend.RGB, 51)}
	a.muteTimes = make([]time.Duration, 51)
	for i := range a.muteTimes {
		a.muteTimes[i] = time.Duration(i) * 16600 * time.Microsecond
	}
	for i := range a.volume {
		a.volume[i][0] = backend.RGB{R: uint8(i / 2)}
	}
	frame, ok := a.frame(50, 330*time.Millisecond)
	if !ok || frame[0].R != 89 {
		t.Fatalf("50%% frame = %+v, %v", frame[0], ok)
	}
	if _, ok := a.frame(50, 1330*time.Millisecond); ok {
		t.Fatal("volume frame survived fade")
	}
	if _, ok := a.frame(0, 51*16600*time.Microsecond); ok {
		t.Fatal("mute frame survived animation")
	}
}

func TestStockVolumeRepeatPreservesFrameAndExtendsLifetime(t *testing.T) {
	a := &stockVolumeAnimation{volume: make([][12]backend.RGB, 360)}
	for i := range a.volume {
		a.volume[i][0].R = uint8(i / 2)
	}
	start := time.Unix(1, 0)
	var s stockVolumeState
	s.set(a, 50, start)
	before, ok := s.sample(a, start.Add(200*time.Millisecond))
	if !ok || before[0].R == 0 {
		t.Fatalf("initial fill = %+v", before[0])
	}
	s.set(a, 55, start.Add(200*time.Millisecond))
	after, ok := s.sample(a, start.Add(200*time.Millisecond))
	if !ok || after != before {
		t.Fatalf("changed level reset visible frame: %+v -> %+v", before[0], after[0])
	}
	before, _ = s.sample(a, start.Add(300*time.Millisecond))
	s.set(a, 55, start.Add(300*time.Millisecond))
	after, _ = s.sample(a, start.Add(300*time.Millisecond))
	if before != after {
		t.Fatalf("repeat reset visible frame: %+v -> %+v", before[0], after[0])
	}
	s.set(a, 55, start.Add(750*time.Millisecond))
	if _, ok := s.sample(a, start.Add(1450*time.Millisecond)); !ok {
		t.Fatal("repeat did not extend lifetime")
	}
	if _, ok := s.sample(a, start.Add(1760*time.Millisecond)); ok {
		t.Fatal("refreshed indication did not expire")
	}
}

func TestStockVolumeCaptureExpiresAndCloses(t *testing.T) {
	const ring = "light.ring.main"
	d := feedbackTestDaemon(t, &frameworkv1.ResourceInfo{ResourceId: ring, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING})
	d.stockVolume = &stockVolumeAnimation{volume: make([][12]backend.RGB, 360)}
	d.stockVolume.volume[179][0].R = 100
	d.showVolumeOSD(50)
	if d.osdPres == nil || d.osdCapture == "" || d.osdTimer != nil {
		t.Fatal("Fat stock capture not initialized or started a segment timer")
	}
	pres := d.osdPres
	start := d.stockVolumeState.start
	d.advanceStockVolume(start.Add(330 * time.Millisecond))
	var frame [12]backend.RGB
	if !d.stockVolumePixels(pres.ID, &frame) || frame[0].R != 100 {
		t.Fatalf("rendered frame = %+v", frame[0])
	}
	d.advanceStockVolume(start.Add(1330 * time.Millisecond))
	if d.osdPres != nil || d.osdCapture != "" {
		t.Fatal("expired Fat stock capture survived")
	}
	d.showVolumeOSD(50)
	d.hideVolumeOSD()
	if d.stockVolumeState.active || d.osdPres != nil || d.osdCapture != "" {
		t.Fatal("shutdown cleanup left Fat stock capture")
	}
}

// TestMiniStockVolumeRingAndSegmentLifecycle pins the composed ownership:
// Mini's stock ring is a background capture, the segment keeps its own 900 ms
// expiry, and the ring state machine owns its longer 1.33 s lifetime.
func TestMiniStockVolumeRingAndSegmentLifecycle(t *testing.T) {
	const ringID, segmentID = "light.ring.main", "display.segment.front"
	d := feedbackTestDaemon(t,
		&frameworkv1.ResourceInfo{ResourceId: ringID, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
		&frameworkv1.ResourceInfo{ResourceId: segmentID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY})
	d.dev = backend.NewSimulator(backend.SimulatorOptions{})
	d.stockVolume = &stockVolumeAnimation{volume: make([][12]backend.RGB, 101), mute: make([][12]backend.RGB, 51), mini: true}
	d.stockVolume.volume[50][6].R = 100
	d.showVolumeOSD(50)
	d.osdMu.Lock()
	if d.stockVolumeState.pct != 50 || d.osdRingPres == nil || d.osdRingCapture == "" ||
		d.osdPres == nil || d.osdCapture == "" || d.osdTimer == nil {
		d.osdMu.Unlock()
		t.Fatal("stock Mini ring/segment captures not opened")
	}
	ringPres, ringCapture, segmentPres := d.osdRingPres, d.osdRingCapture, d.osdPres
	start, gen := d.stockVolumeState.start, d.osdGen
	d.osdTimer.Stop()
	d.osdMu.Unlock()
	if sel := d.router.Current(ringID); sel.SelectedCaptureID != ringCapture {
		t.Fatalf("stock Mini ring not selected: %+v", sel)
	}
	cells, _, _, ok := segmentPres.RenderSegment(d.dev.Segment().Caps())
	if !ok || !slices.Equal(cells, volumeCells(50)) {
		t.Fatalf("segment = %v", cells)
	}
	d.advanceStockVolume(start.Add(330 * time.Millisecond))
	var frame [12]backend.RGB
	if !d.stockVolumePixels(ringPres.ID, &frame) || frame[6].R != 100 {
		t.Fatalf("selected backend frame = %+v", frame[6])
	}
	d.expireVolumeOSD(gen)
	d.osdMu.Lock()
	if d.osdPres != nil || d.osdCapture != "" {
		d.osdMu.Unlock()
		t.Fatal("segment expiry did not release its capture")
	}
	if d.osdRingPres != ringPres || d.osdRingCapture != ringCapture {
		d.osdMu.Unlock()
		t.Fatal("segment expiry cut the stock ring short")
	}
	d.osdMu.Unlock()
	d.advanceStockVolume(start.Add(1330 * time.Millisecond))
	d.osdMu.Lock()
	released := !d.stockVolumeState.active && d.osdRingPres == nil && d.osdRingCapture == ""
	d.osdMu.Unlock()
	if !released {
		t.Fatal("stock ring capture survived its lifetime")
	}
	if sel := d.router.Current(ringID); sel.SelectedCaptureID != "" {
		t.Fatalf("stock ring capture remains selected: %+v", sel)
	}

	// A superseding/cancelled step releases both captures and the state.
	d.showVolumeOSD(30)
	d.hideVolumeOSD()
	d.osdMu.Lock()
	cancelled := !d.stockVolumeState.active && d.osdRingPres == nil &&
		d.osdRingCapture == "" && d.osdPres == nil && d.osdCapture == ""
	d.osdMu.Unlock()
	if !cancelled {
		t.Fatal("cancelled stock Mini overlay survived")
	}

	// Zero volume uses the stock mute animation, not an empty progress ring.
	d.stockVolume.muteTimes = make([]time.Duration, 51)
	for i := range d.stockVolume.muteTimes {
		d.stockVolume.muteTimes[i] = time.Duration(i) * 16600 * time.Microsecond
	}
	d.stockVolume.mute[25][0] = backend.RGB{G: 0x54, B: 0x48}
	d.showVolumeOSD(0)
	d.osdMu.Lock()
	mutePres, muteStart := d.osdRingPres, d.stockVolumeState.start
	if d.osdTimer != nil {
		d.osdTimer.Stop()
	}
	d.osdMu.Unlock()
	d.advanceStockVolume(muteStart.Add(415 * time.Millisecond))
	var muteFrame [12]backend.RGB
	if mutePres == nil || !d.stockVolumePixels(mutePres.ID, &muteFrame) || muteFrame[0] != (backend.RGB{G: 0x54, B: 0x48}) {
		t.Fatalf("zero-volume mute frame = %+v", muteFrame[0])
	}
	d.advanceStockVolume(muteStart.Add(846600 * time.Microsecond))
	d.osdMu.Lock()
	muteReleased := !d.stockVolumeState.active && d.osdRingPres == nil
	d.osdMu.Unlock()
	if !muteReleased {
		t.Fatal("zero-volume mute indication survived")
	}
	d.hideVolumeOSD()
}

// TestMiniStockVolumeYieldsToMicrophoneAndRestoresBaseline pins that the stock
// ring stays below a captured indication, does not open during admission, and
// releases back to the configured baseline.
func TestMiniStockVolumeYieldsToMicrophoneAndRestoresBaseline(t *testing.T) {
	const ringID, segmentID = "light.ring.main", "display.segment.front"
	d := feedbackTestDaemon(t,
		&frameworkv1.ResourceInfo{ResourceId: ringID, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
		&frameworkv1.ResourceInfo{ResourceId: segmentID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY})
	d.dev = backend.NewSimulator(backend.SimulatorOptions{})
	d.stockVolume = &stockVolumeAnimation{volume: make([][12]backend.RGB, 101), mute: make([][12]backend.RGB, 51), mini: true}
	baseline := d.pres.Open(ringID, "assistant.app", "run", presentations.Ring)
	if err := d.pres.Update(baseline, presentations.RingFrame([]backend.RGB{{G: 255}})); err != nil {
		t.Fatal(err)
	}
	d.router.SetDefault(ringID, baseline.AppID)
	capture, err := d.router.Acquire(ringID, baseline.AppID, baseline.RunID, baseline.ID, routing.TouchNone)
	if err != nil {
		t.Fatal(err)
	}
	d.showVolumeOSD(45)
	d.osdMu.Lock()
	ringPres, ringCapture, segmentPres := d.osdRingPres, d.osdRingCapture, d.osdPres
	d.osdMu.Unlock()
	if ringPres == nil || ringCapture == "" || segmentPres == nil {
		t.Fatal("stock Mini overlay missing before admission")
	}
	if sel := d.router.Current(ringID); sel.SelectedCaptureID != capture.ID {
		t.Fatalf("stock Mini ring displaced the captured indication: %+v", sel)
	}
	cells, _, _, ok := segmentPres.RenderSegment(d.dev.Segment().Caps())
	if !ok || !slices.Equal(cells, volumeCells(45)) {
		t.Fatalf("segment = %v", cells)
	}
	d.beginVolumeMicAdmission()
	d.osdMu.Lock()
	yielded := d.osdRingPres == nil && d.osdRingCapture == ""
	d.osdMu.Unlock()
	if !yielded {
		t.Fatal("admission did not release the stock Mini ring")
	}
	d.showVolumeOSD(65)
	d.osdMu.Lock()
	duringAdmission := d.osdRingPres == nil && d.osdRingCapture == "" && !d.stockVolumeState.active && d.osdPres != nil
	d.osdMu.Unlock()
	if !duringAdmission {
		t.Fatal("volume step opened a ring during microphone admission")
	}
	d.endVolumeMicAdmission()
	d.hideVolumeOSD()
	d.router.Release(capture.ID, baseline.AppID, baseline.RunID)
	if sel := d.router.Current(ringID); sel.SelectedCaptureID != "" || sel.SelectedAppID != baseline.AppID {
		t.Fatalf("baseline did not resume: %+v", sel)
	}
}

// Set CAPSULAD_STOCK_LED_DIR to a locally extracted vendor image to check the
// actual tables without distributing them as test fixtures. The same variable
// accepts the 360-frame Fat image or the 101-frame Mini image.
func TestStockVolumeExtractedAssets(t *testing.T) {
	dir := os.Getenv("CAPSULAD_STOCK_LED_DIR")
	if dir == "" {
		t.Skip("stock LED assets not supplied")
	}
	volumePath, mutePath := filepath.Join(dir, "volume.json"), filepath.Join(dir, "volume_mute.json")
	data, err := os.ReadFile(volumePath)
	if err != nil {
		t.Fatal(err)
	}
	var frames []json.RawMessage
	if err := json.Unmarshal(data, &frames); err != nil {
		t.Fatal(err)
	}
	switch len(frames) {
	case 360:
		a, err := loadStockVolumeAnimation(volumePath, mutePath, 13)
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
		for _, tc := range []struct {
			frame, pixel int
			color        backend.RGB
		}{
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
	case 101:
		a, err := loadStockVolumeAnimation(volumePath, mutePath, 12)
		if err != nil {
			t.Fatal(err)
		}
		if !a.mini {
			t.Fatal("Mini asset loaded with Fat ownership")
		}
		// Entry 6 is the center pixel; frame index is the integer percent.
		low, ok := a.frame(1, 330*time.Millisecond)
		if !ok || low[6] != (backend.RGB{G: 0x17, B: 0x22}) || low[0] != (backend.RGB{G: 0x02, B: 0x04}) {
			t.Fatalf("1%% Mini pixels 6 and 0 = %+v, %+v, active=%v", low[6], low[0], ok)
		}
		mid, ok := a.frame(50, 330*time.Millisecond)
		if !ok || mid[6] != (backend.RGB{R: 0x09, G: 0x4c}) {
			t.Fatalf("50%% Mini center = %+v, active=%v", mid[6], ok)
		}
		full, ok := a.frame(100, 330*time.Millisecond)
		if !ok || full[0] != (backend.RGB{R: 0xae, G: 0x1f}) {
			t.Fatalf("100%% Mini pixel 0 = %+v, active=%v", full[0], ok)
		}
		mute, ok := a.frame(0, 415*time.Millisecond)
		if !ok || mute[0] != (backend.RGB{G: 0x54, B: 0x48}) || mute[8] != (backend.RGB{}) {
			t.Fatalf("Mini mute = pixel0 %+v pixel8 %+v, active=%v", mute[0], mute[8], ok)
		}
	default:
		t.Fatalf("%s: unexpected frame count %d", volumePath, len(frames))
	}
}