//go:build uidebug

package ui

import (
	"context"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/install"
)

// DebugGalleryOptions controls the manual UI gallery.
type DebugGalleryOptions struct {
	// Start is the zero-based index of the initial state.
	Start int
}

type debugState struct {
	name  string
	apply func(*model)
}

type debugGallery struct {
	states []debugState
	ix     int
	model  *model
	width  int
	height int
}

// DebugGalleryStateNames lists the states in display order.
func DebugGalleryStateNames() []string {
	states := debugGalleryStates()
	names := make([]string, len(states))
	for i, s := range states {
		names[i] = s.name
	}
	return names
}

// RunDebugGallery starts a read-mostly gallery of every TUI screen and common
// state. Commands returned by the embedded model are discarded so a debug
// action cannot contact a device. Press [ and ] to change state, r to reset.
func RunDebugGallery(ctx context.Context, opts DebugGalleryOptions) error {
	states := debugGalleryStates()
	if len(states) == 0 {
		return fmt.Errorf("no debug states")
	}
	if opts.Start < 0 {
		opts.Start = 0
	}
	if opts.Start >= len(states) {
		opts.Start = len(states) - 1
	}
	g := &debugGallery{states: states, ix: opts.Start, width: 100, height: 40}
	g.load()
	_, err := tea.NewProgram(g, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx)).Run()
	return err
}

func (g *debugGallery) load() {
	m := newModel(Options{Version: "ui-debug"})
	m.width = max(20, g.width)
	m.height = max(10, g.height-1)
	g.states[g.ix].apply(m)
	g.model = m
}

func (g *debugGallery) next(delta int) {
	n := len(g.states)
	g.ix = (g.ix + delta + n) % n
	g.load()
}

func (g *debugGallery) Init() tea.Cmd {
	return g.model.Init()
}

func (g *debugGallery) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		g.width, g.height = msg.Width, msg.Height
		if g.model != nil {
			g.model.width = max(20, msg.Width)
			g.model.height = max(10, msg.Height-1)
		}
		return g, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return g, tea.Quit
		case "[":
			g.next(-1)
			return g, nil
		case "]":
			g.next(1)
			return g, nil
		case "r":
			g.load()
			return g, nil
		}
		// Forward interaction for manual inspection but never execute a
		// command: a key must not start a real ADB, SSH or deploy operation.
		updated, _ := g.model.Update(msg)
		g.model = updated.(*model)
		return g, nil
	case tea.MouseMsg:
		msg.Y--
		if msg.Y < 0 {
			return g, nil
		}
		updated, _ := g.model.Update(msg)
		g.model = updated.(*model)
		return g, nil
	default:
		updated, cmd := g.model.Update(msg)
		g.model = updated.(*model)
		return g, cmd
	}
}

func (g *debugGallery) View() string {
	label := fmt.Sprintf("UI DEBUG  %d/%d  %s  ·  [ ] change · r reset · q quit", g.ix+1, len(g.states), g.states[g.ix].name)
	label = ansi.Truncate(cleanLine(label), max(20, g.width), "…")
	return label + "\n" + g.model.View()
}

func debugInstaller(platform device.Platform) *install.Installer {
	inst, _ := install.New(nil, nil, platform, "")
	return inst
}

func debugBackup() *device.BackupResult {
	return &device.BackupResult{
		Path:         "/Users/you/.config/capsulad-installer/backups/capsula-mini-20261209-101500.tar.gz",
		ManifestPath: "/Users/you/.config/capsulad-installer/backups/capsula-mini-20261209-101500.tar.gz.manifest.json",
		Bytes:        92 << 20,
		SHA256:       "8f7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f",
		Entries:      4312,
		Files:        3980,
		Created:      time.Date(2026, 12, 9, 10, 15, 0, 0, time.UTC),
	}
}

func debugSpaceOK() *install.SpaceCheck {
	return &install.SpaceCheck{
		AvailableBytes:  512 << 20,
		BundleBytes:     48 << 20,
		AppBytes:        24 << 20,
		ReserveBytes:    8 << 20,
		RequiredBytes:   80 << 20,
		StagedDaemon:    42 << 20,
		InstalledDaemon: 41 << 20,
		OK:              true,
	}
}

func debugSpaceLow() *install.SpaceCheck {
	return &install.SpaceCheck{
		AvailableBytes:  4 << 20,
		BundleBytes:     48 << 20,
		AppBytes:        24 << 20,
		ReserveBytes:    8 << 20,
		RequiredBytes:   80 << 20,
		StagedDaemon:    42 << 20,
		InstalledDaemon: 41 << 20,
		OK:              false,
	}
}

