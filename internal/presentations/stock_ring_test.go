package presentations

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
)

func TestStockRingMappingAndSafety(t *testing.T) {
	colors := make([]string, 13)
	for i := range colors {
		colors[i] = fmt.Sprintf("#%02x0000", i+1)
	}
	frames := []map[string]any{{"seconds": 0.0, "colors": colors}, {"seconds": 0.1, "colors": colors}}
	write := func() string {
		data, err := json.Marshal(frames)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "listening.json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a, err := LoadStockRingAnimation(write())
	if err != nil {
		t.Fatal(err)
	}
	got, ok := a.frame(12, 0.15)
	if !ok {
		t.Fatal("frame unavailable")
	}
	for pixel, entry := range [...]int{11, 0, 1, 2, 3, 4, 5, 6, 7, 12, 9, 10} {
		if entry == 12 {
			if got[pixel].G != 13 || got[pixel].R != 0 {
				t.Fatalf("pixel %d = %v", pixel, got[pixel])
			}
		} else if got[pixel].R != uint8(entry+1) {
			t.Fatalf("pixel %d = %v", pixel, got[pixel])
		}
	}
	m := NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(map[string]*StockRingAnimation{"system.ring.assistant.listening": a})
	p := m.Open("light.ring.main", "app", "run", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", nil)); err != nil {
		t.Fatal(err)
	}
	rendered, ok := p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart+150000000)
	if !ok || rendered[0] != got[0] {
		t.Fatalf("presentation did not render stock frame: %v", rendered)
	}
	rendered, ok = p.RenderRing(backend.RingCaps{PixelCount: 8}, p.effectStart)
	if !ok || len(rendered) != 8 || rendered[0] == (backend.RGB{}) {
		t.Fatal("incompatible geometry did not fall back")
	}
	if _, ok := a.frame(8, 0); ok {
		t.Fatal("stock geometry was applied to another ring")
	}
	for i := range colors {
		colors[i] = "#000000"
	}
	dark, err := LoadStockRingAnimation(write())
	if err != nil {
		t.Fatal(err)
	}
	m.SetStockRingAnimations(map[string]*StockRingAnimation{
		"system.ring.assistant.listening": dark, "system.ring.assistant.ready": dark,
	})
	p = m.Open("light.ring.main", "app", "run2", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", nil)); err != nil {
		t.Fatal(err)
	}
	rendered, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart)
	if rendered[0] == (backend.RGB{}) {
		t.Fatal("dark listening frame was not made visible")
	}
	if err := m.Update(p, RingEffect("system.ring.assistant.ready", nil)); err != nil {
		t.Fatal(err)
	}
	rendered, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart)
	if rendered[0] != (backend.RGB{}) {
		t.Fatal("non-listening dark frame was altered")
	}
	for i := range colors {
		colors[i] = "#010000"
	}
	frames[1]["seconds"] = 0.0
	if _, err := LoadStockRingAnimation(write()); err == nil {
		t.Fatal("non-increasing timestamps accepted")
	}
	delete(frames[0], "seconds")
	delete(frames[1], "seconds")
	frames[0]["duration"], frames[1]["duration"] = 0.04, 0.08
	a, err = LoadStockRingAnimation(write())
	if err != nil {
		t.Fatal(err)
	}
	if a.period < 0.119 || a.period > 0.121 {
		t.Fatalf("duration period = %v", a.period)
	}
}

func TestEffectArgumentUpdatesPreservePhase(t *testing.T) {
	m := NewManager(ids.NewClock(), nil, nil)
	p := m.Open("light.ring.main", "app", "run", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.thinking", nil)); err != nil {
		t.Fatal(err)
	}
	start := p.effectStart
	if err := m.Update(p, RingEffect("system.ring.assistant.thinking", nil)); err != nil {
		t.Fatal(err)
	}
	if p.effectStart != start {
		t.Fatal("same effect restarted its phase")
	}
	px, ok := p.RenderRing(backend.RingCaps{PixelCount: 8}, start+500000000)
	if !ok || len(px) != 8 {
		t.Fatalf("missing rendered frame: %v", px)
	}
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", nil)); err != nil {
		t.Fatal(err)
	}
	if p.effectStart < start {
		t.Fatal("effect clock moved backwards")
	}
	px, ok = p.RenderRing(backend.RingCaps{PixelCount: 8}, p.effectStart)
	if !ok || px[0] == (backend.RGB{}) {
		t.Fatal("fallback listening is not visible")
	}
}
