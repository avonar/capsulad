package daemon

import (
	"math"
	"strings"
	"testing"
	"time"

	"capsulad/internal/backend"
)

// A deliberate opposite volume correction reaches the canonical master-volume
// path twice: the down edge moves the persisted level, the up edge moves it
// back, and no media gesture or reverted crossing is produced. The field
// bundle showed corrections at 20–367 ms being taken as full-panel swipes, so
// the pair must stay two independent key actions.
func TestOppositeVolumeTapsStayTwoMasterVolumeSteps(t *testing.T) {
	d, cancel, _ := newTestDaemon(t)
	defer cancel()

	if err := d.applyMasterVolume(0.5); err != nil {
		t.Fatal(err)
	}
	base := d.clock.NowNS()
	panelAt := func(offset time.Duration, key string, pressed bool) {
		d.input.Handle(backend.InputEvent{MonotonicNS: base + uint64(offset),
			Key: &backend.KeyEvent{Key: key, Pressed: pressed}})
	}

	panelAt(0, "volume_down", true)
	panelAt(60*time.Millisecond, "volume_down", false)
	if got := d.user.Get().Values.MasterVolume; math.Abs(got-0.45) > 1e-9 {
		t.Fatalf("down edge persisted %v, want 0.45 on its own press", got)
	}

	panelAt(120*time.Millisecond, "volume_up", true)
	panelAt(180*time.Millisecond, "volume_up", false)
	if got := d.user.Get().Values.MasterVolume; math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("up edge persisted %v, want the second step back to 0.5", got)
	}

	var joined string
	for _, entry := range d.logs.Snapshot("") {
		if entry.Severity == "INFO" {
			joined += entry.Message + "\n"
		}
	}
	if !strings.Contains(joined, "panel opposite volume pair stayed key steps") {
		t.Fatalf("opposite taps were not logged as key steps:\n%s", joined)
	}
	if strings.Contains(joined, "panel gesture swipe_") ||
		strings.Contains(joined, "panel full-panel swipe reverted") {
		t.Fatalf("opposite taps produced a media gesture or a reverted step:\n%s", joined)
	}

	// The pair must not swallow a later, unrelated tap.
	panelAt(2*time.Second, "volume_up", true)
	panelAt(2*time.Second+60*time.Millisecond, "volume_up", false)
	if got := d.user.Get().Values.MasterVolume; math.Abs(got-0.55) > 1e-9 {
		t.Fatalf("lone tap after opposite taps persisted %v, want 0.55", got)
	}
}
