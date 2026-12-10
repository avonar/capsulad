package rockchip

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

// readChannel reads a fake brightness attribute the way the LED core parses
// one: the value up to the first newline. A real sysfs attribute stores each
// pwrite at offset 0 as a whole new value; a regular file keeps the old tail
// past a shorter value, which this ignores just as kstrtoul would never see it.
func readChannel(t *testing.T, root string, channel int) string {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, "sys/class/leds", "led"+strconv.Itoa(channel), "brightness"))
	if err != nil {
		t.Fatal(err)
	}
	value, _, _ := strings.Cut(string(got), "\n")
	return value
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
		got := readChannel(t, root, channel)
		want := "77"
		if channel <= 36 {
			index := channel - 1
			pixel := pixels[(index/3+9)%12]
			want = strconv.Itoa(int([3]uint8{pixel.G, pixel.R, pixel.B}[index%3]))
		}
		if got != want {
			t.Errorf("channel %d = %q, want %q", channel, got, want)
		}
	}
	if err := b.Ring().WriteRing(backend.RingFrame{Brightness: 1}); err != nil {
		t.Fatal(err)
	}
	for channel := 1; channel <= 36; channel++ {
		if got := readChannel(t, root, channel); got != "0" {
			t.Fatalf("blank channel %d = %q", channel, got)
		}
	}
}

// failingChannel wraps a real attribute and fails writes on demand.
type failingChannel struct {
	channelFile
	fail   *bool
	writes *int
}

func (f failingChannel) WriteAt(p []byte, off int64) (int, error) {
	if *f.fail {
		return 0, errors.New("injected write error")
	}
	*f.writes++
	return f.channelFile.WriteAt(p, off)
}

