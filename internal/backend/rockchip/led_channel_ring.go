package rockchip

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"capsulad/internal/backend"
)

// channelRing is the Fat Capsula's IS31FL3236 LED-class ring. Channels are
// clockwise G/R/B triplets; framework pixel zero starts at channel 10. The
// separate AW2013 indicator on channels 37–39 is never touched here.
type channelRing struct {
	mu       sync.Mutex
	paths    [36]string
	procPath string
	claimed  bool
}

func openChannelRing(cfg Config) (*channelRing, error) {
	if cfg.LEDWS2812Channels != 36 || cfg.LEDWS2812Pixels != 12 {
		return nil, fmt.Errorf("unsupported channel ring geometry %d channels, %d pixels", cfg.LEDWS2812Channels, cfg.LEDWS2812Pixels)
	}
	r := &channelRing{procPath: filepath.Join(cfg.RootPrefix, "/proc")}
	for i := range r.paths {
		dir := filepath.Join(cfg.RootPrefix, cfg.LEDSysfsClassDir, cfg.LEDRingChannelPrefix+strconv.Itoa(i+1))
		r.paths[i] = filepath.Join(dir, "brightness")
		if info, err := os.Stat(r.paths[i]); err != nil {
			return nil, fmt.Errorf("channel %d: %w", i+1, err)
		} else if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("channel %d brightness is not a file", i+1)
		}
	}
	return r, nil
}

// claim waits for the stock writers to exit before disabling LED triggers.
// Treat unreadable process information as an unsafe ownership state.
func (r *channelRing) claim() error {
	entries, err := os.ReadDir(r.procPath)
	if err != nil {
		return fmt.Errorf("check ring ownership: %w", err)
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join(r.procPath, entry.Name())
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if os.IsNotExist(err) {
			if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("check ring owner %s: %w", entry.Name(), err)
		}
		if isVendorLEDProcess(strings.TrimSpace(string(comm))) {
			return fmt.Errorf("ring owned by vendor process %s", strings.TrimSpace(string(comm)))
		}
		cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if os.IsNotExist(err) {
			if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("check ring owner %s: %w", entry.Name(), err)
		}
		for _, arg := range strings.Split(string(cmdline), "\x00") {
			if isVendorLEDProcess(strings.TrimPrefix(filepath.Base(arg), "-")) {
				return fmt.Errorf("ring owned by vendor process %s", filepath.Base(arg))
			}
		}
	}
	for _, path := range r.paths {
		trigger := filepath.Join(filepath.Dir(path), "trigger")
		if _, err := os.Stat(trigger); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("inspect ring trigger: %w", err)
		}
		if err := os.WriteFile(trigger, []byte("none"), 0o644); err != nil {
			return fmt.Errorf("claim ring trigger: %w", err)
		}
	}
	return nil
}

func isVendorLEDProcess(name string) bool {
	return name == "voice-agent" || name == "sysmon"
}

func (r *channelRing) Caps() backend.RingCaps {
	return backend.RingCaps{PixelCount: 12, SupportsRGB: true}
}

func (r *channelRing) ResourceID() string { return "light.ring.main" }

func (r *channelRing) WriteRing(frame backend.RingFrame) error {
	_, err := r.WriteRingVisible(frame)
	return err
}

// WriteRingVisible reports whether the successfully submitted frame contains
// any nonzero physical channel after brightness quantization.
func (r *channelRing) WriteRingVisible(frame backend.RingFrame) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.claimed {
		if err := r.claim(); err != nil {
			return false, err
		}
		r.claimed = true
	}
	level := frame.Brightness
	if level < 0 || level > 1 {
		level = 1
	}
	visible := false
	for i := range 12 {
		var pixel backend.RGB
		if i < len(frame.Pixels) {
			pixel = frame.Pixels[i]
		}
		start := ((i + 3) % 12) * 3
		for component, value := range [3]uint8{pixel.G, pixel.R, pixel.B} {
			path := r.paths[start+component]
			brightness := int(float64(value) * level)
			if err := os.WriteFile(path, []byte(strconv.Itoa(brightness)), 0o644); err != nil {
				return false, fmt.Errorf("write ring channel %d: %w", start+component+1, err)
			}
			visible = visible || brightness != 0
		}
	}
	return visible, nil
}