func debugIdentity() device.Identity {
	return device.Identity{Serial: "03104B1D40E15C55", Source: "device-tree", Hostname: "capsula-mini"}
}

func debugStock(m *model) {
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.hostname = "capsula-mini"
	m.inst = debugInstaller(device.PlatformRockchipStock)
	m.identity = debugIdentity()
	m.addrInput.SetValue("192.168.1.42")
	m.firmware = device.FirmwareStock
	m.usbTransport = false
}

func debugConfirm(m *model) {
	debugStock(m)
	m.screen = screenConfirm
	m.authState = install.AuthState{Known: true}
	m.generated = "generated-password-4Kp9-x2Qm-7VnT"
	m.passwordReady = true
	m.passMode = passGenerate
	m.space = debugSpaceOK()
	m.formIx = m.formRowIndex(rowPassGenerate)
}

func debugReview(m *model) {
	debugStock(m)
	m.screen = screenReview
	m.authState = install.AuthState{Known: true}
	m.generated = "generated-password-4Kp9-x2Qm-7VnT"
	m.passwordReady = true
	m.space = debugSpaceOK()
	m.backup = debugBackup()
	m.formIx = m.formRowIndex(rowContinue)
}

func debugWorkingSteps(m *model, phase int) {
	m.screen = screenWorking
	m.busy = true
	m.opStart = time.Now().Add(-42 * time.Second)
	m.showLog = false
	switch phase {
	case 0: // preparation
		m.op = opPrepare
		m.status = m.cat.opPrepare
		m.resetInstallSteps()
		m.markStep(stepRelease, stepDone, "")
		m.markStep(stepConnect, stepDone, "")
		m.markStep(stepCheck, stepActive, m.cat.detailCheck)
	case 1: // deployment
		m.op = opDeploy
		m.status = m.cat.opDeploy
		m.backup = debugBackup()
		m.resetDeploySteps()
		m.markStep(stepPrepare, stepDone, "")
		m.markStep(stepInstall, stepActive, m.cat.detailInstall)
	case 2: // deployment with details open
		m.op = opDeploy
		m.status = m.cat.opDeploy
		m.backup = debugBackup()
		m.resetDeploySteps()
		m.markStep(stepPrepare, stepDone, "")
		m.markStep(stepInstall, stepActive, m.cat.detailInstall)
		m.showLog = true
		m.appendLog("deploy: stopping the daemon through /etc/init.d/S99capsulad.sh stop")
		m.appendLog("deploy: installed app org.capsulad.simon (1.1.0)")
		m.appendLog("deploy: installed daemon /data/capsulad/capsulad")
		m.appendLog("deploy: restarted through /etc/init.d/S99capsulad.sh restart")
	case 3: // Wi-Fi
		m.op = opWiFiStatus
		m.status = m.cat.opWiFiStatus
		m.resetSetupSteps()
		m.markSetup(0, stepActive, m.cat.opWiFiStatus)
	case 4: // apps
		m.op = opApps
		m.status = m.cat.opApps
		m.resetSetupSteps()
		m.markSetup(0, stepDone, "")
		m.markSetup(1, stepActive, m.cat.opApps)
	}
}

func debugWiFi(m *model, connected bool) {
	m.screen = screenWiFi
	m.wifi = install.WiFi{
		Available:      true,
		State:          "disconnected",
		Interface:      "wlan0",
		APActive:       true,
		APSSID:         "Capsula-Setup-4F2A",
		APAddress:      "192.168.4.1",
		APPortalURL:    "http://192.168.4.1",
		APPasswordHint: "see the label under the speaker",
		ScanSupported:  true,
	}
	if connected {
		m.wifi.State = "connected"
		m.wifi.SSID = "Home"
		m.wifi.IPAddress = "192.168.1.50"
		m.wifi.Security = "wpa2"
	}
	m.networks = []install.Network{
		{SSID: "Home", Security: "wpa2", SignalDBM: -45, FrequencyMHz: 5180, Connected: connected},
		{SSID: "Cafe", Security: "", SignalDBM: -60, FrequencyMHz: 2412},
		{SSID: "Flat-2.4G", Security: "wpa3", SignalDBM: -72, FrequencyMHz: 2412},
	}
	m.wifiIx = 0
}

func debugApps(m *model, selected bool) {
	m.screen = screenApps
	m.inst = debugInstaller(device.PlatformRockchipStock)
	m.appSelected = map[string]bool{}
	if selected {
		m.appSelected["org.capsulad.simon"] = true
		m.appSelected["org.capsulad.marusia"] = true
		m.appSelected["org.capsulad.radio"] = true
	}
	m.appIx = 0
}

