package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual hook with only utilities observed on the stock board.
// In particular, sed is not present on Capsule-14.
func TestFatBootHookPreflightOnStockPath(t *testing.T) {
	body, err := os.ReadFile("../../deploy/fat-capsula-stock/S99btctl.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, compatible, osRelease string
		ok bool
	}{
		{"stock", "rockchip,rk3308-evb-dmic-pdm-v13\x00rockchip,rk3308\x00", "ID=buildroot\n", true},
		{"quoted stock", "rockchip,rk3308-evb-dmic-pdm-v13\x00", "ID=\"buildroot\"\n", true},
		{"wrong board", "rockchip,rk3308\x00", "ID=buildroot\n", false},
		{"wrong OS", "rockchip,rk3308-evb-dmic-pdm-v13\x00", "ID=other\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			data := filepath.Join(root, "data")
			initDir := filepath.Join(root, "init")
			bin := filepath.Join(root, "bin")
			for _, dir := range []string{data, initDir, bin} {
				if err := os.MkdirAll(dir, 0755); err != nil { t.Fatal(err) }
			}
			for _, name := range []string{"tr", "mkdir", "date"} {
				path, err := exec.LookPath(name)
				if err != nil { t.Fatal(err) }
				if err := os.Symlink(path, filepath.Join(bin, name)); err != nil { t.Fatal(err) }
			}
			compatible := filepath.Join(root, "compatible")
			osRelease := filepath.Join(root, "os-release")
			if err := os.WriteFile(compatible, []byte(tc.compatible), 0644); err != nil { t.Fatal(err) }
			if err := os.WriteFile(osRelease, []byte(tc.osRelease), 0644); err != nil { t.Fatal(err) }
			writeTestFile(t, data, "capsulad", "#!/bin/sh\nexit 0\n", 0755)
			// A large existing log proves the guard precedes even log truncation.
			log := strings.Repeat("x", 65537)
			writeTestFile(t, data, "boot.log", log, 0644)
			script := strings.NewReplacer("DIR=/data/capsdemo", "DIR="+data, "INITDIR=/etc/init.d", "INITDIR="+initDir, "/proc/device-tree/compatible", compatible, "/etc/os-release", osRelease).Replace(string(body))
			writeTestFile(t, root, "hook", script, 0755)
			// Include wc for the log size check, but not sed or awk.
			wc, err := exec.LookPath("wc")
			if err != nil { t.Fatal(err) }
			if err := os.Symlink(wc, filepath.Join(bin, "wc")); err != nil { t.Fatal(err) }
			cmd := exec.Command(filepath.Join(root, "hook"), "start")
			cmd.Env = []string{"PATH="+bin}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.ok { t.Fatalf("start error=%v output=%s", err, out) }
			if !tc.ok {
				got, err := os.ReadFile(filepath.Join(data, "boot.log"))
				if err != nil || string(got) != log { t.Fatalf("guard mutated log: %v", err) }
				if len(out) == 0 { t.Fatal("guard did not explain refusal") }
			}
		})
	}
}

func TestFatFreshHealthFailureHandsBackVendorBeforeRollback(t *testing.T) {
	sameFilesystemHook(t, false)
	oldOS := runtimeGOOS
	runtimeGOOS = "darwin"
	t.Cleanup(func() { runtimeGOOS = oldOS; _, _ = selectDeployProfile("rockchip-stock") })
	root, data, bundle := t.TempDir(), t.TempDir(), t.TempDir()
	initDir, bin := filepath.Join(root, "init"), filepath.Join(root, "bin")
	if err := os.MkdirAll(initDir, 0755); err != nil { t.Fatal(err) }
	if err := os.MkdirAll(bin, 0755); err != nil { t.Fatal(err) }
	writeTestFile(t, bin, "pgrep", "#!/bin/sh\nexit 1\n", 0755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	compatible, osRelease := filepath.Join(root, "compatible"), filepath.Join(root, "os-release")
	if err := os.WriteFile(compatible, []byte("rockchip,rk3308-evb-dmic-pdm-v13\x00"), 0644); err != nil { t.Fatal(err) }
	if err := os.WriteFile(osRelease, []byte("ID=buildroot\n"), 0644); err != nil { t.Fatal(err) }
	original := "#!/bin/sh\nexit 0\n"
	writeTestFile(t, initDir, "S99btctl.sh", original, 0755)
	vendor := "#!/bin/sh\necho started > "+filepath.Join(root, "vendor-started")+"\n"
	writeTestFile(t, initDir, "S97voice-agent.sh", vendor, 0755)
	writeTestFile(t, initDir, "S99sysmon.sh", "#!/bin/sh\nexit 0\n", 0755)
	body, err := os.ReadFile("../../deploy/fat-capsula-stock/S99btctl.sh")
	if err != nil { t.Fatal(err) }
	hook := strings.NewReplacer("DIR=/data/capsdemo", "DIR="+data, "INITDIR=/etc/init.d", "INITDIR="+initDir, "/proc/device-tree/compatible", compatible, "/etc/os-release", osRelease).Replace(string(body))
	writeTestFile(t, bundle, "boot/S99btctl.sh", hook, 0755)
	count := filepath.Join(root, "health-count")
	daemon := "#!/bin/sh\ncase \"$1\" in\n-version) echo 'capsulad test'; exit 0;;\n-health) if [ ! -f "+count+" ]; then echo 1 > "+count+"; exit 1; fi; if [ \"$(cat "+count+")\" = 1 ]; then echo 2 > "+count+"; exit 0; fi; exit 1;;\nesac\nexit 0\n"
	writeTestFile(t, bundle, "capsulad", daemon, 0755)
	_, err = captureStdout(t, func() error {
		return runDeploy([]string{bundle, "-platform", "fat-capsula-stock", "-init-script", filepath.Join(initDir, "S99btctl.sh"), "-timeout", "100ms"}, data, "")
	})
	if err == nil || !strings.Contains(err.Error(), "did not become healthy") { t.Fatalf("deploy error: %v", err) }
	for path, want := range map[string]string{
		filepath.Join(initDir, "S99btctl.sh"): original,
		filepath.Join(initDir, "S97voice-agent.sh"): vendor,
		filepath.Join(root, "vendor-started"): "started\n",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want { t.Fatalf("%s = %q, %v", path, got, err) }
	}
	for _, path := range []string{filepath.Join(data, "boot", "disabled"), filepath.Join(data, "boot", "S99btctl.sh.disabled")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) { t.Fatalf("unexpected disabled state %s: %v", path, err) }
	}
}
