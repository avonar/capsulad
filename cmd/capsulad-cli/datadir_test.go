package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIDataDirDiscovery(t *testing.T) {
	// Invoke the CLI entry point in a fresh process with a different executable
	// location, just as a non-login maintenance shell would.
	if os.Getenv("CAPSULAD_TEST_CLI_DATA_DIR") == "1" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		return
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join(root, "install")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{install, bin} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(install, "capsulad-cli")
	if err := os.WriteFile(cli, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, "capsulad"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cli, filepath.Join(bin, "capsulad-cli")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("CAPSULAD_SOCKET", "")
	t.Setenv("CAPSULAD_TEST_CLI_DATA_DIR", "1")
	check := func(t *testing.T, env, flag, want string) {
		t.Helper()
		t.Setenv("CAPSULAD_DATA_DIR", env)
		args := []string{"-test.run=^TestCLIDataDirDiscovery$", "--"}
		if flag != "" {
			args = append(args, "-data-dir", flag)
		}
		cmd := exec.Command("capsulad-cli", append(args, "status")...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "daemon is not reachable on "+filepath.Join(want, "run", "hal.sock")+":") {
			t.Fatalf("status used the wrong socket (want data dir %q): %v\n%s", want, err, out)
		}
	}
	t.Run("staged bundle", func(t *testing.T) { check(t, "", "", ".capsulad") })
	if err := os.Mkdir(filepath.Join(install, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Run("installed via symlink", func(t *testing.T) { check(t, "", "", install) })
	t.Run("environment overrides install", func(t *testing.T) { check(t, "env-dir", "", "env-dir") })
	t.Run("flag overrides environment", func(t *testing.T) { check(t, "env-dir", "flag-dir", "flag-dir") })
}