func debugSummary(m *model, errors bool) {
	debugStock(m)
	m.screen = screenSummary
	m.generated = "generated-password-4Kp9-x2Qm-7VnT"
	m.passMode = passGenerate
	m.fingerprint = "A1:B2:C3:D4:E5:F6:07:18:29:3A:4B:5C:6D:7E:8F:90:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00"
	m.wifi = install.WiFi{State: "connected", SSID: "Home", IPAddress: "192.168.1.50"}
	m.backup = debugBackup()
	m.inst.CertificateNames = []string{"capsula-mini.local", "192.168.1.50"}
	m.appResults = []install.AppResult{
		{ID: "org.capsulad.simon", Name: "Simon Says", Version: "1.1.0", Status: "installed"},
		{ID: "org.capsulad.radio", Name: "Internet Radio", Version: "2.0.1", Status: "installed"},
		{ID: "org.capsulad.marusia", Name: "Marusia", Version: "1.4.0", Status: "installed"},
	}
	m.marusia = install.MarusiaResult{Migrated: true, Detail: "existing stock session migrated; vendor file left in place"}
	if errors {
		m.appError = "1 of 3 selected apps did not install"
		m.appResults[1] = install.AppResult{
			ID: "org.capsulad.radio", Name: "Internet Radio", Version: "2.0.1",
			Status: "failed", Detail: "install: package manifest missing libexec/radio",
		}
	}
}

func debugError(m *model, kind opKind) {
	debugStock(m)
	m.screen = screenError
	m.errOp = kind
	m.errIx = 0
	m.errCanBack = true
	m.errCanSkip = true
	m.errCanAddr = kind == opDeploy || kind == opWiFiStatus || kind == opWiFiConnect
	m.backScreen = screenReview
	switch kind {
	case opPrepare:
		m.errText = "identify board: cat /proc/device-tree/compatible: exit 1"
		m.backScreen = screenAddress
		m.errCanSkip = false
		m.errCanAddr = false
	case opDeploy:
		m.errText = "deployment failed (exit 1): capsulad-cli: staged daemon does not run (fatal error: out of memory allocating heap arena map)"
		m.deploy = &install.DeployResult{
			Attempt: "7c1d...e4a2",
			LogPath: "/tmp/capsulad-installer/deploy-7c1d...e4a2.log",
			Exit:    1,
			Log:     "capsulad deploy: installing\ncapsulad-cli: staged daemon does not run\nexit=1\n",
		}
		m.deployTail = m.deploy.Log
		m.errCanBack = true
	case opWiFiStatus, opWiFiConnect:
		m.errText = "Wi-Fi did not report a connected state with an address within 1m0s (last error: authentication failed)"
		m.backScreen = screenWiFi
		m.wifi = install.WiFi{APActive: true, APSSID: "Capsula-Setup-4F2A", APPasswordHint: "see the label under the speaker"}
	case opApps:
		m.errText = "1 of 3 selected apps did not install"
		m.backScreen = screenApps
	case opMarusiaProbe, opMarusiaToken:
		m.errText = "set Marusia token: settings command failed (exit 1)"
		m.backScreen = screenMarusia
	case opChangePassword:
		m.errText = "auth set-password failed (exit 1)"
		m.backScreen = screenChangePassword
		m.errCanBack = true
		m.errCanSkip = false
		m.errCanAddr = false
	}
}