// An animated frame rewrites only the channels whose value changed. A value
// changed behind the daemon's back is restored by the periodic resync, and a
// write error drops the cache so the next frame rewrites every channel.
func TestChannelRingWritesOnlyChangedChannelsAndRecovers(t *testing.T) {
	root := t.TempDir()
	makeChannelLEDs(t, root, 36)
	cfg := ConfigFor(profile.RK3308FatStock)
	cfg.RootPrefix = root
	r, err := openChannelRing(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	clock := time.Unix(1000, 0)
	r.now = func() time.Time { return clock }
	fail, writes, opens := false, 0, 0
	r.open = func(path string) (channelFile, error) {
		opens++
		f, err := openChannelFile(path)
		if err != nil {
			return nil, err
		}
		return failingChannel{channelFile: f, fail: &fail, writes: &writes}, nil
	}
	frame := func(lit int) backend.RingFrame {
		pixels := make([]backend.RGB, 12)
		pixels[lit] = backend.RGB{R: 200, G: 100, B: 50}
		return backend.RingFrame{Pixels: pixels, Brightness: 1}
	}
	write := func(f backend.RingFrame) bool {
		t.Helper()
		visible, err := r.WriteRingVisible(f)
		if err != nil {
			t.Fatal(err)
		}
		return visible
	}
	// The first frame writes every channel once.
	if !write(frame(0)) || writes != 36 || opens != 36 {
		t.Fatalf("first frame: writes=%d opens=%d", writes, opens)
	}
	// Moving the lit pixel changes six channels; the rest are skipped, and the
	// descriptors are reused.
	writes = 0
	clock = clock.Add(100 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(root, "sys/class/leds/led1/brightness"), []byte("99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !write(frame(1)) || writes != 6 || opens != 36 {
		t.Fatalf("moved pixel: writes=%d opens=%d", writes, opens)
	}
	// Channel 1 (pixel 9, unchanged) was skipped, so the stray value persists…
	if got := readChannel(t, root, 1); got != "99" {
		t.Fatalf("unchanged channel was rewritten: %q", got)
	}
	// …while the moved pixel's channels hold the new frame: pixel 1 lights
	// channels 13–15 (G/R/B) and pixel 0 (channels 10–12) went dark.
	for channel, want := range map[int]string{10: "0", 11: "0", 12: "0", 13: "100", 14: "200", 15: "50"} {
		if got := readChannel(t, root, channel); got != want {
			t.Fatalf("channel %d = %q, want %q", channel, got, want)
		}
	}
	// An identical frame writes nothing but still reports the whole frame.
	writes = 0
	if !write(frame(1)) || writes != 0 {
		t.Fatalf("identical frame: writes=%d", writes)
	}
	// The resync bound rewrites every channel, restoring channel 1.
	clock = clock.Add(channelRingResync)
	if !write(frame(1)) || writes != 36 {
		t.Fatalf("resync: writes=%d", writes)
	}
	if got := readChannel(t, root, 1); got != "0" {
		t.Fatalf("resync left channel 1 = %q", got)
	}
	// A write error fails the frame and reports nothing visible…
	fail = true
	if visible, err := r.WriteRingVisible(frame(2)); err == nil || visible {
		t.Fatalf("failed write = %v, %v", visible, err)
	}
	// …closes the failing descriptor and drops the cache, so recovery reopens
	// it and rewrites every channel even though most values look unchanged.
	fail, writes = false, 0
	if err := os.WriteFile(filepath.Join(root, "sys/class/leds/led1/brightness"), []byte("98\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !write(frame(2)) || writes != 36 || opens != 37 {
		t.Fatalf("recovery: writes=%d opens=%d", writes, opens)
	}
	if got := readChannel(t, root, 1); got != "0" {
		t.Fatalf("recovery left channel 1 = %q", got)
	}
	// Brightness quantization to zero is a whole-frame state, not a skip.
	if visible, err := r.WriteRingVisible(backend.RingFrame{Pixels: frame(2).Pixels, Brightness: 0.001}); err != nil || visible {
		t.Fatalf("quantized-dark frame = %v, %v", visible, err)
	}
	// Close drops the descriptors and the cache; the next frame reopens.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	writes = 0
	if !write(frame(2)) || writes != 36 || opens != 73 {
		t.Fatalf("after close: writes=%d opens=%d", writes, opens)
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
	// A channel that disappears fails the next frame that must write it (or
	// the next resync); a failed write never reports a visible frame.
	if err := r.Close(); err != nil {
		t.Fatal(err)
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

func TestFatIndicatorChannelsAndTriggerClaim(t *testing.T) {
	root := t.TempDir()
	makeChannelLEDs(t, root, 39)
	for _, channel := range []int{37, 38, 39} {
		trigger := filepath.Join(root, "sys/class/leds", "led"+strconv.Itoa(channel), "trigger")
		if err := os.WriteFile(trigger, []byte("[default-on] none"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := ConfigFor(profile.RK3308FatStock)
	cfg.RootPrefix = root
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	indicator := b.Indicator()
	if indicator == nil || !indicator.Caps().SupportsRGB || indicator.ResourceID() != "light.indicator.top" {
		t.Fatalf("unexpected indicator: %v", indicator)
	}
	cases := []struct {
		color backend.RGB
		want  [3]string
	}{
		{backend.RGB{R: 255}, [3]string{"255", "0", "0"}},
		{backend.RGB{G: 255}, [3]string{"0", "255", "0"}},
		{backend.RGB{B: 255}, [3]string{"0", "0", "255"}},
		{backend.RGB{R: 255, G: 255, B: 255}, [3]string{"255", "255", "255"}},
	}
	for _, tc := range cases {
		if err := indicator.WriteIndicator(backend.IndicatorFrame{Color: tc.color, Brightness: 1}); err != nil {
			t.Fatal(err)
		}
		for i, channel := range []int{37, 38, 39} {
			if got := readChannel(t, root, channel); got != tc.want[i] {
				t.Fatalf("color %v channel %d = %q, want %q", tc.color, channel, got, tc.want[i])
			}
			got, err := os.ReadFile(filepath.Join(root, "sys/class/leds", "led"+strconv.Itoa(channel), "trigger"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "none" {
				t.Fatalf("channel %d trigger = %q, want none", channel, got)
			}
		}
	}
	if err := indicator.WriteIndicator(backend.IndicatorFrame{Color: backend.RGB{R: 255, G: 255, B: 255}, Brightness: 0.5}); err != nil {
		t.Fatal(err)
	}
	for _, channel := range []int{37, 38, 39} {
		if got := readChannel(t, root, channel); got != "127" {
			t.Fatalf("half-brightness channel %d = %q, want 127", channel, got)
		}
	}
	for channel := 1; channel <= 36; channel++ {
		if got := readChannel(t, root, channel); got != "77" {
			t.Fatalf("ring channel %d changed to %q", channel, got)
		}
	}
}
