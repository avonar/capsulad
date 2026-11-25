package rockchip

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"capsulad/internal/backend"
	"capsulad/internal/backend/profile"
)

func makeChannelLEDs(t *testing.T, root string, count int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= count; i++ {
		dir := filepath.Join(root, "sys/class/leds", "led"+strconv.Itoa(i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "brightness"), []byte("77"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFatChannelRingMappingAndIsolation(t *testing.T) {
	root := t.TempDir()
	makeChannelLEDs(t, root, 39)
	cfg := ConfigFor(profile.RK3308FatStock)
	cfg.RootPrefix = root
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.Ring() == nil || b.Ring().Caps().PixelCount != 12 || b.Segment() != nil {
		t.Fatalf("unexpected devices: ring=%v segment=%v", b.Ring(), b.Segment())
	}
	pixels := make([]backend.RGB, 12)
	for i := range pixels {
		pixels[i] = backend.RGB{R: uint8(2*i + 2), G: uint8(2*i + 1), B: uint8(2*i + 3)}
	}
	if err := b.Ring().WriteRing(backend.RingFrame{Pixels: pixels, Brightness: 1}); err != nil {
		t.Fatal(err)
	}
	for channel := 1; channel <= 39; channel++ {
		got, err := os.ReadFile(filepath.Join(root, "sys/class/leds", "led"+strconv.Itoa(channel), "brightness"))
		if err != nil {
			t.Fatal(err)
		}
		want := "77"
		if channel <= 36 {
			index := channel - 1
			pixel := pixels[(index/3+9)%12]
			want = strconv.Itoa(int([3]uint8{pixel.G, pixel.R, pixel.B}[index%3]))
		}
		if string(got) != want {
			t.Errorf("channel %d = %q, want %q", channel, got, want)
		}
	}
	if err := b.Ring().WriteRing(backend.RingFrame{Brightness: 1}); err != nil {
		t.Fatal(err)
	}
	for channel := 1; channel <= 36; channel++ {
		got, err := os.ReadFile(filepath.Join(root, "sys/class/leds", "led"+strconv.Itoa(channel), "brightness"))
		if err != nil || string(got) != "0" {
			t.Fatalf("blank channel %d = %q, %v", channel, got, err)
		}
	}
}

func TestFatChannelRingMissingChannelUnavailable(t *testing.T) {
	root := t.TempDir()
	makeChannelLEDs(t, root, 35)
	cfg := ConfigFor(profile.RK3308FatStock)
	cfg.RootPrefix = root
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.Ring() != nil {
		t.Fatal("incomplete channel ring must not be exposed")
	}
	for _, status := range b.Capabilities() {
		if status.Subsystem == "ring" {
			if status.Status != backend.Unavailable {
				t.Fatalf("ring status = %v", status.Status)
			}
			return
		}
	}
	t.Fatal("missing ring capability")
}

func TestChannelRingWaitsForVendorOwnershipAndReportsVisibility(t *testing.T) {
	root := t.TempDir()
	makeChannelLEDs(t, root, 36)
	proc := filepath.Join(root, "proc", "123")
	if err := os.MkdirAll(proc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "comm"), []byte("voice-agent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	trigger := filepath.Join(root, "sys/class/leds/led1/trigger")
	if err := os.WriteFile(trigger, []byte("default-on"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := ConfigFor(profile.RK3308FatStock)
	cfg.RootPrefix = root
	r, err := openChannelRing(cfg)
	if err != nil {
		t.Fatal(err)
	}
	frame := backend.RingFrame{Pixels: []backend.RGB{{R: 1}}, Brightness: 0.5}
	if visible, err := r.WriteRingVisible(frame); err == nil || visible {
		t.Fatalf("vendor-owned write = %v, %v", visible, err)
	}
	for _, path := range []string{trigger, filepath.Join(root, "sys/class/leds/led1/brightness")} {
		got, err := os.ReadFile(path)
		if err != nil || (string(got) != "default-on" && string(got) != "77") {
			t.Fatalf("vendor-owned path %s = %q, %v", path, got, err)
		}
	}
	if err := os.RemoveAll(proc); err != nil {
		t.Fatal(err)
	}
	if visible, err := r.WriteRingVisible(frame); err != nil || visible {
		t.Fatalf("quantized-zero write = %v, %v", visible, err)
	}
	frame.Brightness = 1
	if visible, err := r.WriteRingVisible(frame); err != nil || !visible {
		t.Fatalf("nonzero write = %v, %v", visible, err)
	}
	if err := os.RemoveAll(filepath.Join(root, "sys/class/leds/led10")); err != nil {
		t.Fatal(err)
	}
	if visible, err := r.WriteRingVisible(frame); err == nil || visible {
		t.Fatalf("failed write = %v, %v", visible, err)
	}
}

func TestChannelRingRejectsUntrustworthyOwnershipScan(t *testing.T) {
	root := t.TempDir()
	makeChannelLEDs(t, root, 36)
	cfg := ConfigFor(profile.RK3308FatStock)
	cfg.RootPrefix = root
	r, err := openChannelRing(cfg)
	if err != nil {
		t.Fatal(err)
	}
	proc := filepath.Join(root, "proc", "123")
	if err := os.MkdirAll(proc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "comm"), []byte("sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WriteRingVisible(backend.RingFrame{}); err == nil {
		t.Fatal("missing cmdline accepted as a trustworthy ownership scan")
	}
	if err := os.WriteFile(filepath.Join(proc, "cmdline"), []byte("sh\x00/usr/bin/voice-agent\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WriteRingVisible(backend.RingFrame{}); err == nil {
		t.Fatal("vendor wrapper was not detected")
	}
}
