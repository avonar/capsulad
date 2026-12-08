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

// channelRing is the Fat Capsula's IS31FL3236 LED-class ring. Channels are
// clockwise G/R/B triplets; framework pixel zero starts at channel 10. The
// separate AW2013 indicator on channels 37–39 is never touched here.
//
// Each channel's brightness attribute is opened once and rewritten in place
// with pwrite at offset 0 (a sysfs attribute stores each write from offset 0
// as a whole new value, so no reopen or truncate is needed), and a channel is
// written only when its value differs from the one it last accepted. That
// turns an animated frame from 36 open/write/close triples into a handful of
// pwrites. The cache is dropped on any write error (and the failing channel
// reopened on the next write), on Close, and, once channelRingResync has
// elapsed, on the next backend write. That last refresh happens only when a
// write is submitted: an animated stream reasserts every channel once a second
// has gone by, but an unchanged or static frame that produces no write is not
// periodically repaired, so a value changed behind the daemon's back — another
// writer, a trigger or a driver reset — persists until the next backend write.
type channelRing struct {
	mu    sync.Mutex
	paths [36]string
	files [36]channelFile
	// accepted is the value each channel last accepted; -1 is unknown.
	accepted [36]int
	syncedAt time.Time
	procPath string
	claimed  bool
	// now and open are time.Now and openChannelFile; tests replace them.
	now  func() time.Time
	open func(path string) (channelFile, error)
}

// channelFile is one open brightness attribute.
type channelFile interface {
	WriteAt(p []byte, off int64) (int, error)
	Close() error
}

func openChannelFile(path string) (channelFile, error) {
	return os.OpenFile(path, os.O_WRONLY, 0)
}

// channelRingResync is how long a cached channel value stays trusted between
// backend writes; expiry is checked only on a subsequent write.
const channelRingResync = time.Second

func openChannelRing(cfg Config) (*channelRing, error) {
	if cfg.LEDWS2812Channels != 36 || cfg.LEDWS2812Pixels != 12 {
		return nil, fmt.Errorf("unsupported channel ring geometry %d channels, %d pixels", cfg.LEDWS2812Channels, cfg.LEDWS2812Pixels)
	}
	r := &channelRing{procPath: filepath.Join(cfg.RootPrefix, "/proc"), now: time.Now, open: openChannelFile}
	r.invalidateLocked()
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
// any nonzero physical channel after brightness quantization. On success every
// channel holds this frame's value: either written now or, unchanged, already
// accepted by the driver; so the report covers the whole frame even when
// only some channels were written.
func (r *channelRing) WriteRingVisible(frame backend.RingFrame) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.claimed {
		if err := r.claim(); err != nil {
			return false, err
		}
		r.claimed = true
	}
	if now := r.now(); now.Sub(r.syncedAt) >= channelRingResync {
		r.invalidateLocked()
		r.syncedAt = now
	}
	level := frame.Brightness
	if level < 0 || level > 1 {
		level = 1
	}
	visible := false
	var buf [8]byte
	for i := range 12 {
		var pixel backend.RGB
		if i < len(frame.Pixels) {
			pixel = frame.Pixels[i]
		}
		start := ((i + 3) % 12) * 3
		for component, value := range [3]uint8{pixel.G, pixel.R, pixel.B} {
			channel := start + component
			brightness := int(float64(value) * level)
			visible = visible || brightness != 0
			if r.accepted[channel] == brightness {
				continue
			}
			if err := r.writeChannelLocked(channel, append(strconv.AppendInt(buf[:0], int64(brightness), 10), '\n')); err != nil {
				return false, fmt.Errorf("write ring channel %d: %w", channel+1, err)
			}
			r.accepted[channel] = brightness
		}
	}
	return visible, nil
}

// writeChannelLocked stores one value with pwrite at offset 0 on the channel's
// open attribute. A failure closes that descriptor (the next write reopens it)
// and drops every cached value, because a partially applied frame leaves the
// hardware state unknown.
func (r *channelRing) writeChannelLocked(channel int, value []byte) error {
	f := r.files[channel]
	if f == nil {
		var err error
		if f, err = r.open(r.paths[channel]); err != nil {
			r.invalidateLocked()
			return err
		}
		r.files[channel] = f
	}
	if _, err := f.WriteAt(value, 0); err != nil {
		_ = f.Close()
		r.files[channel] = nil
		r.invalidateLocked()
		return err
	}
	return nil
}

func (r *channelRing) invalidateLocked() {
	for i := range r.accepted {
		r.accepted[i] = -1
	}
}

// Close releases the channel descriptors. A later write reopens them and
// rewrites every channel.
func (r *channelRing) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var first error
	for i, f := range r.files {
		if f == nil {
			continue
		}
		if err := f.Close(); err != nil && first == nil {
			first = err
		}
		r.files[i] = nil
	}
	r.invalidateLocked()
	return first
}
