package ui

import (
	"context"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/install"
)

// Install stepper indices. The order is the user-visible install order.
const (
	stepRelease = iota
	stepConnect
	stepCheck
	stepBackup
	stepSpace
	stepPrepare
	stepInstall
	stepWait
	stepVerify
	stepFinish
)

func (m *model) resetInstallSteps() {
	m.steps = []progressStep{
		{label: m.cat.progressRelease},
		{label: m.cat.progressConnect},
		{label: m.cat.progressCheck},
		{label: m.cat.progressBackup},
		{label: m.cat.progressSpace},
		{label: m.cat.progressPrepare},
		{label: m.cat.progressInstall},
		{label: m.cat.progressWait},
		{label: m.cat.progressVerify},
		{label: m.cat.progressFinish},
	}
	m.stepIx = stepRelease
	m.steps[stepRelease].state = stepActive
}

func (m *model) resetSetupSteps() {
	m.steps = []progressStep{
		{label: m.cat.stepWiFi},
		{label: m.cat.stepApps},
		{label: m.cat.stepMarusia},
		{label: m.cat.progressFinish},
	}
	m.stepIx = 0
	m.steps[0].state = stepActive
}

func (m *model) markSetup(index int, state stepState, detail string) {
	m.markStep(index, state, detail)
}

func (m *model) resetDeploySteps() {
	m.resetInstallSteps()
	for i := stepRelease; i <= stepSpace; i++ {
		m.steps[i].state = stepDone
	}
	if m.backup == nil {
		m.steps[stepBackup].state = stepSkipped
	}
	m.steps[stepPrepare].state = stepActive
	m.stepIx = stepPrepare
}

func (m *model) markStep(index int, state stepState, detail string) {
	if index < 0 || index >= len(m.steps) {
		return
	}
	if state == stepActive {
		for i := range m.steps {
			if i != index && m.steps[i].state == stepActive {
				m.steps[i].state = stepDone
			}
		}
	}
	m.steps[index].state = state
	m.steps[index].detail = detail
	if state == stepActive {
		m.stepIx = index
	}
}

func (m *model) applyStep(msg stepMsg) {
	m.markStep(msg.index, msg.state, msg.detail)
}

func (m *model) stepFunc() func(int, stepState, string) {
	if m.prog == nil {
		return func(int, stepState, string) {}
	}
	return func(index int, state stepState, detail string) {
		m.prog.Send(stepMsg{index: index, state: state, detail: detail})
	}
}

func (m *model) completeSteps() {
	for i := range m.steps {
		if m.steps[i].state != stepSkipped {
			m.steps[i].state = stepDone
		}
	}
	m.stepIx = len(m.steps) - 1
}

func (m *model) hasActiveStep() bool {
	for _, s := range m.steps {
		if s.state == stepActive {
			return true
		}
	}
	return false
}

func (m *model) stepPercent() float64 {
	if len(m.steps) == 0 {
		return 0
	}
	var done float64
	for _, s := range m.steps {
		switch s.state {
		case stepDone, stepSkipped:
			done++
		case stepActive:
			done += 0.35
		}
	}
	return done / float64(len(m.steps))
}

func (m *model) stepMarker(s progressStep) string {
	switch s.state {
	case stepDone:
		return okStyle.Render("✓")
	case stepSkipped:
		return subtitleStyle.Render("–")
	case stepFailed:
		return errStyle.Render("✗")
	case stepActive:
		return m.spinner.View()
	default:
		return subtitleStyle.Render("○")
	}
}

