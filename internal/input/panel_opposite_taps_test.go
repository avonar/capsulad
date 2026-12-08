package input

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"capsulad/internal/logbus"
)

// panelInfoText joins the Info records so a regression can distinguish two
// independent key actions from one gesture plus a reverted step.
func panelInfoText(logs *logbus.Bus) string {
	var b strings.Builder
	for _, entry := range logs.Snapshot("") {
		if entry.Severity == "INFO" {
			b.WriteString(entry.Message)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// A deliberate opposite-volume correction is two volume steps in either order,
// at every speed the field bundle recorded. The Rockchip evidence carried
// correctly ordered corrections at 20–367 ms — including pairs whose presses
// overlapped — and all of them reached the old 400 ms full-panel tier, while
// separate genuine left crossings used the same tier. Order, overlap and press
// gap therefore cannot tell the two apart, so the pair is never a media action.
func TestOppositeVolumeCorrectionsStaySteps(t *testing.T) {
	const ms = uint64(time.Millisecond)
	const base = uint64(1_000_000_000)
	for _, tc := range []struct {
		name    string
		first   string
		second  string
		gap     uint64
		overlap bool
	}{
		{"up then down fast overlap", "volume_up", "volume_down", 20, true},
		{"down then up fast overlap", "volume_down", "volume_up", 20, true},
		{"up then down medium", "volume_up", "volume_down", 203, false},
		{"down then up medium", "volume_down", "volume_up", 203, false},
		{"up then down slow", "volume_up", "volume_down", 367, false},
		{"down then up slow", "volume_down", "volume_up", 367, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mode atomic.Int32
			m, c, logs := newPanelLogManager(t, &mode, "")

			panelKeyAt(m, tc.first, true, base)
			if tc.overlap {
				panelKeyAt(m, tc.second, true, base+tc.gap*ms)
				panelKeyAt(m, tc.first, false, base+(tc.gap+40)*ms)
				panelKeyAt(m, tc.second, false, base+(tc.gap+60)*ms)
			} else {
				panelKeyAt(m, tc.first, false, base+60*ms)
				panelKeyAt(m, tc.second, true, base+tc.gap*ms)
				panelKeyAt(m, tc.second, false, base+(tc.gap+60)*ms)
			}

			if got := c.volumes.Load(); got != 2 {
				t.Fatalf("opposite correction stepped volume %d times, want 2", got)
			}
			if next, previous := c.mediaNext.Load(), c.mediaPrevious.Load(); next != 0 || previous != 0 {
				t.Fatalf("opposite correction became a skip: next=%d prev=%d", next, previous)
			}
			text := panelInfoText(logs)
			if strings.Contains(text, "panel gesture swipe_") || strings.Contains(text, "tier=full") {
				t.Fatalf("opposite correction produced a gesture:\n%s", text)
			}
		})
	}
}

// The three-tap correction recorded on the Mini (up, down, up) is three volume
// steps too: its middle pair is the same deliberate opposite pair and must not
// skip media. The mirrored down, up, down sequence stays steps as well.
func TestThreeTapCorrectionStaysSteps(t *testing.T) {
	const ms = uint64(time.Millisecond)
	const base = uint64(1_000_000_000)
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"up down up", []string{"volume_up", "volume_down", "volume_up"}},
		{"down up down", []string{"volume_down", "volume_up", "volume_down"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mode atomic.Int32
			m, c, logs := newPanelLogManager(t, &mode, "")

			for i, key := range tc.keys {
				panelKeyAt(m, key, true, base+uint64(i)*292*ms)
				panelKeyAt(m, key, false, base+uint64(i)*292*ms+60*ms)
			}

			if got := c.volumes.Load(); got != 3 {
				t.Fatalf("three-tap correction stepped volume %d times, want 3", got)
			}
			if next, previous := c.mediaNext.Load(), c.mediaPrevious.Load(); next != 0 || previous != 0 {
				t.Fatalf("three-tap correction became a skip: next=%d prev=%d", next, previous)
			}
			if text := panelInfoText(logs); strings.Contains(text, "panel gesture swipe_") {
				t.Fatalf("three-tap correction produced a gesture:\n%s", text)
			}
		})
	}
}

// The centre gate and its overlap form remain the supported evidence in both
// directions: removing the bare opposite pair must not weaken a distinguishable
// centre-anchored gesture.
func TestCentreEvidenceStillResolvesBothDirections(t *testing.T) {
	const ms = uint64(time.Millisecond)
	const base = uint64(1_000_000_000)
	for _, tc := range []struct {
		name     string
		edge     string
		next     int32
		previous int32
		held     bool
	}{
		{"right released", "volume_up", 1, 0, false},
		{"left released", "volume_down", 0, 1, false},
		{"right held overlap", "volume_up", 1, 0, true},
		{"left held overlap", "volume_down", 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mode atomic.Int32
			m, c := newPanelModeManager(t, &mode, "")

			panelKeyAt(m, "center", true, base)
			if tc.held {
				panelKeyAt(m, tc.edge, true, base+90*ms)
				panelKeyAt(m, "center", false, base+150*ms)
			} else {
				panelKeyAt(m, "center", false, base+40*ms)
				panelKeyAt(m, tc.edge, true, base+90*ms)
			}
			panelKeyAt(m, tc.edge, false, base+160*ms)

			if got := c.mediaNext.Load(); got != tc.next {
				t.Fatalf("mediaNext = %d, want %d", got, tc.next)
			}
			if got := c.mediaPrevious.Load(); got != tc.previous {
				t.Fatalf("mediaPrevious = %d, want %d", got, tc.previous)
			}
			if got := c.volumes.Load(); got != 0 {
				t.Fatalf("centre-gated swipe leaked %d volume steps", got)
			}
		})
	}
}

// A bare opposite pair keeps its own key effects but does not poison the
// shadow: once the pair is outside the inter-contact bound, a following centre
// tap and volume edge still resolve through the centre gate.
func TestOppositePairDoesNotBlockALaterCentreGate(t *testing.T) {
	const ms = uint64(time.Millisecond)
	const base = uint64(1_000_000_000)
	var mode atomic.Int32
	m, c := newPanelModeManager(t, &mode, "")

	panelKeyAt(m, "volume_up", true, base)
	panelKeyAt(m, "volume_up", false, base+60*ms)
	panelKeyAt(m, "volume_down", true, base+120*ms)
	panelKeyAt(m, "volume_down", false, base+180*ms)

	panelKeyAt(m, "center", true, base+500*ms)
	panelKeyAt(m, "center", false, base+540*ms)
	panelKeyAt(m, "volume_up", true, base+590*ms)
	panelKeyAt(m, "volume_up", false, base+660*ms)

	if got := c.volumes.Load(); got != 2 {
		t.Fatalf("bare pair before the gate stepped volume %d times, want 2", got)
	}
	if got := c.mediaNext.Load(); got != 1 {
		t.Fatalf("centre gate after a bare pair delivered %d next, want 1", got)
	}
	if got := c.mediaPrevious.Load(); got != 0 {
		t.Fatalf("centre gate after a bare pair delivered %d previous", got)
	}
}