func debugGalleryStates() []debugState {
	return []debugState{
		{"device / English + Mini", func(m *model) { m.screen = screenDevice }},
		{"device / Russian", func(m *model) { m.setLanguage(langRU); m.screen = screenDevice }},
		{"device / Fat Capsula selected", func(m *model) { m.screen = screenDevice; m.fatCapsula = true }},
		{"firmware / Mini stock", func(m *model) { m.screen = screenFirmware; m.firmwareIx = 0 }},
		{"firmware / Mini Alpine", func(m *model) { m.screen = screenFirmware; m.firmwareIx = 1 }},
		{"address / ADB devices", func(m *model) {
			m.firmware = device.FirmwareStock
			m.screen = screenAddress
			m.adbDevices = []device.ADBDevice{
				{Serial: "capsula-03104B1D40E15C55", State: device.ADBConnected, USB: true, TransportID: "1", Platform: "Capsule-14"},
				{Serial: "192.168.1.50:5555", State: device.ADBConnected, Platform: "Capsule-15"},
				{Serial: "capsula-other", State: device.ADBUnauthorized, USB: true, TransportID: "2"},
			}
			m.addrRow = 0
			m.selectADBRow(0)
		}},
		{"address / scanning", func(m *model) {
			m.firmware = device.FirmwareStock
			m.screen = screenAddress
			m.adbScanning = true
		}},
		{"address / no devices", func(m *model) {
			m.firmware = device.FirmwareStock
			m.screen = screenAddress
			m.addrEditing = true
		}},
		{"address / scan error + manual TCP", func(m *model) {
			m.firmware = device.FirmwareStock
			m.screen = screenAddress
			m.addrEditing = true
			m.adbErr = "adb devices: adb: command not found"
			m.status = fmt.Sprintf(m.cat.adbScanFailedFormat, "adb: command not found")
		}},
		{"address / unauthorized device", func(m *model) {
			m.firmware = device.FirmwareStock
			m.screen = screenAddress
			m.adbDevices = []device.ADBDevice{{Serial: "capsula-unauthorized", State: device.ADBUnauthorized, USB: true}}
			m.addrRow = 0
			m.usbTransport = true
			m.usbSerial = "capsula-unauthorized"
			m.status = m.cat.adbUnauthorized
		}},
		{"address / Alpine SSH", func(m *model) {
			m.firmware = device.FirmwareAlpine
			m.screen = screenAddress
			m.addrInput.SetValue("192.168.1.42")
			m.sshUserInput.SetValue("root")
		}},
		{"options / generated password", func(m *model) { debugConfirm(m) }},
		{"options / keep existing", func(m *model) {
			debugConfirm(m)
			m.authState = install.AuthState{Configured: true, Known: true}
			m.passMode = passKeep
			m.formIx = m.formRowIndex(rowPassKeep)
		}},
		{"options / custom password editing", func(m *model) {
			debugConfirm(m)
			m.passMode = passCustom
			m.passwordReady = false
			m.passEditing = true
			m.customPass.SetValue("my-own-password")
			m.formIx = m.formRowIndex(rowPassCustom)
			m.focusField()
		}},
		{"options / low space + identity warning", func(m *model) {
			debugConfirm(m)
			m.space = debugSpaceLow()
			m.identity = device.Identity{Hostname: "capsula-mini"}
			m.identityRequired = true
			m.formIx = m.formRowIndex(rowForce)
		}},
		{"options / Russian", func(m *model) {
			debugConfirm(m)
			m.setLanguage(langRU)
			m.formIx = m.formRowIndex(rowJingle)
		}},
		{"review / stock with backup", func(m *model) { debugReview(m) }},
		{"review / Alpine, no backup", func(m *model) {
			m.det = device.Detection{Platform: device.PlatformAmlogicAlpine, Arch: "aarch64"}
			m.hostname = "capsula-mini"
			m.inst = debugInstaller(device.PlatformAmlogicAlpine)
			m.identity = debugIdentity()
			m.screen = screenReview
			m.generated = "generated-password-4Kp9-x2Qm-7VnT"
			m.passwordReady = true
			m.space = debugSpaceOK()
			m.formIx = m.formRowIndex(rowContinue)
		}},
		{"review / low space", func(m *model) {
			debugReview(m)
			m.space = debugSpaceLow()
			m.forceInstall = true
		}},
		{"review / legacy /data/capsdemo migration", func(m *model) {
			debugReview(m)
			if m.inst != nil {
				m.inst.Plan.MigrateCapsdemo = true
			}
		}},
		{"review / Fat Capsula", func(m *model) {
			m.det = device.Detection{Platform: device.PlatformFatCapsulaStock, Arch: "aarch64"}
			m.hostname = "capsula-fat"
			m.inst = debugInstaller(device.PlatformFatCapsulaStock)
			m.identity = device.Identity{Serial: "FAT123456789", Source: "device-tree", Hostname: "capsula-fat"}
			m.screen = screenReview
			m.backup = debugBackup()
			m.space = debugSpaceOK()
		}},
		{"review / v1.0.0 keep-password migration", func(m *model) {
			debugReview(m)
			m.authState = install.AuthState{Configured: true, Known: true, Scheme: "argon2id"}
			m.passMode = passKeep
			m.migration = install.CredentialMigration{Needed: true, Configured: true, InstalledVersion: "1.0.0", TargetVersion: "1.1.0", InstalledKnown: true, TargetKnown: true}
		}},
		{"kept password / normal", func(m *model) {
			m.screen = screenKeptPassword
			m.authState = install.AuthState{Configured: true, Known: true}
			m.passMode = passKeep
		}},

		{"working / preparing", func(m *model) {
			debugStock(m)
			debugWorkingSteps(m, 0)
			m.progress = "deploy-bundle.tar.gz  18.4 MB / 48.0 MB"
		}},
		{"working / deploying", func(m *model) { debugStock(m); debugWorkingSteps(m, 1) }},
		{"working / deploying + log", func(m *model) { debugStock(m); debugWorkingSteps(m, 2) }},
		{"working / Wi-Fi", func(m *model) { debugStock(m); debugWorkingSteps(m, 3) }},
		{"working / apps", func(m *model) { debugStock(m); debugWorkingSteps(m, 4) }},
		{"password / generated", func(m *model) {
			debugStock(m)
			m.screen = screenShowPassword
			m.generated = "generated-password-4Kp9-x2Qm-7VnT"
			m.passMode = passGenerate
		}},
		{"password / existing kept", func(m *model) {
			debugStock(m)
			m.screen = screenShowPassword
			m.passMode = passKeep
		}},
		{"change password", func(m *model) {
			debugStock(m)
			m.screen = screenChangePassword
			m.customPass.SetValue("new-password")
			m.focusField()
		}},
		{"Wi-Fi / networks + setup AP", func(m *model) { debugWiFi(m, false) }},
		{"Wi-Fi / Russian networks", func(m *model) { debugWiFi(m, false); m.setLanguage(langRU) }},
		{"Wi-Fi / already connected", func(m *model) { debugWiFi(m, true) }},
		{"Wi-Fi / no scan results", func(m *model) {
			debugWiFi(m, false)
			m.networks = nil
		}},
		{"Wi-Fi / passphrase", func(m *model) {
			debugWiFi(m, false)
			m.screen = screenWiFiPass
			m.wifiSecurity = "wpa2"
			m.wifiPassInput.SetValue("my-secret-passphrase")
			m.focusField()
		}},
		{"Wi-Fi / manual network", func(m *model) {
			debugWiFi(m, false)
			m.screen = screenWiFiManual
			m.wifiManual = true
			m.wifiSSIDInput.SetValue("Home")
		}},
		{"Wi-Fi / manual open network", func(m *model) {
			debugWiFi(m, false)
			m.screen = screenWiFiManual
			m.wifiManual = true
			m.wifiOpen = true
			m.wifiSSIDInput.SetValue("Cafe")
		}},
		{"apps / none selected", func(m *model) { debugApps(m, false) }},
		{"apps / selected", func(m *model) { debugApps(m, true) }},
		{"Marusia / token", func(m *model) {
			debugStock(m)
			m.screen = screenMarusia
			m.marusiaToken.SetValue("vk1.a.debug-token")
			m.focusField()
		}},
		{"summary / success", func(m *model) { debugSummary(m, false) }},
		{"summary / Russian success", func(m *model) { debugSummary(m, false); m.setLanguage(langRU) }},
		{"summary / app errors", func(m *model) { debugSummary(m, true) }},
		{"summary / USB, no certificate URL", func(m *model) {
			debugSummary(m, false)
			m.usbTransport = true
			m.inst.CertificateNames = nil
		}},
		{"error / preparation", func(m *model) { debugError(m, opPrepare) }},
		{"error / deployment with log", func(m *model) { debugError(m, opDeploy) }},
		{"error / Russian deployment", func(m *model) { debugError(m, opDeploy); m.setLanguage(langRU) }},
		{"error / Wi-Fi", func(m *model) { debugError(m, opWiFiConnect) }},
		{"error / apps", func(m *model) { debugError(m, opApps) }},
		{"error / Marusia", func(m *model) { debugError(m, opMarusiaToken) }},
		{"error / password", func(m *model) { debugError(m, opChangePassword) }},
		{"host key / trust prompt", func(m *model) {
			m.screen = screenHostKey
			m.hostKey = &hostKeyMsg{
				host:        "192.168.1.42:22",
				fingerprint: "SHA256:7f3a9c2e1b4d6f8a0c5e2d9b7a4f1c8e6d3b0a9f7c5e2d1b8a6f4c3e2d1b0a9f",
				reply:       make(chan bool, 1),
			}
		}},
		{"abort / detached deployment", func(m *model) {
			debugStock(m)
			m.screen = screenAbort
			m.busy = true
			m.op = opDeploy
			m.prevScreen = screenWorking
		}},
		{"abort / non-deploy step", func(m *model) {
			debugStock(m)
			m.screen = screenAbort
			m.busy = true
			m.op = opPrepare
			m.prevScreen = screenWorking
		}},
	}
}