func (m *model) viewSteps(avail, width int) string {
	if len(m.steps) == 0 {
		return ""
	}
	barWidth := min(max(16, width-2), 56)
	m.bar.Width = barWidth
	var b strings.Builder
	pct := m.stepPercent()
	b.WriteString(subtitleStyle.Render(m.cat.progressHeading) + "\n")
	b.WriteString(m.bar.ViewAs(pct) + " " + subtitleStyle.Render(fmt.Sprintf("%d%%", int(pct*100+0.5))) + "\n\n")

	rows := avail - 5
	if rows < 1 {
		rows = 1
	}
	start := 0
	if m.stepIx >= rows {
		start = m.stepIx - rows/2
	}
	if start < 0 {
		start = 0
	}
	end := start + rows
	if end > len(m.steps) {
		end = len(m.steps)
		start = max(0, end-rows)
	}
	for i := start; i < end; i++ {
		s := m.steps[i]
		line := m.stepMarker(s) + " " + s.label
		switch s.state {
		case stepActive:
			b.WriteString(selectedStyle.Render("▸ "+line) + "\n")
			if s.detail != "" {
				b.WriteString("  " + subtitleStyle.Render(ansiWordwrap(s.detail, max(12, width-4))) + "\n")
			}
		case stepDone:
			b.WriteString("  " + okStyle.Render(line) + "\n")
		case stepSkipped:
			b.WriteString("  " + subtitleStyle.Render(line+" · "+m.cat.progressSkipped) + "\n")
		case stepFailed:
			b.WriteString("  " + errStyle.Render(line) + "\n")
		default:
			b.WriteString("  " + itemStyle.Render(line) + "\n")
		}
	}
	if start > 0 {
		b.WriteString(subtitleStyle.Render("  …") + "\n")
	}
	if end < len(m.steps) {
		b.WriteString(subtitleStyle.Render("  …") + "\n")
	}
	return b.String()
}

