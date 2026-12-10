package rockchip

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"capsulad/internal/backend"
)

// channelIndicator is the Fat Capsula's separate AW2013 RGB indicator driven
// through the public LED class interface. Profile channels are ordered red,
// green, blue; each is a 1-based ledN under /sys/class/leds.
type channelIndicator struct {
	mu       sync.Mutex
	paths    [3]string
	files    [3]channelFile
	accepted [3]int
	syncedAt time.Time
	procPath string
	claimed  bool
	now      func() time.Time
	open     func(path string) (channelFile, error)
}

func openChannelIndicator(cfg Config) (*channelIndicator, error) {
	if cfg.LEDIndicatorPrefix == "" {
		return nil, fmt.Errorf("no indicator channel prefix")
	}
	ind := &channelIndicator{procPath: filepath.Join(cfg.RootPrefix, "/proc"), now: time.Now, open: openChannelFile}
	for i, channel := range cfg.LEDIndicatorChannels {
		if channel <= 0 {
			return nil, fmt.Errorf("indicator channel %d is unset", i)
		}
		dir := filepath.Join(cfg.RootPrefix, cfg.LEDSysfsClassDir, cfg.LEDIndicatorPrefix+strconv.Itoa(channel))
		ind.paths[i] = filepath.Join(dir, "brightness")
		if info, err := os.Stat(ind.paths[i]); err != nil {
			return nil, fmt.Errorf("indicator channel %d: %w", channel, err)
		} else if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("indicator channel %d brightness is not a file", channel)
		}
	}
	ind.invalidateLocked()
	return ind, nil
}

// claim waits for the stock writers to exit before disabling LED triggers.
// Unreadable process information is treated as an unsafe ownership state.
func (i *channelIndicator) claim() error {
	entries, err := os.ReadDir(i.procPath)
	if err != nil {
		return fmt.Errorf("check indicator ownership: %w", err)
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join(i.procPath, entry.Name())
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if os.IsNotExist(err) {
			if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("check indicator owner %s: %w", entry.Name(), err)
		}
		if isVendorLEDProcess(strings.TrimSpace(string(comm))) {
			return fmt.Errorf("indicator owned by vendor process %s", strings.TrimSpace(string(comm)))
		}
		cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if os.IsNotExist(err) {
			if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("check indicator owner %s: %w", entry.Name(), err)
		}
		for _, arg := range strings.Split(string(cmdline), "\x00") {
			if isVendorLEDProcess(strings.TrimPrefix(filepath.Base(arg), "-")) {
				return fmt.Errorf("indicator owned by vendor process %s", filepath.Base(arg))
			}
		}
	}
	for _, path := range i.paths {
		trigger := filepath.Join(filepath.Dir(path), "trigger")
		if _, err := os.Stat(trigger); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("inspect indicator trigger: %w", err)
		}
		if err := os.WriteFile(trigger, []byte("none"), 0o644); err != nil {
			return fmt.Errorf("claim indicator trigger: %w", err)
		}
	}
	return nil
}

func (i *channelIndicator) Caps() backend.IndicatorCaps {
	return backend.IndicatorCaps{SupportsRGB: true}
}

func (i *channelIndicator) ResourceID() string { return "light.indicator.top" }

func (i *channelIndicator) WriteIndicator(frame backend.IndicatorFrame) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.claimed {
		if err := i.claim(); err != nil {
			return err
		}
		i.claimed = true
	}
	if now := i.now(); now.Sub(i.syncedAt) >= channelRingResync {
		i.invalidateLocked()
		i.syncedAt = now
	}
	level := frame.Brightness
	if level < 0 || level > 1 {
		level = 1
	}
	var buf [8]byte
	for component, value := range [3]uint8{frame.Color.R, frame.Color.G, frame.Color.B} {
		brightness := int(float64(value) * level)
		if i.accepted[component] == brightness {
			continue
		}
		if err := i.writeChannelLocked(component, append(strconv.AppendInt(buf[:0], int64(brightness), 10), '\n')); err != nil {
			return fmt.Errorf("write indicator channel %d: %w", component, err)
		}
		i.accepted[component] = brightness
	}
	return nil
}

func (i *channelIndicator) writeChannelLocked(channel int, value []byte) error {
	f := i.files[channel]
	if f == nil {
		var err error
		if f, err = i.open(i.paths[channel]); err != nil {
			i.invalidateLocked()
			return err
		}
		i.files[channel] = f
	}
	if _, err := f.WriteAt(value, 0); err != nil {
		_ = f.Close()
		i.files[channel] = nil
		i.invalidateLocked()
		return err
	}
	return nil
}

func (i *channelIndicator) invalidateLocked() {
	for channel := range i.accepted {
		i.accepted[channel] = -1
	}
}

func (i *channelIndicator) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	var first error
	for channel, f := range i.files {
		if f == nil {
			continue
		}
		if err := f.Close(); err != nil && first == nil {
			first = err
		}
		i.files[channel] = nil
	}
	i.invalidateLocked()
	return first
}
