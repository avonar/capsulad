//go:build uidebug

package ui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"capsulad/installer/internal/device"
)

func TestDebugGalleryStatesRender(t *testing.T) {
	for i, state := range debugGalleryStates() {
		m := newModel(Options{Version: "ui-debug"})
		m.width, m.height = 100, 39
		state.apply(m)
		view := m.View()
		if strings.TrimSpace(view) == "" {
			t.Fatalf("state %d %q rendered nothing", i+1, state.name)
		}
		if got := len(strings.Split(view, "\n")); got != m.height {
			t.Fatalf("state %q rendered %d lines, want %d", state.name, got, m.height)
		}
	}
}

func TestDebugGalleryNavigationAndSafety(t *testing.T) {
	g := &debugGallery{states: debugGalleryStates(), width: 100, height: 40}
	g.load()
	if got := len(strings.Split(g.View(), "\n")); got != g.height {
		t.Fatalf("gallery has %d lines, want %d", got, g.height)
	}
	_, cmd := g.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("]")})
	if cmd != nil || g.ix != 1 {
		t.Fatalf("next state: ix=%d cmd=%v", g.ix, cmd)
	}
	// The address screen's Enter starts preparation in the real model. The
	// gallery must swallow that command so it cannot contact ADB.
	g.states[g.ix] = debugState{name: "address", apply: func(m *model) {
		m.firmware = device.FirmwareStock
		m.screen = screenAddress
		m.adbDevices = []device.ADBDevice{{Serial: "usb-one", State: device.ADBConnected, USB: true, TransportID: "1"}}
		m.addrRow = 0
		m.selectADBRow(0)
	}}
	g.load()
	_, cmd = g.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatalf("gallery forwarded an operation command: %T", cmd)
	}
}