func ansiWordwrap(s string, width int) string {
	if width < 1 {
		return s
	}
	// Local wrapper keeps steps.go independent of view.go's helpers.
	words := strings.Fields(s)
	var lines []string
	var cur string
	for _, w := range words {
		if cur == "" {
			cur = w
			continue
		}
		if len([]rune(cur))+1+len([]rune(w)) > width {
			lines = append(lines, cur)
			cur = w
			continue
		}
		cur += " " + w
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return strings.Join(lines, "\n")
}

type tuiButton struct {
	id      string
	label   string
	primary bool
}

func (m *model) buttons() []tuiButton {
	switch m.screen {
	case screenDevice:
		return []tuiButton{{id: "next", label: m.cat.buttonNext, primary: true}}
	case screenFirmware:
		return []tuiButton{{id: "continue", label: m.cat.buttonContinue, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenAddress:
		if m.firmware == device.FirmwareStock {
			return []tuiButton{{id: "connect", label: m.cat.buttonConnect, primary: true}, {id: "rescan", label: m.cat.buttonRescan}, {id: "back", label: m.cat.buttonBack}}
		}
		return []tuiButton{{id: "connect", label: m.cat.buttonConnect, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenConfirm:
		return []tuiButton{{id: "continue", label: m.cat.buttonContinue, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenReview:
		return []tuiButton{{id: "install", label: m.cat.installAction, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenKeptPassword:
		return []tuiButton{{id: "verify", label: m.cat.buttonVerify, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenWorking:
		label := m.cat.buttonDetails
		key := "l"
		if m.showLog {
			label = m.cat.buttonHideDetails
		}
		return []tuiButton{{id: key, label: label}, {id: "stop", label: m.cat.buttonStop}}
	case screenShowPassword:
		return []tuiButton{{id: "continue", label: m.cat.buttonContinue, primary: true}, {id: "copy", label: m.cat.buttonCopy}, {id: "change", label: m.cat.buttonChange}}
	case screenChangePassword:
		return []tuiButton{{id: "save", label: m.cat.buttonSave, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenWiFi:
		return []tuiButton{{id: "join", label: m.cat.buttonJoin, primary: true}, {id: "manual", label: m.cat.buttonManual}, {id: "rescan", label: m.cat.buttonRescan}, {id: "skip", label: m.cat.buttonSkip}, {id: "back", label: m.cat.buttonBack}}
	case screenWiFiPass:
		return []tuiButton{{id: "join", label: m.cat.buttonJoin, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenWiFiManual:
		return []tuiButton{{id: "open", label: m.cat.wifiOpenNetwork}, {id: "continue", label: m.cat.buttonContinue, primary: true}, {id: "back", label: m.cat.buttonBack}}
	case screenApps:
		return []tuiButton{{id: "install", label: m.cat.buttonInstall, primary: true}, {id: "all", label: m.cat.buttonAll}, {id: "none", label: m.cat.buttonNone}, {id: "skip", label: m.cat.buttonSkip}, {id: "back", label: m.cat.buttonBack}}
	case screenMarusia:
		return []tuiButton{{id: "save", label: m.cat.buttonSave, primary: true}, {id: "skip", label: m.cat.buttonSkip}}
	case screenSummary:
		return []tuiButton{{id: "quit", label: m.cat.actionQuit, primary: true}}
	}
	return nil
}

type buttonSpan struct {
	id    string
	index int
	start int
	end   int
}

func (m *model) buttonLayout(width int) (string, []buttonSpan) {
	left := m.frameLeft()
	var parts []string
	var spans []buttonSpan
	x := 0
	for i, btn := range m.buttons() {
		text := "[ " + btn.label + " ]"
		if m.buttonFocus && i == m.buttonIx {
			text = "▸ " + text
		}
		w := lipgloss.Width(text)
		if x > 0 && x+w > width {
			break
		}
		style := buttonStyle
		if btn.primary {
			style = primaryButtonStyle
		}
		if m.buttonFocus && i == m.buttonIx {
			style = focusedButtonStyle
		}
		parts = append(parts, style.Render(text))
		spans = append(spans, buttonSpan{id: btn.id, index: i, start: left + x, end: left + x + w})
		x += w + 1
	}
	return strings.Join(parts, " "), spans
}

func (m *model) frameWidth() int {
	w := m.width
	if w <= 0 {
		return 78
	}
	if w < 24 {
		w -= 1
	} else {
		w -= 2
	}
	if w > 80 {
		w = 80
	}
	return max(20, w)
}

func (m *model) frameLeft() int {
	if m.width <= 0 {
		return 0
	}
	if m.width <= m.frameWidth() {
		return 0
	}
	return (m.width - m.frameWidth()) / 2
}

func (m *model) mouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if msg.Action == tea.MouseActionPress && (msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown) {
		if m.screen == screenWorking && m.showLog {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
		return m, nil
	}
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	if m.height <= 0 || msg.Y != m.height-3 {
		return m, nil
	}
	_, spans := m.buttonLayout(m.frameWidth())
	for _, span := range spans {
		if msg.X >= span.start && msg.X < span.end {
			m.buttonFocus = true
			m.buttonIx = span.index
			return m.activateButton(span.id)
		}
	}
	return m, nil
}

// applyDeviceSelection commits only the cursor the user is focused on. The
// other picker may hold an uncommitted cursor from earlier navigation; commit
// it only when that picker owns focus, so changing the language cannot also
// change the product and vice versa.
func (m *model) applyDeviceSelection() {
	if m.devFocus == 0 {
		pendingProduct := m.productSelect.index()
		m.setLanguage(lang(m.langSelect.index()))
		// Rebuilding the catalogs changes the row titles; rebuild now so the
		// next keystroke does not treat the new titles as a fresh list, then
		// restore the product cursor that was not focused.
		m.syncSelects()
		m.productSelect.selectIndex(pendingProduct)
		return
	}
	m.fatCapsula = m.productSelect.index() == 0
}

func (m *model) focusButtons() {
	buttons := m.buttons()
	if len(buttons) == 0 {
		return
	}
	m.buttonFocus = true
	m.buttonIx = 0
	for i, btn := range buttons {
		if btn.primary {
			m.buttonIx = i
			break
		}
	}
}

// moveTextFocus leaves a focused text field in the requested direction. Fields
// in a vertical form move between rows; a single input moves to the action bar.
func (m *model) moveTextFocus(up bool) bool {
	switch m.screen {
	case screenAddress:
		if m.firmware == device.FirmwareStock {
			if !m.addrEditing {
				return false
			}
			m.addrEditing = false
			m.addrInput.Blur()
			if !up {
				m.focusButtons()
			}
			return true
		}
		if up {
			if m.fieldIx > 0 {
				m.fieldIx--
			}
			return true
		}
		if m.fieldIx < 3 {
			m.fieldIx++
			return true
		}
		m.focusButtons()
		return true
	case screenConfirm:
		if !m.passEditing {
			return false
		}
		if !m.captureCustomPassword() {
			return true
		}
		rows := m.formRows()
		if up {
			if m.formIx > 0 {
				m.formIx--
			}
		} else if m.formIx < len(rows)-1 {
			m.formIx++
		}
		return true
	}
	m.focusButtons()
	return true
}

func (m *model) focusNextButton() {
	for i, btn := range m.buttons() {
		if btn.id == "next" {
			m.buttonFocus = true
			m.buttonIx = i
			return
		}
	}
}

func (m *model) deviceNext() tea.Cmd {
	m.status = ""
	if m.fatCapsula {
		m.firmware = device.FirmwareStock
		m.firmwareIx = 0
		m.screen = screenAddress
		m.addrRow = 0
		m.addrEditing = false
		m.addrInput.Blur()
		return m.startADBDiscovery()
	}
	m.firmware = device.FirmwareStock
	m.firmwareIx = 0
	m.screen = screenFirmware
	m.syncSelects()
	return nil
}

func (m *model) firmwareContinue() tea.Cmd {
	if m.firmwareIx == 1 {
		m.firmware = device.FirmwareAlpine
	} else {
		m.firmware = device.FirmwareStock
	}
	m.screen = screenAddress
	m.fieldIx = 0
	m.addrRow = 0
	m.addrEditing = false
	m.status = ""
	return m.startADBDiscovery()
}

func (m *model) joinWiFi() tea.Cmd {
	total := len(m.networks)
	if total == 0 || m.wifiIx >= total {
		m.wifiManual = true
		m.screen = screenWiFiManual
		return nil
	}
	n := m.networks[m.wifiIx]
	m.wifiManual = false
	m.wifiSecurity = install.SecurityMode(n.Security)
	if install.SecurityNeedsPassword(n.Security) {
		m.wifiPassInput.SetValue("")
		m.screen = screenWiFiPass
		return nil
	}
	m.screen = screenWorking
	return m.startWiFiConnect(n.SSID, m.wifiSecurity, "")
}

func (m *model) installApps() tea.Cmd {
	m.screen = screenWorking
	return m.startOp(opApps)
}

func (m *model) connectAddress() tea.Cmd {
	if m.firmware != device.FirmwareStock {
		if strings.TrimSpace(m.addrInput.Value()) == "" {
			m.status = m.cat.statusAddressEmpty
			return nil
		}
		if m.sshPassInput.Value() == "" && strings.TrimSpace(m.sshKeyInput.Value()) == "" {
			m.status = m.cat.statusAlpineCreds
			return nil
		}
		m.status = ""
		return m.startOp(opPrepare)
	}
	// Down from the manual-TCP field leaves it and focuses the action bar. The
	// Connect button must then submit the populated address, not reopen the
	// field as a first-row Enter does.
	if m.useTCPRow() {
		if strings.TrimSpace(m.addrInput.Value()) == "" {
			m.status = m.cat.statusAddressEmpty
			m.addrEditing = true
			m.addrInput.Focus()
			return nil
		}
		m.status = ""
		m.addrEditing = false
		m.addrInput.Blur()
		m.usbTransport = false
		return m.startOp(opPrepare)
	}
	_, cmd := m.startSelectedADB()
	return cmd
}

func (m *model) buttonsKey(s string) (bool, tea.Cmd) {
	buttons := m.buttons()
	if len(buttons) == 0 {
		m.buttonFocus = false
		return false, nil
	}
	soleQuit := len(buttons) == 1 && buttons[0].id == "quit"
	if soleQuit {
		m.buttonFocus = true
		m.buttonIx = 0
		switch s {
		case "enter", " ":
			return true, m.keyMsgFromButton(buttons[0].id)
		case "q", "esc":
			return false, nil
		default:
			return true, nil
		}
	}
	if m.buttonFocus {
		if m.buttonIx >= len(buttons) {
			m.buttonIx = len(buttons) - 1
		}
		switch s {
		case "tab", "right", "down", "j":
			if m.buttonIx+1 < len(buttons) {
				m.buttonIx++
			} else if s == "tab" || (s == "right" && m.screen != screenDevice) {
				m.buttonFocus = false
				if m.screen == screenDevice {
					m.devFocus = 1
				}
			}
			return true, nil
		case "shift+tab", "left", "up", "k":
			if m.buttonIx > 0 {
				m.buttonIx--
			} else if s == "shift+tab" || s == "left" || s == "up" || s == "k" {
				m.buttonFocus = false
				if m.screen == screenDevice {
					m.devFocus = 1
				} else if m.screen == screenAddress && m.firmware == device.FirmwareAlpine {
					m.fieldIx = 3
				}
			}
			return true, nil
		case "enter", " ":
			if m.buttonIx >= 0 && m.buttonIx < len(buttons) {
				return true, m.keyMsgFromButton(buttons[m.buttonIx].id)
			}
			return true, nil
		case "esc":
			m.buttonFocus = false
			return true, nil
		default:
			return true, nil
		}
	}
	if s != "tab" && s != "shift+tab" {
		return false, nil
	}
	// Body-specific Tab handling runs before the button bar.
	if m.screen == screenDevice {
		if s == "tab" {
			if m.devFocus == 0 {
				m.devFocus = 1
				m.productSelect.selectIndex(0)
			} else {
				m.buttonFocus = true
				m.buttonIx = 0
			}
		} else {
			if m.devFocus == 1 {
				m.devFocus = 0
				m.langSelect.selectIndex(len(m.langSelect.items) - 1)
			} else {
				m.buttonFocus = true
				m.buttonIx = len(buttons) - 1
			}
		}
		return true, nil
	}
	if m.screen == screenConfirm && m.passEditing {
		return false, nil
	}
	if m.screen == screenAddress && m.firmware == device.FirmwareAlpine && m.fieldIx < 3 {
		return false, nil
	}
	if m.screen == screenAddress && m.firmware == device.FirmwareStock && m.addrEditing {
		return false, nil
	}
	if s == "tab" {
		m.buttonFocus = true
		m.buttonIx = 0
	} else {
		m.buttonFocus = true
		m.buttonIx = len(buttons) - 1
	}
	return true, nil
}

func (m *model) keyMsgFromButton(id string) tea.Cmd {
	next, cmd := m.activateButton(id)
	if updated, ok := next.(*model); ok {
		*m = *updated
	}
	return cmd
}

func (m *model) activateButton(id string) (tea.Model, tea.Cmd) {
	m.buttonFocus = false
	switch id {
	case "back":
		return m, m.keyMsg(tea.KeyEsc)
	case "next":
		return m, m.deviceNext()
	case "continue":
		if m.screen == screenFirmware {
			return m, m.firmwareContinue()
		}
		if m.screen == screenConfirm {
			if msg := m.formValidation(); msg != "" {
				m.status = msg
				return m, nil
			}
			m.status = ""
			m.screen = screenReview
			return m, nil
		}
		return m, m.keyMsg(tea.KeyEnter)
	case "install":
		if m.screen == screenApps {
			return m, m.installApps()
		}
		return m, m.keyMsg(tea.KeyEnter)
	case "join":
		if m.screen == screenWiFi {
			return m, m.joinWiFi()
		}
		return m, m.keyMsg(tea.KeyEnter)
	case "connect":
		if m.screen == screenAddress {
			return m, m.connectAddress()
		}
		return m, m.keyMsg(tea.KeyEnter)
	case "quit":
		return m, tea.Quit
	case "verify", "save":
		return m, m.keyMsg(tea.KeyEnter)
	case "rescan":
		if m.screen == screenAddress {
			return m, m.startADBDiscovery()
		}
		return m, m.keyMsgRune('r')
	case "copy":
		return m, m.keyMsgRune('c')
	case "change":
		return m, m.keyMsgRune('n')
	case "stop":
		if m.screen == screenAbort {
			m.abortIx = 1
			return m, m.keyMsg(tea.KeyEnter)
		}
		return m, m.keyMsg(tea.KeyEsc)
	case "l", "details":
		m.showLog = !m.showLog
		return m, nil
	case "wait":
		m.abortIx = 0
		return m, m.keyMsg(tea.KeyEnter)
	case "manual":
		return m, m.keyMsgRune('m')
	case "skip":
		if m.screen == screenWiFi {
			return m, m.keyMsgRune('s')
		}
		if m.screen == screenApps {
			return m, m.keyMsgRune('s')
		}
		if m.screen == screenMarusia {
			return m, m.keyMsg(tea.KeyEsc)
		}
	case "all":
		return m, m.keyMsgRune('a')
	case "none":
		return m, m.keyMsgRune('n')
	case "open":
		return m, m.keyMsg(tea.KeyCtrlO)
	case "trust":
		return m, m.keyMsgRune('y')
	case "refuse":
		return m, m.keyMsgRune('n')
	}
	return m, nil
}

func (m *model) keyMsg(t tea.KeyType) tea.Cmd {
	if handled, cmd := m.key(tea.KeyMsg{Type: t}); handled {
		m.focusField()
		return cmd
	}
	return nil
}

func (m *model) keyMsgRune(r rune) tea.Cmd {
	if handled, cmd := m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}); handled {
		m.focusField()
		return cmd
	}
	return nil
}

func (m *model) discoverADBCmd(seq uint64) tea.Cmd {
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	path := m.opts.ADBPath
	return func() tea.Msg {
		devices, err := device.ListADBDevicesVerified(ctx, path)
		return opDoneMsg{kind: opDiscoverADB, adbDevices: devices, adbScanSeq: seq, err: err}
	}
}

// startADBDiscovery starts an advisory scan. Scans are not a blocking
// operation: they never set busy, never own a screen, and each result carries
// the generation it belongs to so a delayed or competing scan cannot clear an
// active preparation or reopen a screen the user has left.
func (m *model) startADBDiscovery() tea.Cmd {
	if m.firmware != device.FirmwareStock {
		return nil
	}
	m.adbScanSeq++
	m.adbScanning = true
	m.adbErr = ""
	m.status = ""
	return tea.Batch(m.spinner.Tick, m.discoverADBCmd(m.adbScanSeq))
}

func (m *model) adbRowCount() int {
	if m.firmware != device.FirmwareStock {
		return 0
	}
	return len(m.adbDevices) + 1
}

func (m *model) adbDeviceAt(row int) (device.ADBDevice, bool) {
	if row < 0 || row >= len(m.adbDevices) {
		return device.ADBDevice{}, false
	}
	return m.adbDevices[row], true
}

func (m *model) selectedADBDevice() (device.ADBDevice, bool) {
	return m.adbDeviceAt(m.addrRow)
}

func (m *model) useTCPRow() bool {
	return m.firmware == device.FirmwareStock && m.addrRow >= len(m.adbDevices)
}

func (m *model) adbRowLabel(d device.ADBDevice) string {
	transport := m.cat.adbNetwork
	if d.USB {
		transport = m.cat.adbUSB
	}
	state := m.cat.adbReady
	switch d.State {
	case device.ADBUnauthorized:
		state = m.cat.adbUnauthorized
	case device.ADBOffline:
		state = m.cat.adbOffline
	}
	if d.State == device.ADBConnected {
		platform := d.Platform
		if platform == "" {
			platform = m.cat.adbPlatformUnknown
		}
		return fmt.Sprintf("%s · %s · %s · %s", cleanLine(d.Serial), transport, cleanLine(platform), state)
	}
	return fmt.Sprintf("%s · %s · %s", cleanLine(d.Serial), transport, state)
}

func (m *model) selectADBRow(row int) {
	if n := m.adbRowCount(); n == 0 {
		return
	}
	if row < 0 {
		row = 0
	}
	if row >= m.adbRowCount() {
		row = m.adbRowCount() - 1
	}
	m.addrRow = row
	m.addrEditing = false
	m.status = ""
	m.addrInput.Blur()
	if m.useTCPRow() {
		m.usbTransport = false
		m.usbSerial = ""
		m.usbTransportID = ""
		return
	}
	d, _ := m.selectedADBDevice()
	if d.USB {
		m.usbTransport = true
		m.usbSerial = d.Serial
		m.usbTransportID = d.TransportID
	} else {
		m.usbTransport = false
		m.usbSerial = ""
		m.usbTransportID = ""
		m.addrInput.SetValue(d.Serial)
	}
}

func (m *model) startSelectedADB() (bool, tea.Cmd) {
	if m.firmware == device.FirmwareStock {
		if m.useTCPRow() {
			if !m.addrEditing {
				m.addrEditing = true
				m.addrInput.Focus()
				return true, nil
			}
			if strings.TrimSpace(m.addrInput.Value()) == "" {
				m.status = m.cat.statusAddressEmpty
				return true, nil
			}
			m.usbTransport = false
			return true, m.startOp(opPrepare)
		}
		d, ok := m.selectedADBDevice()
		if !ok {
			return true, nil
		}
		switch d.State {
		case device.ADBConnected:
			if !device.IsVKCapsula(d.Platform) {
				m.status = m.cat.adbNotCapsula
				return true, nil
			}
			m.selectADBRow(m.addrRow)
			return true, m.startOp(opPrepare)
		case device.ADBUnauthorized:
			m.status = m.cat.adbUnauthorized
			return true, nil
		default:
			m.status = m.cat.adbOffline
			return true, nil
		}
	}
	return false, nil
}

// applyStepperError marks the current row failed without changing the
// operation's existing error handling.
func (m *model) applyStepperError() {
	if len(m.steps) == 0 {
		return
	}
	if m.stepIx >= 0 && m.stepIx < len(m.steps) {
		m.steps[m.stepIx].state = stepFailed
	}
}

// DeployPhaseLabel maps a coarse installer checkpoint onto the stepper.
func (m *model) applyDeployPhase(phase install.DeployPhase, detail string) {
	if len(m.steps) == 0 {
		return
	}
	switch phase {
	case install.DeployValidating, install.DeployStaging:
		m.markStep(stepPrepare, stepActive, m.cat.detailPrepare)
	case install.DeployCredentials:
		m.markStep(stepPrepare, stepActive, m.cat.detailCredentials)
	case install.DeployLaunching:
		m.markStep(stepPrepare, stepDone, "")
		m.markStep(stepInstall, stepActive, m.cat.detailInstall)
	case install.DeployWaiting:
		m.markStep(stepInstall, stepDone, "")
		m.markStep(stepWait, stepActive, m.cat.detailWait)
	case install.DeployFinalizing:
		m.markStep(stepWait, stepDone, "")
		m.markStep(stepVerify, stepActive, m.cat.detailVerify)
	}
}
