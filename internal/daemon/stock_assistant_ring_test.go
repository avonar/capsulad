package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"capsulad/internal/backend"
	"capsulad/internal/backend/profile"
	"capsulad/internal/ids"
	"capsulad/internal/presentations"
	"capsulad/internal/presets"
)

func writeStockFrames(t *testing.T, dir, name string, frames []map[string]any) string {
	t.Helper()
	data, err := json.Marshal(frames)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func timedRingFrames(entries int, duration float64, color string) []map[string]any {
	colors := make([]string, entries)
	for i := range colors {
		colors[i] = color
	}
	return []map[string]any{
		{"duration": duration, "colors": colors},
		{"duration": duration, "colors": colors},
	}
}

// TestLoadStockAssistantRingsMiniIntroAndPalette exercises the profile-driven
// wiring a consumer sees: all five Mini states load, listening_start plays
// once, then listening.json selects its palette entry from the level argument.
func TestLoadStockAssistantRingsMiniIntroAndPalette(t *testing.T) {
	dir := t.TempDir()
	palette := make([]map[string]any, 51)
	for i := range palette {
		frameColors := make([]string, 12)
		for pixel := range frameColors {
			frameColors[pixel] = fmt.Sprintf("#0001%02x", i)
		}
		palette[i] = map[string]any{"duration": 0, "colors": frameColors}
	}
	black := make([]string, 12)
	green := make([]string, 12)
	for i := range black {
		black[i] = "#000000"
		green[i] = "#00ff00"
	}
	led := profile.RK3308Rev4Stock.LED
	led.StockAssistantListening = writeStockFrames(t, dir, "listening.json", palette)
	led.StockAssistantListeningStart = writeStockFrames(t, dir, "listening_start.json", []map[string]any{
		{"duration": 0.05, "colors": black},
		{"duration": 0.05, "colors": green},
	})
	led.StockAssistantReady = writeStockFrames(t, dir, "ready.json", timedRingFrames(12, 0.05, "#002000"))
	led.StockAssistantThinking = writeStockFrames(t, dir, "thinking_loop.json", timedRingFrames(12, 0.05, "#000020"))
	led.StockAssistantSpeaking = writeStockFrames(t, dir, "speaking.json", timedRingFrames(12, 0.05, "#000020"))
	led.StockAssistantError = writeStockFrames(t, dir, "speaking_error.json", timedRingFrames(12, 0.05, "#200000"))

	animations, errs := loadStockAssistantRings(led)
	if len(errs) != 0 {
		t.Fatalf("load errors: %v", errs)
	}
	if len(animations) != 5 {
		t.Fatalf("loaded %d animations, want 5", len(animations))
	}
	m := presentations.NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(animations)
	p := m.Open("light.ring.main", "app", "run", presentations.Ring)
	defer m.Close(p)
	if err := m.Update(p, presentations.RingEffect("system.ring.assistant.listening",
		presets.Params{"level": 0.5})); err != nil {
		t.Fatal(err)
	}
	start := p.LastUpdateNS()
	if px, ok := p.RenderRing(backend.RingCaps{PixelCount: 12}, start); !ok || px[0] == (backend.RGB{}) {
		t.Fatal("listening indication was not immediately visible")
	}
	if px, _ := p.RenderRing(backend.RingCaps{PixelCount: 12}, start+60000000); px[0].G != 255 {
		t.Fatalf("intro frame = %v", px)
	}
	if px, _ := p.RenderRing(backend.RingCaps{PixelCount: 12}, start+150000000); px[0].B != 25 || px[0].G != 1 {
		t.Fatalf("steady level frame = %v", px)
	}
	if px, _ := p.RenderRing(backend.RingCaps{PixelCount: 12}, start+650000000); px[0].B != 25 || px[0].G != 1 {
		t.Fatalf("intro replayed instead of steady level feedback: %v", px)
	}
}

// TestLoadStockAssistantRingsInvalidIntroKeepsPalette verifies that a broken
// optional intro does not discard a valid listening palette.
func TestLoadStockAssistantRingsInvalidIntroKeepsPalette(t *testing.T) {
	dir := t.TempDir()
	palette := make([]map[string]any, 51)
	for i := range palette {
		colors := make([]string, 12)
		for pixel := range colors {
			colors[pixel] = fmt.Sprintf("#0001%02x", i)
		}
		palette[i] = map[string]any{"duration": 0, "colors": colors}
	}
	bad := filepath.Join(dir, "listening_start.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	led := profile.RK3308Rev4Stock.LED
	led.StockAssistantListening = writeStockFrames(t, dir, "listening.json", palette)
	led.StockAssistantListeningStart = bad
	led.StockAssistantReady = ""
	led.StockAssistantThinking = ""
	led.StockAssistantSpeaking = ""
	led.StockAssistantError = ""

	animations, errs := loadStockAssistantRings(led)
	if len(errs) != 1 {
		t.Fatalf("load errors = %v, want one intro error", errs)
	}
	if animations["system.ring.assistant.listening"] == nil {
		t.Fatal("valid listening palette was discarded with the intro")
	}
	m := presentations.NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(animations)
	p := m.Open("light.ring.main", "app", "run", presentations.Ring)
	defer m.Close(p)
	if err := m.Update(p, presentations.RingEffect("system.ring.assistant.listening",
		presets.Params{"level": 1.0})); err != nil {
		t.Fatal(err)
	}
	if px, ok := p.RenderRing(backend.RingCaps{PixelCount: 12}, p.LastUpdateNS()); !ok || px[0].B != 50 {
		t.Fatalf("palette after invalid intro = %v", px)
	}
}

// TestLoadStockAssistantRingsModeConstraints keeps palette acceptance limited
// to Mini listening. A zero-duration Mini ready asset and a zero-duration Fat
// listening asset must stay invalid.
func TestLoadStockAssistantRingsModeConstraints(t *testing.T) {
	dir := t.TempDir()
	zero12 := make([]map[string]any, 2)
	for i := range zero12 {
		colors := make([]string, 12)
		for pixel := range colors {
			colors[pixel] = "#000001"
		}
		zero12[i] = map[string]any{"duration": 0, "colors": colors}
	}
	zero13 := make([]map[string]any, 2)
	for i := range zero13 {
		colors := make([]string, 13)
		for pixel := range colors {
			colors[pixel] = "#000001"
		}
		zero13[i] = map[string]any{"duration": 0, "colors": colors}
	}

	mini := profile.RK3308Rev4Stock.LED
	mini.StockAssistantListening = writeStockFrames(t, dir, "listening.json", zero12)
	mini.StockAssistantListeningStart = ""
	mini.StockAssistantReady = writeStockFrames(t, dir, "ready.json", zero12)
	mini.StockAssistantThinking = ""
	mini.StockAssistantSpeaking = ""
	mini.StockAssistantError = ""
	animations, errs := loadStockAssistantRings(mini)
	if len(errs) != 1 || animations["system.ring.assistant.ready"] != nil {
		t.Fatalf("Mini zero-duration ready acceptance: animations=%v errs=%v", animations, errs)
	}
	if animations["system.ring.assistant.listening"] == nil {
		t.Fatal("Mini listening level palette was rejected")
	}

	fat := profile.RK3308FatStock.LED
	fat.StockAssistantListening = writeStockFrames(t, dir, "fat-listening.json", zero13)
	fat.StockAssistantReady = ""
	fat.StockAssistantThinking = ""
	fat.StockAssistantSpeaking = ""
	fat.StockAssistantError = ""
	animations, errs = loadStockAssistantRings(fat)
	if len(errs) != 1 || animations["system.ring.assistant.listening"] != nil {
		t.Fatalf("Fat zero-duration listening acceptance: animations=%v errs=%v", animations, errs)
	}
}

// TestLoadStockAssistantRingsFatCompatibility keeps the Fat profile's timed
// 13-entry path intact: level updates must not select a palette entry.
func TestLoadStockAssistantRingsFatCompatibility(t *testing.T) {
	dir := t.TempDir()
	led := profile.RK3308FatStock.LED
	led.StockAssistantListening = writeStockFrames(t, dir, "listening.json", timedRingFrames(13, 0.05, "#000040"))
	led.StockAssistantReady = writeStockFrames(t, dir, "ready.json", timedRingFrames(13, 0.05, "#004000"))
	led.StockAssistantThinking = writeStockFrames(t, dir, "thinking_loop.json", timedRingFrames(13, 0.05, "#000040"))
	led.StockAssistantSpeaking = writeStockFrames(t, dir, "speaking.json", timedRingFrames(13, 0.05, "#000040"))
	led.StockAssistantError = writeStockFrames(t, dir, "speaking_error.json", timedRingFrames(13, 0.05, "#400000"))

	animations, errs := loadStockAssistantRings(led)
	if len(errs) != 0 {
		t.Fatalf("load errors: %v", errs)
	}
	if len(animations) != 5 {
		t.Fatalf("loaded %d animations, want 5", len(animations))
	}
	m := presentations.NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(animations)
	p := m.Open("light.ring.main", "app", "run", presentations.Ring)
	defer m.Close(p)
	if err := m.Update(p, presentations.RingEffect("system.ring.assistant.listening",
		presets.Params{"level": 1.0})); err != nil {
		t.Fatal(err)
	}
	px, ok := p.RenderRing(backend.RingCaps{PixelCount: 12}, p.LastUpdateNS())
	if !ok || px[0].B != 64 {
		t.Fatalf("Fat timed listening frame = %v", px)
	}
	for pixel := 1; pixel < 12; pixel++ {
		if px[pixel].B != 64 {
			t.Fatalf("Fat frame pixel %d = %v", pixel, px[pixel])
		}
	}
}