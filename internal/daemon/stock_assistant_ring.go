package daemon

import (
	"fmt"

	"capsulad/internal/backend/profile"
	"capsulad/internal/presentations"
)

// stockAssistantRingAsset is one optional stock assistant ring file. The
// presentation preset IDs are the framework's stable names, not vendor names.
type stockAssistantRingAsset struct {
	id   string
	path string
}

func stockAssistantRingAssets(led profile.LED) []stockAssistantRingAsset {
	return []stockAssistantRingAsset{
		{"system.ring.assistant.listening", led.StockAssistantListening},
		{"system.ring.assistant.ready", led.StockAssistantReady},
		{"system.ring.assistant.thinking", led.StockAssistantThinking},
		{"system.ring.assistant.speaking", led.StockAssistantSpeaking},
		{"system.ring.assistant.error", led.StockAssistantError},
	}
}

// loadStockAssistantRings loads the optional profile assets once at startup.
// Missing entries stay absent so the presentation manager uses the framework
// fallback. Errors are returned for logging; one bad asset does not disable
// the others. The Mini listening intro is attached only to a successfully
// loaded listening palette.
func loadStockAssistantRings(led profile.LED) (map[string]*presentations.StockRingAnimation, []error) {
	animations := make(map[string]*presentations.StockRingAnimation)
	var errs []error
	entries := led.StockAssistantFrameEntries
	for _, asset := range stockAssistantRingAssets(led) {
		if asset.path == "" {
			continue
		}
		opts := presentations.StockRingOptions{Entries: entries}
		// Only Mini's listening asset is a zero-duration level palette. The
		// same shape in any other state (or on Fat) stays invalid.
		opts.AllowLevelPalette = entries == 12 && asset.id == "system.ring.assistant.listening"
		animation, err := presentations.LoadStockRingAnimation(asset.path, opts)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", asset.id, err))
			continue
		}
		animations[asset.id] = animation
	}
	if led.StockAssistantListeningStart != "" {
		if listening := animations["system.ring.assistant.listening"]; listening != nil {
			intro, err := presentations.LoadStockRingAnimation(led.StockAssistantListeningStart,
				presentations.StockRingOptions{Entries: entries})
			if err != nil {
				errs = append(errs, fmt.Errorf("system.ring.assistant.listening intro: %w", err))
			} else if err := listening.SetIntro(intro); err != nil {
				errs = append(errs, fmt.Errorf("system.ring.assistant.listening intro: %w", err))
			}
		}
	}
	return animations, errs
}