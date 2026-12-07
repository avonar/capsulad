package daemon

import (
	"path/filepath"
	"testing"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/registry"
	"capsulad/internal/settings"
)

// A selection naming an application that is no longer installed must not make
// every other setting unwritable. Only the field being written is checked; the
// stale reference is cleared once at startup or after an uninstall.
func TestStaleSelectionsDoNotBlockUnrelatedWrites(t *testing.T) {
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()

	dir := t.TempDir()
	reg, err := registry.Open(filepath.Join(dir, "apps"), logs)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterBuiltin(&registry.App{Manifest: ringManifest()}); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		logs: logs,
		reg:  reg,
		resources: map[string]*frameworkv1.ResourceInfo{
			"light.ring.main":       {ResourceId: "light.ring.main", Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
			"display.segment.front": {ResourceId: "display.segment.front", Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY},
		},
	}
	path := filepath.Join(dir, "settings.json")
	seed, err := settings.OpenUser(path, logs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Update(0, settings.UserSettings{
		DefaultAssistantAppID: "missing.assistant",
		DefaultAppByResource: map[string]string{
			"light.ring.main":       ringAppID,
			"display.segment.front": "missing.segment",
		},
	}, []string{"default_assistant_app_id", "default_app_by_resource"}); err != nil {
		t.Fatal(err)
	}
	if d.user, err = settings.OpenUser(path, logs, d.validateUserSettings); err != nil {
		t.Fatal(err)
	}

	if _, err := d.user.SetMasterVolume(0.25, nil); err != nil {
		t.Fatalf("volume write blocked by a stale selection: %v", err)
	}
	if got := d.user.Get().Values.MasterVolume; got != 0.25 {
		t.Fatalf("master volume = %v, want 0.25", got)
	}

	// Selecting an application that is not installed is still rejected when
	// that is the field the update owns.
	if _, err := d.user.Update(0, settings.UserSettings{DefaultAssistantAppID: "missing.assistant"}, []string{"default_assistant_app_id"}); err == nil {
		t.Fatal("explicit selection of a missing assistant was accepted")
	}

	d.reconcileStaleSelections()
	values := d.user.Get().Values
	if values.DefaultAssistantAppID != "" {
		t.Fatalf("stale assistant %q was not cleared", values.DefaultAssistantAppID)
	}
	if got := values.DefaultAppByResource["light.ring.main"]; got != ringAppID {
		t.Fatalf("installed built-in ring selection = %q, want %q", got, ringAppID)
	}
	if got := values.DefaultAppByResource["display.segment.front"]; got != "" {
		t.Fatalf("stale segment selection %q was not cleared", got)
	}
}
