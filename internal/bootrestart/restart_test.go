package bootrestart

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEligibleManagedPID(t *testing.T) {
	dataDir := t.TempDir()
	runDir := filepath.Join(dataDir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "capsulad.pid"), []byte("4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldProc := procRoot
	procRoot = t.TempDir()
	defer func() { procRoot = oldProc }()
	pidDir := filepath.Join(procRoot, "4242")
	if err := os.MkdirAll(pidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	env := "CAPSULAD_DATA_DIR=" + dataDir + "\x00" + "CAPSULAD_SERVICE_HOOK=/etc/init.d/S99capsulad.sh\x00"
	if err := os.WriteFile(filepath.Join(pidDir, "environ"), []byte(env), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/capsulad", filepath.Join(pidDir, "exe")); err != nil {
		// best effort
	}

	if err := Eligible(dataDir, "/etc/init.d/S99capsulad.sh"); err != nil {
		t.Fatalf("expected eligible, got %v", err)
	}
	// mismatch hook
	if err := Eligible(dataDir, "/etc/init.d/S99sysmon.sh"); err == nil {
		t.Fatal("expected ineligible for hook mismatch")
	}
	// mismatch data dir
	if err := Eligible(t.TempDir(), "/etc/init.d/S99capsulad.sh"); err == nil {
		t.Fatal("expected ineligible for data dir mismatch")
	}
	// stale pid
	if err := os.WriteFile(filepath.Join(runDir, "capsulad.pid"), []byte("9999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Eligible(dataDir, "/etc/init.d/S99capsulad.sh"); err == nil {
		t.Fatal("expected ineligible for stale pid")
	}
}

func TestInitScriptForPlatform(t *testing.T) {
	if InitScriptForPlatform("CAPSULA_MINI_ROCKCHIP_STOCK") != "/etc/init.d/S99capsulad.sh" {
		t.Fatal("bad mapping")
	}
	if IsManagedPlatform("simulator") {
		t.Fatal("simulator should not be managed")
	}
}
