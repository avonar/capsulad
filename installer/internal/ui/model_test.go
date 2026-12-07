package ui

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/install"
	"capsulad/installer/internal/release"
)

func TestFatCapsulaSelectionRouteAndMiniFirmware(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40

	m.firstIx = 2
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware || !m.fatCapsula {
		t.Fatalf("select Fat Capsula: screen=%v fatCapsula=%v", m.screen, m.fatCapsula)
	}
	firmwareView := m.View()
	if !strings.Contains(firmwareView, m.cat.firmwareStock) || strings.Contains(firmwareView, m.cat.firmwareAlpine) {
		t.Fatalf("Fat firmware choices must be stock-only: %q", firmwareView)
	}
	if !strings.Contains(firmwareView, "microphone") || !strings.Contains(firmwareView, "ring") {
		t.Fatalf("Fat limitations must be shown before install: %q", firmwareView)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.firmwareIx != 0 {
		t.Fatalf("Fat firmware cursor = %d, want stock only", m.firmwareIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress || m.firmware != device.FirmwareStock {
		t.Fatalf("Fat firmware selection: screen=%v firmware=%v", m.screen, m.firmware)
	}
	if !strings.Contains(m.View(), "<address>:5555") {
		t.Fatal("Fat Capsula should use the stock ADB address path")
	}

	m.setLanguage(langRU)
	if !strings.Contains(m.View(), "Адрес устройства") {
		t.Fatal("Russian address translation was not applied")
	}
	m.screen = screenDevice
	m.firstIx = 2
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware || !m.fatCapsula {
		t.Fatalf("Russian Fat Capsula route: screen=%v fatCapsula=%v", m.screen, m.fatCapsula)
	}
	if !strings.Contains(m.View(), "Известные ограничения") || !strings.Contains(m.View(), "микрофона") {
		t.Fatalf("Russian Fat limitations are missing: %q", m.View())
	}
	m.screen = screenDevice
	m.firstIx = 3
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware || m.fatCapsula {
		t.Fatalf("select Mini: screen=%v fatCapsula=%v", m.screen, m.fatCapsula)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.firmwareIx != 1 {
		t.Fatalf("Mini firmware cursor = %d, want Alpine option", m.firmwareIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress || m.firmware != device.FirmwareAlpine {
		t.Fatalf("Mini Alpine route: screen=%v firmware=%v", m.screen, m.firmware)
	}
}

func TestFatCapsulaRouteShowsLimitationsBeforeInstall(t *testing.T) {
	m := newModel(Options{ConfigDir: t.TempDir()})
	m.width, m.height = 100, 40
	m.firstIx = 2
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware || !m.fatCapsula {
		t.Fatalf("select Fat Capsula: screen=%v fatCapsula=%v", m.screen, m.fatCapsula)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress || m.firmware != device.FirmwareStock {
		t.Fatalf("select Fat stock: screen=%v firmware=%v", m.screen, m.firmware)
	}
	inst, err := install.New(noopDevice{}, nil, device.PlatformFatCapsulaStock, m.opts.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	space := install.SpaceCheck{AvailableBytes: 1 << 30, RequiredBytes: 8 << 20, OK: true}
	if _, _ = m.Update(opDoneMsg{
		kind: opPrepare, inst: inst, space: &space,
		det:      device.Detection{Platform: device.PlatformFatCapsulaStock, Arch: "aarch64"},
		auth:     install.AuthState{Configured: false, Known: true},
		host:     "capsula-fat",
		identity: device.Identity{Serial: "FAT12345", Hostname: "capsula-fat"},
	}); m.screen != screenConfirm {
		t.Fatalf("prepare -> %v, want options", m.screen)
	}
	m.formIx = len(m.formRows()) - 1
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenReview {
		t.Fatalf("continue -> %v, want installation summary", m.screen)
	}
	view := m.View()
	if !strings.Contains(view, "Fat Capsula") || !strings.Contains(view, "microphone") || !strings.Contains(view, "ring") {
		t.Fatalf("Fat limitations missing before install: %q", view)
	}
}
func TestFatCapsulaRequiresARealReleaseBundle(t *testing.T) {
	manifest := &release.Manifest{
		Firmwares: map[string]release.Platform{
			"rockchip-stock": {},
		},
	}
	if err := requireFatCapsulaBundle(true, manifest); err == nil {
		t.Fatal("Fat Capsula must not proceed when the selected release has no bundle")
	}
	manifest.Firmwares[string(device.PlatformFatCapsulaStock)] = release.Platform{}
	if err := requireFatCapsulaBundle(true, manifest); err != nil {
		t.Fatalf("Fat Capsula bundle in manifest rejected: %v", err)
	}
	if err := requireFatCapsulaBundle(false, manifest); err != nil {
		t.Fatalf("Mini route should not require a Fat Capsula bundle: %v", err)
	}
}

func TestCustomPasswordEditing(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passGenerate
	m.passwordReady = true

	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.formIx != 1 {
		t.Fatalf("down selected row %d, want custom password", m.formIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); !m.passEditing {
		t.Fatal("enter on 'Set my own' should start custom-password editing")
	}
	if m.focusedInput() == nil {
		t.Fatal("custom-password field is not focused")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a-long-password")}); m.customPass.Value() != "a-long-password" {
		t.Fatalf("typed password = %q", m.customPass.Value())
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); !m.passwordReady || m.passEditing {
		t.Fatalf("password not captured: ready=%v editing=%v", m.passwordReady, m.passEditing)
	}
}

func TestCtrlCConfirmsWhileBusy(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.busy = true
	m.screen = screenWorking
	m.cancel = func() {}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC}); m.screen != screenAbort {
		t.Fatalf("screen = %v, want abort confirmation", m.screen)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")}); m.screen != screenWorking {
		t.Fatalf("declining abort returned to %v", m.screen)
	}
}

func TestAllScreensRender(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.generated = "generated-password-1234"
	m.passwordReady = true
	m.screen = screenConfirm
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.hostKey = &hostKeyMsg{host: "10.0.0.2:22", fingerprint: "SHA256:abc", reply: make(chan bool, 1)}

	for _, s := range []screen{
		screenDevice, screenFirmware, screenAddress, screenConfirm, screenReview, screenWorking,
		screenShowPassword, screenChangePassword, screenWiFi, screenWiFiPass, screenWiFiManual, screenApps,
		screenMarusia, screenSummary, screenError, screenHostKey, screenAbort,
	} {
		m.screen = s
		view := m.View()
		if strings.TrimSpace(view) == "" {
			t.Fatalf("screen %v rendered nothing", s)
		}
	}
}

func TestOSC52HasNoNewline(t *testing.T) {
	if strings.ContainsAny(osc52("secret"), "\r\n") {
		t.Fatal("OSC 52 payload must stay one line")
	}
}

type noopDevice struct{}

func (noopDevice) Connect(context.Context) error { return nil }
func (noopDevice) Run(context.Context, device.Command) (device.Result, error) {
	return device.Result{}, nil
}
func (noopDevice) Push(context.Context, string, string) error { return nil }
func (noopDevice) Addr() string                               { return "192.168.1.20:5555" }
func (noopDevice) Kind() string                               { return "adb" }
func (noopDevice) Close() error                               { return nil }

// blockingReviewDevice prevents deployment from advancing beyond its first
// identity read, without contacting or modifying a device.
type blockingReviewDevice struct {
	noopDevice
	started chan struct{}
	once    sync.Once
}

func (d *blockingReviewDevice) Run(ctx context.Context, _ device.Command) (device.Result, error) {
	d.once.Do(func() { close(d.started) })
	<-ctx.Done()
	return device.Result{}, ctx.Err()
}

type reviewObservation struct {
	screen screen
	view   string
}

// observeReviewModel runs the real model in Bubble Tea's event loop while
// recording what the user can see after each key.
type observeReviewModel struct {
	model *model
	keys  chan reviewObservation
}

func (o *observeReviewModel) Init() tea.Cmd { return o.model.Init() }
func (o *observeReviewModel) View() string  { return o.model.View() }
func (o *observeReviewModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := o.model.Update(msg)
	if _, ok := msg.(tea.KeyMsg); ok {
		o.keys <- reviewObservation{o.model.screen, o.model.View()}
	}
	return o, cmd
}

func TestKeepPasswordReviewRemainsResponsive(t *testing.T) {
	for _, stopKey := range []tea.KeyType{tea.KeyEsc, tea.KeyCtrlC} {
		t.Run(tea.KeyMsg{Type: stopKey}.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			programCtx, cancelProgram := context.WithCancel(context.Background())
			defer cancel()
			defer cancelProgram()
			dev := &blockingReviewDevice{started: make(chan struct{})}
			inst, err := install.New(dev, nil, device.PlatformRockchipStock, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			m := newModel(Options{})
			m.ctx, m.cancel = ctx, cancel
			m.width, m.height = 100, 40
			m.inst = inst
			m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
			m.authState = install.AuthState{Configured: true, Known: true}
			m.passMode = passKeep
			m.screen = screenConfirm
			m.formIx = m.formRowIndex(rowContinue)
			observed := &observeReviewModel{model: m, keys: make(chan reviewObservation, 4)}
			p := tea.NewProgram(observed, tea.WithContext(programCtx), tea.WithInput(nil), tea.WithOutput(io.Discard))
			m.prog = p
			done := make(chan struct{})
			var runErr error
			go func() {
				_, runErr = p.Run()
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				cancelProgram()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("installer program did not exit during cleanup")
				}
			})

			press := func(key tea.KeyType) reviewObservation {
				t.Helper()
				go p.Send(tea.KeyMsg{Type: key})
				select {
				case got := <-observed.keys:
					return got
				case <-time.After(2 * time.Second):
					t.Fatal("installer stopped responding to keyboard input")
					return reviewObservation{}
				}
			}
			if got := press(tea.KeyEnter); got.screen != screenReview || !strings.Contains(got.view, "Install capsulad") {
				t.Fatalf("continue did not show installation review: %+v", got)
			}
			select {
			case <-dev.started:
				t.Fatal("device accessed before installation was confirmed")
			default:
			}
			if got := press(tea.KeyEsc); got.screen != screenConfirm {
				t.Fatalf("escape from review returned to %v", got.screen)
			}
			if got := press(tea.KeyEnter); got.screen != screenReview {
				t.Fatalf("return to review: screen %v", got.screen)
			}
			if got := press(tea.KeyEnter); got.screen != screenWorking || !strings.Contains(got.view, m.cat.opDeploy) {
				t.Fatalf("install did not show deployment progress: %+v", got)
			}
			select {
			case <-dev.started:
			case <-time.After(2 * time.Second):
				t.Fatal("deployment did not reach the identity check")
			}
			if got := press(stopKey); got.screen != screenAbort {
				t.Fatalf("stop key did not open stop dialog: screen %v", got.screen)
			}
			press(tea.KeyCtrlC)
			select {
			case <-done:
				if runErr != nil {
					t.Fatalf("installer program exited: %v", runErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("installer program did not quit after confirming stop")
			}
		})
	}
}

type uiReleaseProvider struct {
	bundle release.Artifact
}

func (p *uiReleaseProvider) Version() string { return "test" }
func (p *uiReleaseProvider) Bundle(context.Context, string) (release.Artifact, error) {
	return p.bundle, nil
}
func (p *uiReleaseProvider) App(context.Context, string, string) (release.Artifact, error) {
	return release.Artifact{}, errors.New("unexpected app fetch")
}
func (p *uiReleaseProvider) Apps(string) ([]release.AppRef, error) { return nil, nil }

type stockPreflightDevice struct{ noopDevice }

func (stockPreflightDevice) Run(_ context.Context, cmd device.Command) (device.Result, error) {
	if len(cmd.Args) > 0 && cmd.Args[0] == "df" {
		return device.Result{Stdout: []byte("Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/data 1000000 100 900000 1% /data\n")}, nil
	}
	return device.Result{}, nil
}

func TestMissingOptionalAppsManifestFallsBackToCoreProviderForStockPreflight(t *testing.T) {
	bundlePath := filepath.Join(t.TempDir(), "bundle.tar.gz")
	file, err := os.Create(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "capsulad", Typeflag: tar.TypeReg, Mode: 0o755, Size: 6}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("daemon")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	core := &uiReleaseProvider{bundle: release.Artifact{Path: bundlePath}}
	appsErr := errors.New("optional app manifest unavailable")
	provider, err := selectAppProvider(core, nil, appsErr, false)
	if err != nil {
		t.Fatalf("optional app manifest error: %v", err)
	}
	if provider != core {
		t.Fatal("missing optional app manifest should retain the core provider")
	}
	if got, err := selectAppProvider(core, nil, appsErr, true); err != appsErr || got != nil {
		t.Fatalf("explicit app channel error = (%v, %v), want (nil, original error)", got, err)
	}

	inst, err := install.New(stockPreflightDevice{}, provider, device.PlatformRockchipStock, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	space, err := inst.PreflightStock(context.Background())
	if err != nil {
		t.Fatalf("stock preflight with core provider fallback: %v", err)
	}
	if !space.OK || space.StagedDaemon != 6 {
		t.Fatalf("stock preflight = %+v", space)
	}
}

func TestOpDoneTransitions(t *testing.T) {
	m := newModel(Options{ConfigDir: t.TempDir()})
	m.width, m.height = 100, 40
	inst, err := install.New(noopDevice{}, nil, device.PlatformRockchipStock, m.opts.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	space := install.SpaceCheck{AvailableBytes: 1 << 30, RequiredBytes: 8 << 20, OK: true}
	if _, _ = m.Update(opDoneMsg{
		kind: opPrepare, inst: inst, space: &space,
		det:      device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"},
		auth:     install.AuthState{Configured: false, Known: true},
		host:     "capsula-mini",
		identity: device.Identity{Serial: "SN12345", Hostname: "capsula-mini"},
	}); m.screen != screenConfirm {
		t.Fatalf("prepare -> %v, want confirm", m.screen)
	}
	if m.generated == "" {
		t.Fatal("prepare did not generate a password")
	}
	if !strings.Contains(m.View(), "Installation options") {
		t.Fatal("options form missing")
	}
	// The form is step 4; continuing opens the separate installation summary.
	m.formIx = len(m.formRows()) - 1
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenReview {
		t.Fatalf("continue -> %v, want installation summary", m.screen)
	}
	if !strings.Contains(m.View(), "Install capsulad") {
		t.Fatal("installation summary missing")
	}

	if _, _ = m.Update(opDoneMsg{kind: opDeploy, deploy: &install.DeployResult{Exit: 0}, fingerprint: "AA:BB"}); m.screen != screenShowPassword {
		t.Fatalf("deploy -> %v, want password", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{
		kind:     opWiFiStatus,
		wifi:     install.WiFi{State: "disconnected", APActive: true, APSSID: "Capsula", APPasswordHint: "hint"},
		networks: []install.Network{{SSID: "Home", Security: "wpa2", SignalDBM: -40}},
	}); m.screen != screenWiFi {
		t.Fatalf("wifi status -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opWiFiConnect, wifi: install.WiFi{State: "connected", SSID: "Home", IPAddress: "192.168.1.21"}}); m.screen != screenApps {
		t.Fatalf("wifi connect -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opApps, results: []install.AppResult{{ID: "org.capsulad.simon", Name: "Simon Says", Status: "installed"}}}); m.screen != screenSummary {
		t.Fatalf("apps -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opMarusiaProbe, marusia: install.MarusiaResult{Skipped: true}}); m.screen != screenMarusia {
		t.Fatalf("marusia probe -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opMarusiaToken, marusia: install.MarusiaResult{TokenSet: true}}); m.screen != screenSummary {
		t.Fatalf("marusia token -> %v", m.screen)
	}
	m.screen = screenChangePassword
	m.pendingPass = "a-long-password"
	if _, _ = m.Update(opDoneMsg{kind: opChangePassword}); m.screen != screenShowPassword || m.generated != "a-long-password" {
		t.Fatalf("change password -> %v, generated=%q", m.screen, m.generated)
	}
	if m.pendingPass != "" {
		t.Fatal("pending password was not cleared")
	}

	if _, _ = m.Update(opDoneMsg{kind: opDeploy, err: errors.New("boom")}); m.screen != screenError {
		t.Fatalf("deploy error -> %v", m.screen)
	}
	if !m.errCanAddr {
		t.Fatal("deploy error should offer address re-entry")
	}
	if !m.errCanBack || m.backScreen != screenReview {
		t.Fatalf("deploy error back target = %v (canBack=%v), want installation summary", m.backScreen, m.errCanBack)
	}
}

func TestWiFiSecuritySelection(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40

	// An open scan result joins with the explicit open mode.
	m.screen = screenWiFi
	m.networks = []install.Network{{SSID: "Cafe", Security: "", SignalDBM: -50}}
	m.wifiIx = 0
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil || m.wifiSecurity != "open" || m.screen != screenWorking {
		t.Fatalf("open selection: security=%q screen=%v cmd=%v", m.wifiSecurity, m.screen, cmd)
	}

	// A secured scan result keeps its mode and asks for a passphrase.
	m.busy = false
	m.screen = screenWiFi
	m.networks = []install.Network{{SSID: "Home", Security: "WPA2", SignalDBM: -40}}
	m.wifiIx = 0
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiPass || m.wifiSecurity != "WPA2" {
		t.Fatalf("secured selection: security=%q screen=%v", m.wifiSecurity, m.screen)
	}

	// Manual open entry also passes open explicitly.
	m.screen = screenWiFiManual
	m.wifiManual = true
	m.wifiOpen = true
	m.wifiSSIDInput.SetValue("Cafe")
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil || m.wifiSecurity != "open" || m.screen != screenWorking {
		t.Fatalf("manual open: security=%q screen=%v cmd=%v", m.wifiSecurity, m.screen, cmd)
	}

	// Manual secured entry leaves the backend's WPA2 default.
	m.busy = false
	m.wifiOpen = false
	m.screen = screenWiFiManual
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiPass || m.wifiSecurity != "" {
		t.Fatalf("manual secured: security=%q screen=%v", m.wifiSecurity, m.screen)
	}
}

func TestFirstScreenArrowOrderAndLanguage(t *testing.T) {
	m := newModel(Options{})
	if m.firstIx != 0 {
		t.Fatalf("default row = %d, want English", m.firstIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.firstIx != 1 {
		t.Fatalf("down selected row %d, want Russian", m.firstIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.lang != langRU || m.screen != screenDevice {
		t.Fatalf("selecting Russian: lang=%v screen=%v", m.lang, m.screen)
	}
	if !strings.Contains(m.View(), "Выберите язык и устройство") {
		t.Fatal("Russian catalog was not applied")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp}); m.firstIx != 0 {
		t.Fatalf("row = %d, want English", m.firstIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.lang != langEN {
		t.Fatalf("selecting English: lang=%v", m.lang)
	}
	m.firstIx = 3
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware {
		t.Fatalf("enter on Mini -> %v, want firmware", m.screen)
	}
}

func TestMarusiaTokenFocus(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWorking
	if _, _ = m.Update(opDoneMsg{kind: opMarusiaProbe, marusia: install.MarusiaResult{Skipped: true}}); m.screen != screenMarusia {
		t.Fatalf("screen = %v, want Marusia", m.screen)
	}
	if m.focusedInput() == nil {
		t.Fatal("Marusia token field was not focused")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("tok")}); m.marusiaToken.Value() != "tok" {
		t.Fatalf("token value = %q", m.marusiaToken.Value())
	}
}

func TestChangePasswordKeepsAppliedValue(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenShowPassword
	m.passMode = passCustom
	m.customPass.SetValue("applied-password")
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")}); m.screen != screenChangePassword {
		t.Fatalf("screen = %v, want change password", m.screen)
	}
	if m.passMode != passGenerate || m.generated != "applied-password" {
		t.Fatalf("applied value lost: mode=%v generated=%q", m.passMode, m.generated)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenShowPassword {
		t.Fatalf("screen = %v, want password", m.screen)
	}
	if m.chosenPassword() != "applied-password" {
		t.Fatalf("chosen password = %q", m.chosenPassword())
	}
}

func TestIdentityAcknowledgement(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 50
	m.screen = screenConfirm
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.identity = device.Identity{Hostname: "capsula-mini"}
	m.identityRequired = true
	m.passMode = passGenerate
	m.generated = "generated-password-1234"
	m.passwordReady = true

	// Letter shortcuts are gone; only arrow navigation and enter work.
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")}); m.identityAck {
		t.Fatal("x should not toggle the identity row")
	}

	m.formIx = len(m.formRows()) - 1
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenConfirm {
		t.Fatalf("continue without identity acknowledgement -> %v", m.screen)
	}
	if !strings.Contains(m.status, "stable serial") {
		t.Fatalf("status = %q", m.status)
	}
	if m.formIx != m.formRowIndex(rowIdentityAck) {
		t.Fatalf("cursor moved to %d, want the identity row", m.formIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); !m.identityAck {
		t.Fatal("enter did not acknowledge the identity warning")
	}
	m.formIx = len(m.formRows()) - 1
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenReview {
		t.Fatalf("continue after acknowledgement -> %v, want summary", m.screen)
	}
}

func TestSanitizesUntrustedTerminalText(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 50
	m.screen = screenWiFi
	m.networks = []install.Network{{
		SSID:      "evil\x1b]52;c;Zm9v\x07Home",
		Security:  "wpa2\x1b[31m",
		SignalDBM: -40,
	}}
	view := m.View()
	if strings.Contains(view, "\x1b]52") || strings.Contains(view, "\x07") {
		t.Fatalf("control sequence reached the view: %q", view)
	}
	if !strings.Contains(view, "evil") || !strings.Contains(view, "Home") {
		t.Fatalf("sanitising dropped the visible text: %q", view)
	}

	m.screen = screenShowPassword
	m.passMode = passGenerate
	m.generated = "pass\x1b[31m"
	view = m.View()
	if strings.Contains(view, "pass\x1b[31m") || !strings.Contains(view, `pass\x1b[31m`) {
		t.Fatalf("password control bytes were not escaped: %q", view)
	}
	if got := escapeControls("a\x1b\x07b"); got != `a\x1b\x07b` {
		t.Fatalf("escapeControls = %q", got)
	}

	m.logs = nil
	m.appendLog("line\x1b]52;c;bad\x07ok")
	if strings.Contains(strings.Join(m.logs, "\n"), "\x1b") || strings.Contains(strings.Join(m.logs, "\n"), "\x07") {
		t.Fatalf("log retained controls: %q", m.logs)
	}
}

func TestSecondCtrlCStopsImmediately(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.busy = true
	m.screen = screenWorking
	m.cancel = func() {}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC}); m.screen != screenAbort || m.prevScreen != screenWorking {
		t.Fatalf("first ctrl+c: screen=%v prev=%v", m.screen, m.prevScreen)
	}
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil || !m.aborted {
		t.Fatalf("second ctrl+c should stop immediately: aborted=%v cmd=%v", m.aborted, cmd)
	}
	if m.abortedDeploy {
		t.Fatal("a non-deploy step must not be reported as a detached deployment")
	}
}

func TestManualSSIDThenPassphraseTyping(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFi
	m.networks = nil
	m.wifiIx = 0

	// Enter on the synthetic "manual" row opens the SSID form.
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiManual {
		t.Fatalf("screen = %v, want manual SSID", m.screen)
	}
	if m.focusedInput() != &m.wifiSSIDInput {
		t.Fatal("SSID field is not focused")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("HomeNet")})
	if m.wifiSSIDInput.Value() != "HomeNet" {
		t.Fatalf("SSID value = %q", m.wifiSSIDInput.Value())
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiPass {
		t.Fatalf("screen = %v, want passphrase", m.screen)
	}
	// Regression: the passphrase field must receive focus after the manual
	// SSID form, otherwise every typed character is dropped.
	if m.focusedInput() != &m.wifiPassInput {
		t.Fatal("passphrase field is not focused after manual SSID entry")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("secret-pass")})
	if m.wifiPassInput.Value() != "secret-pass" {
		t.Fatalf("passphrase value = %q", m.wifiPassInput.Value())
	}
}

func TestFormAndSummaryFitSmallTerminal(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 80, 24
	m.screen = screenConfirm
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.generated = "generated-password-1234"
	m.passwordReady = true
	m.passMode = passGenerate
	m.backup = &device.BackupResult{
		Path:    "/Users/me/.config/capsulad-installer/backups/capsula-mini-20261123.tar.gz",
		Bytes:   12 << 20,
		Entries: 34,
	}
	m.space = &install.SpaceCheck{
		AvailableBytes: 1 << 30, RequiredBytes: 8 << 20, OK: true,
		ReserveBytes: 8 << 20, BundleBytes: 24 << 20, AppBytes: 40 << 20,
	}

	// Step 4: the options form and its continue action.
	view := m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("form view is %d lines, terminal is %d", len(lines), m.height)
	}
	for _, want := range []string{"Installation options", "Continue"} {
		if !strings.Contains(view, want) {
			t.Fatalf("form hides %q at 24 rows", want)
		}
	}

	// Step 5: the installation summary and its install action.
	m.screen = screenReview
	view = m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("summary view is %d lines, terminal is %d", len(lines), m.height)
	}
	for _, want := range []string{"Installation summary", "Install capsulad"} {
		if !strings.Contains(view, want) {
			t.Fatalf("summary hides %q at 24 rows", want)
		}
	}

	// Step 6: the completion summary states what was preserved.
	m.screen = screenSummary
	view = m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("completion view is %d lines, terminal is %d", len(lines), m.height)
	}
	for _, want := range []string{"Installation complete", "Nothing was deleted"} {
		if !strings.Contains(view, want) {
			t.Fatalf("completion hides %q at 24 rows", want)
		}
	}
	m.screen = screenReview

	// A shorter terminal clips, and then says how to scroll.
	m.height = 12
	view = m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("short view is %d lines, terminal is %d", len(lines), m.height)
	}
	if !strings.Contains(strings.Split(view, "\n")[len(strings.Split(view, "\n"))-1], "pgup/pgdn") {
		t.Fatalf("clipped view has no scroll hint: %q", view)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyPgDown}); m.scroll == 0 {
		t.Fatal("pgdown did not scroll the body")
	}
}

func TestAppInstallDiagnosticWrapsInSummary(t *testing.T) {
	m := newModel(Options{})
	m.appResults = []install.AppResult{{
		Name: "OpenCapsula", Status: "failed",
		Detail: "install: app org.capsulad.opencapsula is running; stop it before replacing the package",
	}}
	summary := m.viewSummary(48)
	if !strings.Contains(strings.Join(strings.Fields(summary), " "), "stop it before replacing the package") {
		t.Fatalf("missing actionable diagnostic:\n%s", summary)
	}
	for _, line := range strings.Split(summary, "\n") {
		if strings.Contains(line, "OpenCapsula") && strings.Contains(line, "replacing the package") {
			t.Fatalf("app diagnostic was not wrapped:\n%s", summary)
		}
	}
}

func TestErrorScreenMenuSelectsAction(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.showError(opDoneMsg{kind: opDeploy, err: errors.New("boom")})
	if m.screen != screenError {
		t.Fatalf("screen = %v, want error", m.screen)
	}
	acts := m.errorActions()
	if acts[0].key != "r" {
		t.Fatalf("first action = %q, want retry", acts[0].key)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); acts[m.errIx].key != "a" {
		t.Fatalf("after down: %q, want change-address", acts[m.errIx].key)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress || m.fieldIx != 0 {
		t.Fatalf("enter on change-address: screen=%v field=%d", m.screen, m.fieldIx)
	}
}

func TestAbortMenuDefaultsToContinue(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWorking
	m.busy = true
	m.op = opWiFiStatus
	m.cancel = func() {}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC}); m.screen != screenAbort {
		t.Fatalf("screen = %v, want abort", m.screen)
	}
	// The safe option is selected, so a stray enter does not stop the install.
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWorking {
		t.Fatalf("enter on default option: screen = %v, want working", m.screen)
	}
	if m.aborted {
		t.Fatal("aborted without selecting the stop option")
	}
}

func TestDeployAbortIsTagged(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWorking
	m.busy = true
	m.op = opDeploy
	m.cancel = func() {}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenAbort {
		t.Fatalf("esc on working: screen = %v, want abort", m.screen)
	}
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}); cmd == nil {
		t.Fatal("y did not return a quit command")
	}
	if !m.aborted || !m.abortedDeploy {
		t.Fatalf("aborted=%v abortedDeploy=%v", m.aborted, m.abortedDeploy)
	}
}

func TestAddressTabMovesInputFocus(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenAddress
	m.firmware = device.FirmwareAlpine
	m.focusField()
	if m.focusedInput() != &m.addrInput {
		t.Fatal("address field is not focused on entry")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); m.fieldIx != 1 || m.focusedInput() != &m.sshUserInput {
		t.Fatalf("tab: field=%d focused=%v", m.fieldIx, m.focusedInput() == &m.sshUserInput)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if m.sshUserInput.Value() == "root" {
		t.Fatalf("typing went to the wrong field: ssh user = %q", m.sshUserInput.Value())
	}
}

func TestCatalogsComplete(t *testing.T) {
	check := func(c *catalog, name string) {
		v := reflect.ValueOf(*c)
		for i := range v.NumField() {
			f := v.Field(i)
			field := v.Type().Field(i).Name
			switch f.Kind() {
			case reflect.String:
				if strings.TrimSpace(f.String()) == "" {
					t.Errorf("%s.%s is empty", name, field)
				}
			case reflect.Int:
				if f.Int() <= 0 {
					t.Errorf("%s.%s = %d", name, field, f.Int())
				}
			case reflect.Map:
				if f.IsNil() || f.Len() == 0 {
					t.Errorf("%s.%s is empty", name, field)
				}
			}
		}
	}
	check(&enCatalog, "en")
	check(&ruCatalog, "ru")
	for id := range enCatalog.appDescriptions {
		if ruCatalog.appDescriptions[id] == "" {
			t.Errorf("missing Russian app description for %s", id)
		}
	}
	for p := range enCatalog.platformLabels {
		if ruCatalog.platformLabels[p] == "" {
			t.Errorf("missing Russian platform label for %s", p)
		}
	}
}

func TestRussianRenderingAndInputPreserved(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 80, 30
	m.addrInput.SetValue("192.168.1.42")
	m.setLanguage(langRU)
	if m.addrInput.Value() != "192.168.1.42" {
		t.Fatal("switching language cleared the address")
	}
	if got := m.addrInput.Placeholder; got != ruCatalog.addrPlaceholder {
		t.Fatalf("placeholder = %q", got)
	}
	if !strings.Contains(m.View(), "Язык") || !strings.Contains(m.View(), "Устройство") {
		t.Fatal("Russian first screen missing")
	}
	m.screen = screenConfirm
	m.authState = install.AuthState{Configured: true, Known: true}
	m.generated = "generated-password-1234"
	m.passwordReady = true
	if !strings.Contains(m.View(), "Параметры установки") || !strings.Contains(m.View(), "Далее") {
		t.Fatal("Russian options form missing")
	}
	m.screen = screenReview
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	if !strings.Contains(m.View(), "Сводка установки") || !strings.Contains(m.View(), "Установить capsulad") {
		t.Fatal("Russian installation summary missing")
	}
}

func TestFormHasNoLetterShortcuts(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.authState = install.AuthState{Configured: true, Known: true}
	m.formIx = m.formRowIndex(rowJingle)
	jingle := m.jingle
	for _, ch := range []string{"j", "a", "f", "x", "1", "2", "3"} {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(ch)})
	}
	if m.jingle != jingle || m.forceInstall || m.passEditing || m.formIx != m.formRowIndex(rowJingle) {
		t.Fatal("a letter shortcut changed the form")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.jingle == jingle {
		t.Fatal("enter on the jingle row did not toggle it")
	}
	m.identityRequired = true
	m.formIx = m.formRowIndex(rowIdentityAck)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(" ")}); !m.identityAck {
		t.Fatal("space on the acknowledgement row did not toggle it")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnd}); m.formIx != len(m.formRows())-1 {
		t.Fatalf("end selected row %d, want continue", m.formIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyHome}); m.formIx != 0 {
		t.Fatalf("home selected row %d, want the first row", m.formIx)
	}
}

func TestManualSSIDRejectsUnsafeValue(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFiManual
	m.wifiManual = true
	m.wifiSSIDInput.SetValue("-evil")
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiManual {
		t.Fatalf("unsafe manual SSID advanced to %v", m.screen)
	}
	if !strings.Contains(m.status, "starts with") {
		t.Fatalf("status = %q", m.status)
	}
}

func TestUSBDiscoveryOnlyAutoSelectsOneAuthorizedDevice(t *testing.T) {
	m := newModel(Options{})
	m.firmware = device.FirmwareStock
	m.usbTransport = true
	m.screen = screenWorking
	m.usbDevices = []device.ADBDevice{
		{Serial: "usb-one", State: device.ADBConnected, USB: true},
		{Serial: "usb-two", State: device.ADBConnected, USB: true},
	}
	_, _ = m.applyOpDone(opDoneMsg{kind: opDiscoverUSB, usbDevices: m.usbDevices})
	if m.screen != screenUSB || m.usbSerial != "" {
		t.Fatalf("multiple devices selected silently: screen=%v serial=%q", m.screen, m.usbSerial)
	}
	m.screen = screenWorking
	_, _ = m.applyOpDone(opDoneMsg{kind: opDiscoverUSB, usbDevices: []device.ADBDevice{
		{Serial: "usb-one", State: device.ADBConnected, USB: true},
		{Serial: "usb-two", State: device.ADBUnauthorized, USB: true},
	}})
	if m.screen != screenUSB || m.usbSerial != "" {
		t.Fatalf("authorized and unauthorized devices require chooser: screen=%v serial=%q", m.screen, m.usbSerial)
	}

	m.screen = screenWorking
	_, _ = m.applyOpDone(opDoneMsg{kind: opDiscoverUSB, usbDevices: []device.ADBDevice{
		{Serial: "usb-one", State: device.ADBConnected, USB: true},
	}})
	if m.usbSerial != "usb-one" || m.op != opPrepare {
		t.Fatalf("single eligible device = serial %q, op %v", m.usbSerial, m.op)
	}
}

func TestUSBWiFiSummaryKeepsDeviceLocalCLIEndpoint(t *testing.T) {
	m := newModel(Options{})
	m.firmware = device.FirmwareStock
	m.usbTransport = true
	m.usbSerial = "usb-one"
	m.inst = &install.Installer{WebURL: "https://127.0.0.1:8443", CertificateNames: []string{"capsula.local"}}
	m.screen = screenWorking
	_, _ = m.applyOpDone(opDoneMsg{kind: opWiFiConnect, wifi: install.WiFi{
		State: "connected", SSID: "Home", IPAddress: "192.168.2.4",
	}})
	m.screen = screenSummary
	if m.inst.WebURL != "https://127.0.0.1:8443" {
		t.Fatalf("device CLI endpoint changed: %q", m.inst.WebURL)
	}
	summary := m.viewSummary(100)
	if !strings.Contains(summary, "https://capsula.local:8443") || strings.Contains(summary, "https://192.168.2.4:8443") || strings.Contains(summary, "https://usb-one") {
		t.Fatalf("USB Wi-Fi summary = %q", summary)
	}
	m.inst.CertificateNames = []string{"192.168.2.4"}
	if !strings.Contains(m.viewSummary(100), "https://192.168.2.4:8443") {
		t.Fatal("matching certificate IP SAN not displayed")
	}
	m.inst.CertificateNames = []string{"192.168.2.99"}
	if strings.Contains(m.viewSummary(100), "https://192.168.2.99:8443") {
		t.Fatal("stale certificate IP must not be advertised")
	}
	m.inst.CertificateNames = nil // loopback-only certificate has no network SANs
	summary = m.viewSummary(100)
	if !strings.Contains(summary, m.cat.usbNoWebAddress) || strings.Contains(summary, "https://localhost") {
		t.Fatalf("loopback-only certificate summary = %q", summary)
	}
	m.wifi = install.WiFi{}
	summary = m.viewSummary(100)
	if !strings.Contains(summary, m.cat.usbNoWebAddress) || strings.Contains(summary, "https://127.0.0.1:8443") {
		t.Fatalf("USB-only summary = %q", summary)
	}
}

func TestUSBDiscoveryErrorCanRetryOrReturnToTransport(t *testing.T) {
	m := newModel(Options{})
	m.showError(opDoneMsg{kind: opDiscoverUSB, err: errors.New("adb unavailable")})
	actions := m.errorActions()
	if len(actions) < 3 || actions[0].key != "r" || actions[len(actions)-1].key != "q" {
		t.Fatalf("USB discovery recovery actions = %#v", actions)
	}
	if !m.errCanBack || m.backScreen != screenAddress {
		t.Fatal("discovery error cannot return to transport selection")
	}
	m.runErrAction("b")
	if m.screen != screenAddress {
		t.Fatalf("back went to screen %v", m.screen)
	}
}

func TestUSBReplacementAfterPreparationStopsBeforeWrites(t *testing.T) {
	dir := t.TempDir()
	adbPath := filepath.Join(dir, "adb")
	logPath := filepath.Join(dir, "calls")
	replaced := filepath.Join(dir, "replaced")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ADB_LOG"
case "$*" in
  "-t 41 get-state") if [ -e "$ADB_REPLACED" ]; then echo 'device not found' >&2; exit 1; fi; echo device ;;
  "-s same get-state") echo device ;;
  *) echo unexpected >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(adbPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADB_LOG", logPath)
	t.Setenv("ADB_REPLACED", replaced)
	adb, err := device.NewUSBADB(adbPath, "same").BindUSBTransport("41")
	if err != nil {
		t.Fatal(err)
	}
	if err := adb.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	inst, err := install.New(adb, nil, device.PlatformRockchipStock, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replaced, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newModel(Options{})
	m.ctx = context.Background()
	m.inst = inst
	msg := m.deployCmd()().(opDoneMsg)
	if msg.err == nil || !strings.Contains(msg.err.Error(), "rediscover") {
		t.Fatalf("expected actionable reprepare error, got %v", msg.err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if line != "-t 41 get-state" {
			t.Fatalf("unexpected command after replacement: %s", calls)
		}
	}
}

func TestLegacyUpgradePromptsForRetainedPassword(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.migration = install.CredentialMigration{Needed: true, Configured: true, InstalledKnown: true, InstalledVersion: "1.0.0"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passKeep
	m.screen = screenReview

	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenKeptPassword || cmd != nil {
		t.Fatalf("expected the retained-password screen, got %v (cmd %v)", m.screen, cmd)
	}
	secret := "existing-Secret-123"
	m.keepPass.SetValue(secret)
	if strings.Contains(m.View(), secret) {
		t.Fatal("the retained password must never be rendered")
	}
	m.keepPass.SetValue("")
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.status != m.cat.statusKeptPassRequired {
		t.Fatalf("empty retained password status = %q", m.status)
	}
	m.keepPass.SetValue(secret)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != secret || m.keepPass.Value() != "" {
		t.Fatalf("retained password was not captured or the field was not cleared")
	}
	if m.screen != screenWorking || !m.busy || m.op != opDeploy {
		t.Fatalf("deployment did not start: screen=%v busy=%v op=%v", m.screen, m.busy, m.op)
	}
}

func TestRetryWithRetainedPasswordStartsDeployment(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true, InstalledKnown: true, InstalledVersion: "1.0.0"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passKeep
	m.retainedPass = "existing-Secret-123"
	m.screen = screenReview
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWorking {
		t.Fatalf("a retry with the retained password did not start a deployment, screen=%v", m.screen)
	}
}

func TestExplicitPasswordReplacementDoesNotPromptForRetained(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true, InstalledKnown: true, InstalledVersion: "1.0.0"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passCustom
	m.customPass.SetValue("new-Password-1234")
	m.passwordReady = true
	m.screen = screenReview
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWorking {
		t.Fatalf("an explicit replacement must not ask for the retained password, screen=%v", m.screen)
	}
}

func TestPasswordReplacementDeferredOnConfiguredDevice(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured bool
		mode       passwordMode
		want       bool
	}{
		{"fresh custom", false, passCustom, false},
		{"fresh generate", false, passGenerate, false},
		{"keep", true, passKeep, false},
		{"configured custom, same version", true, passCustom, true},
		{"configured generate, upgrade", true, passGenerate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deferPasswordReplacement(tc.configured, tc.mode); got != tc.want {
				t.Fatalf("deferPasswordReplacement = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestRejectedRetainedPasswordPromptsAgain(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true, InstalledKnown: true, InstalledVersion: "1.0.0"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passKeep
	m.retainedPass = ""
	m.screen = screenReview
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenKeptPassword {
		t.Fatalf("a rejected password must be entered again, screen=%v", m.screen)
	}
}

func TestRetainedPasswordAcceptsReleasedByteCeiling(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	long := strings.Repeat("A", install.MaxRetainedPasswordBytes)
	m.keepPass.SetValue(long)
	if got := len(m.keepPass.Value()); got != install.MaxRetainedPasswordBytes {
		t.Fatalf("input truncated a %d-byte password to %d", install.MaxRetainedPasswordBytes, got)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != long {
		t.Fatal("the full retained password was not captured")
	}
}

func TestRetainedPasswordEncodedModePreservesLineBreaks(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.focusField()

	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlE}); !m.keepEncoded {
		t.Fatal("ctrl+e did not switch to the explicit encoded mode")
	}
	if m.keepPass.CharLimit < maxKeptPasswordInputChars {
		t.Fatalf("encoded input limit = %d", m.keepPass.CharLimit)
	}
	m.keepPass.SetValue(base64.StdEncoding.EncodeToString([]byte("first line\nsecond line")))
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != "first line\nsecond line" {
		t.Fatalf("retained password = %q", m.retainedPass)
	}
	if m.keepEncoded || m.keepPass.CharLimit != install.MaxRetainedPasswordBytes {
		t.Fatal("the prompt did not return to ordinary one-line mode")
	}
	if m.screen != screenWorking || m.op != opDeploy {
		t.Fatalf("encoded password did not start the deployment: screen=%v op=%v", m.screen, m.op)
	}
}

func TestRetainedPasswordOrdinaryModeDoesNotInterpretEscapes(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.focusField()
	literal := `first\nsecond`
	m.keepPass.SetValue(literal)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != literal {
		t.Fatalf("ordinary input was interpreted: %q", m.retainedPass)
	}
	if m.retainedPass == "first\nsecond" {
		t.Fatal("an ordinary backslash-n must stay two literal bytes, not become a line break")
	}
}

func TestRetainedPasswordEncodedModeRejectsInvalidBase64(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.focusField()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlE}); !m.keepEncoded {
		t.Fatal("ctrl+e did not switch modes")
	}
	m.keepPass.SetValue("not base64!")
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != "" || m.screen != screenKeptPassword {
		t.Fatal("invalid encoded input must not start a deployment")
	}
	if m.status != m.cat.statusKeptPassEncodedInvalid {
		t.Fatalf("invalid encoded status = %q", m.status)
	}
}

func TestRetainedPasswordEncodedModeEnforcesDecodedByteLimit(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.focusField()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlE}); !m.keepEncoded {
		t.Fatal("ctrl+e did not switch modes")
	}
	m.keepPass.SetValue(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("A", install.MaxRetainedPasswordBytes+1))))
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != "" {
		t.Fatal("an oversized decoded password must not be retained")
	}
	if !strings.Contains(m.status, "1025") {
		t.Fatalf("oversized encoded status = %q", m.status)
	}
}

func TestRetainedPasswordEncodedModePreservesInvalidUTF8(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.focusField()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlE}); !m.keepEncoded {
		t.Fatal("ctrl+e did not switch modes")
	}
	// The released ceiling, with bytes JSON strings cannot represent.
	want := []byte(strings.Repeat("A", 1020) + "\xff\xff\r\n")
	encoded := base64.StdEncoding.EncodeToString(want)
	if len(encoded) != maxKeptPasswordInputChars {
		t.Fatalf("encoded length = %d", len(encoded))
	}
	m.keepPass.SetValue(encoded)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != string(want) {
		t.Fatalf("retained bytes = %x", []byte(m.retainedPass))
	}
}

func TestRetainedPasswordEncodedModeRejectsNonCanonicalBase64(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.focusField()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlE}); !m.keepEncoded {
		t.Fatal("ctrl+e did not switch modes")
	}
	// Unpadded and whitespace-bearing frames are not the canonical protocol.
	for _, input := range []string{"QQ", "QR==", "QQ== ", "Q Q=="} {
		m.keepPass.SetValue(input)
		if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != "" {
			t.Fatalf("non-canonical input %q was accepted", input)
		}
	}
}
