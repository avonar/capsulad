// Package install builds the device commands for one Capsula Mini installation
// and drives them through a device.Device. Every command constructor here is
// pure: it returns an argv, so tests assert exactly what the device would run.
package install

import (
	"capsulad/installer/internal/device"
)

// DeviceCLI is the pushed device CLI. Global flags come before the subcommand.
func DeviceCLI(cli, dataDir string, args ...string) []string {
	out := []string{cli, "-data-dir", dataDir}
	return append(out, args...)
}

// AuthInitArgs creates the server certificate and admin password. The password
// arrives on stdin: `-password-stdin` never puts it in argv.
func AuthInitArgs(cli, dataDir, hostname, ip string) []string {
	return DeviceCLI(cli, dataDir, "auth", "init", "-password-stdin", "-hostname", hostname, "-ip", ip)
}

// AuthSetPasswordArgs changes an existing password from stdin.
func AuthSetPasswordArgs(cli, dataDir string) []string {
	return DeviceCLI(cli, dataDir, "auth", "set-password", "-password-stdin")
}

// AuthStatusArgs reads whether an admin password is configured.
func AuthStatusArgs(cli, dataDir string) []string {
	return DeviceCLI(cli, dataDir, "auth", "status")
}

// AuthVerifyPasswordArgs checks a candidate against the stored credential,
// including a v1.0.0 legacy hash, without rewriting it. The password arrives on
// stdin: `-password-stdin` never puts it in argv.
func AuthVerifyPasswordArgs(cli, dataDir string) []string {
	return DeviceCLI(cli, dataDir, "auth", "verify-password", "-password-stdin")
}

// AuthMigratePasswordArgs re-hashes the stored credential with the current KDF
// after verifying the plaintext. It is a no-op when the credential is already
// current. The password arrives on stdin.
func AuthMigratePasswordArgs(cli, dataDir string) []string {
	return DeviceCLI(cli, dataDir, "auth", "migrate-password", "-password-stdin")
}

// AuthVerifyPasswordBase64Args checks a candidate whose bytes cannot travel as
// one text line (CR, LF, NUL, tab, other control bytes or invalid UTF-8). The
// explicit base64 flag carries the exact bytes over an ASCII stdin line; the
// secret is never in argv.
func AuthVerifyPasswordBase64Args(cli, dataDir string) []string {
	return DeviceCLI(cli, dataDir, "auth", "verify-password", "-password-stdin-base64")
}

// AuthMigratePasswordBase64Args re-hashes a credential whose plaintext cannot
// travel as one text line. See AuthVerifyPasswordBase64Args.
func AuthMigratePasswordBase64Args(cli, dataDir string) []string {
	return DeviceCLI(cli, dataDir, "auth", "migrate-password", "-password-stdin-base64")
}

// VersionArgs prints the CLI's stamped release version. It is a public
// interface used to identify a v1.0.0 installation before an upgrade.
func VersionArgs(cli string) []string {
	return []string{cli, "version"}
}

// CertInitArgs creates the server certificate only when it is absent. It never
// touches the admin password, so it is safe to run while an older daemon still
// owns the credential store.
func CertInitArgs(cli, dataDir, hostname, ip string) []string {
	args := []string{"cert", "init", "-hostname", hostname}
	if ip != "" {
		args = append(args, "-ip", ip)
	}
	return DeviceCLI(cli, dataDir, args...)
}

// SettingsStdinArgs sets one setting from stdin using the CLI's KEY@- form.
// The key name is the only value in argv; the value is one line on stdin.
func StartupSoundArgs(cli, dataDir string, enabled bool) []string {
	value := "off"
	if enabled {
		value = "on"
	}
	return DeviceCLI(cli, dataDir, "settings", "startup-sound", value)
}

func SettingsStdinArgs(cli, dataDir, appID, key string) []string {
	return DeviceCLI(cli, dataDir, "settings", "app", appID, key+"@-")
}

// AppListArgs lists installed apps. The output is one line per app and is not
// JSON-formatted; the first field is the app ID.
func AppListArgs(cli, dataDir string) []string {
	return DeviceCLI(cli, dataDir, "app", "list")
}

// AppInstallArgs installs a pushed package. The installer is non-interactive
// and only pushes artifacts selected from its SHA-pinned release bundle, so it
// carries the explicit opt-in that a native package without GitHub build
// evidence would otherwise require from an operator at the terminal.
func AppInstallArgs(cli, dataDir, remotePath string) []string {
	return DeviceCLI(cli, dataDir, "app", "install", remotePath, "-allow-unattested")
}

// AppRunsArgs inspects a single app's runs.
func AppRunsArgs(cli, dataDir, appID string) []string {
	return DeviceCLI(cli, dataDir, "app", "runs", appID)
}

// WifiStatusArgs reads Wi-Fi state as JSON.
func WifiStatusArgs(cli, dataDir, webURL string) []string {
	return DeviceCLI(cli, dataDir, "-json", "wifi", "status", "-web-url", webURL)
}

// WifiScanArgs scans for networks as JSON.
func WifiScanArgs(cli, dataDir, webURL string) []string {
	return DeviceCLI(cli, dataDir, "-json", "wifi", "scan", "-web-url", webURL)
}

// WifiConnectArgs connects to SSID. The passphrase arrives on stdin only for a
// secured network; `-security` is passed explicitly for an open network so the
// backend cannot fall back to its WPA2 default and demand a passphrase.
func WifiConnectArgs(cli, dataDir, webURL, ssid, security string, passwordStdin bool) []string {
	args := []string{cli, "-data-dir", dataDir, "-json", "wifi", "connect", ssid}
	if passwordStdin {
		args = append(args, "-password-stdin")
	}
	if security != "" {
		args = append(args, "-security", security)
	}
	return append(args, "-web-url", webURL)
}

// ChmodArgs marks a pushed file executable.
func ChmodArgs(mode, path string) []string {
	return []string{"chmod", mode, path}
}

// AcquireDeployLockArgs atomically claims the device-wide deployment lock
// before any artifact is pushed. It never reclaims an existing lock: an
// uncatchable host or deployer crash leaves the token in place, and an operator
// must verify that no deployer is running before removing it.
func AcquireDeployLockArgs(p device.DeployPlan) []string {
	lock := device.ShellQuote(device.DeployLockPath(p.RemoteDir))
	owner := device.ShellQuote(p.Attempt)
	script := "# capsulad-installer: claim deployment lock\n" +
		"set -e\n" +
		"LOCK=" + lock + "\n" +
		"OWNER=" + owner + "\n" +
		"if ! mkdir \"$LOCK\" 2>/dev/null; then\n" +
		"  held=$(cat \"$LOCK/owner\" 2>/dev/null)\n" +
		"  echo \"the device deployment lock is held by ${held:-an unknown attempt}; wait for it to finish, or inspect the device before removing it\" >&2\n" +
		"  exit 75\n" +
		"fi\n" +
		"if ! printf '%s' \"$OWNER\" > \"$LOCK/owner\" 2>/dev/null; then\n" +
		"  rmdir \"$LOCK\" 2>/dev/null || true\n" +
		"  echo \"could not record the device deployment lock owner\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 0\n"
	return []string{"sh", "-c", script}
}

// ReleaseDeployArgs publishes the attempt's release marker. The detached worker
// removes the lock and its unique artifacts only after observing this marker,
// so the lock is never released from underneath an accepted or still-running
// deployment.
func ReleaseDeployArgs(p device.DeployPlan) []string {
	return []string{"sh", "-c", "# capsulad-installer: release deployment lock\n: > " + device.ShellQuote(p.ReleasePath)}
}

// DeployLockOwnerArgs reports "absent", or "present:<attempt-token>" while the
// lock directory exists. An empty token means cleanup is invalidating the
// attempt but the exclusive lock directory has not been removed yet.
func DeployLockOwnerArgs(dir string) []string {
	lock := device.ShellQuote(device.DeployLockPath(dir))
	script := "# capsulad-installer: read deployment lock owner\n" +
		"if [ -d " + lock + " ]; then\n" +
		"  printf 'present:'; cat " + lock + "/owner 2>/dev/null\n" +
		"else\n" +
		"  printf 'absent'\n" +
		"fi\nexit 0\n"
	return []string{"sh", "-c", script}
}

// CleanupAttemptArgs removes one attempt's pushed inputs and its lock **only
// when that attempt still owns the lock**. It is used before launch, when no
// detached worker exists; callers must never use it after a launch.
func CleanupAttemptArgs(p device.DeployPlan) []string {
	lock := device.ShellQuote(device.DeployLockPath(p.RemoteDir))
	owner := device.ShellQuote(p.Attempt)
	script := "# capsulad-installer: clean deployment attempt\n" +
		"OWNER=" + owner + "\n" +
		"rm -f " + device.ShellQuote(p.BundlePath) + " " + device.ShellQuote(p.CLIPath) + " " +
		device.ShellQuote(p.ScriptPath) + " " + device.ShellQuote(p.LogPath) + " " +
		device.ShellQuote(p.ReleasePath) + "\n" +
		"rm -rf " + device.ShellQuote(p.WorkerPath) + "\n" +
		"LOCK=" + lock + "\n" +
		"if [ -d \"$LOCK\" ] && [ \"$(cat \"$LOCK/owner\" 2>/dev/null)\" = \"$OWNER\" ]; then rm -rf \"$LOCK\"; fi\n" +
		"exit 0\n"
	return []string{"sh", "-c", script}
}

// EnsureStagingArgs creates or validates the installer's remote staging
// directory. It must be a real directory owned by the current (root) user and
// mode 0700; a symlink or foreign-owned directory is refused before any
// artifact or secret is written there. Every refusal names the failed check
// and the observed value, because the host only sees this output when the
// device-side step exits non-zero.
func EnsureStagingArgs(dir string) []string {
	d := device.ShellQuote(dir)
	script := "set -e\n" +
		"fail() { echo \"capsulad-installer: $*\" >&2; exit 1; }\n" +
		// Some stock BusyBox builds ship no `id`/`whoami`; /proc/self/status
		// carries the effective uid using shell builtins only.
		"current_uid() {\n" +
		"  id -u 2>/dev/null && return 0\n" +
		"  [ -r /proc/self/status ] || return 1\n" +
		"  while read -r key value; do\n" +
		"    if [ \"$key\" = \"Uid:\" ]; then\n" +
		"      set -- $value\n" +
		"      if [ -n \"${2:-}\" ]; then echo \"$2\"; return 0; fi\n" +
		"      if [ -n \"${1:-}\" ]; then echo \"$1\"; return 0; fi\n" +
		"      return 1\n" +
		"    fi\n" +
		"  done < /proc/self/status\n" +
		"  return 1\n" +
		"}\n" +
		"u=$(current_uid) || u=\n" +
		"if [ -z \"$u\" ]; then\n" +
		"  [ -O / ] || fail \"the device shell must be root (cannot read the uid and / is not owned by this user)\"\n" +
		"elif [ \"$u\" != \"0\" ]; then\n" +
		"  fail \"the device shell must be root (uid $u)\"\n" +
		"fi\n" +
		"d=" + d + "\n" +
		"if [ -L \"$d\" ]; then fail \"$d is a symlink\"; fi\n" +
		"if [ -e \"$d\" ] && [ ! -d \"$d\" ]; then fail \"$d exists and is not a directory\"; fi\n" +
		"mkdir -p \"$d\" || fail \"cannot create $d\"\n" +
		"chmod 0700 \"$d\" || fail \"cannot chmod 0700 $d\"\n" +
		"[ -O \"$d\" ] || fail \"$d is not owned by the current user: $(ls -ld \"$d\" 2>/dev/null)\"\n" +
		"[ -d \"$d\" ] && [ ! -L \"$d\" ] || fail \"$d is not a plain directory after creation\"\n" +
		"a=\"$d/apps\"\n" +
		"if [ -L \"$a\" ]; then fail \"$a is a symlink\"; fi\n" +
		"mkdir -p \"$a\" || fail \"cannot create $a\"\n" +
		"chmod 0700 \"$a\" || fail \"cannot chmod 0700 $a\"\n" +
		"[ -O \"$a\" ] || fail \"$a is not owned by the current user: $(ls -ld \"$a\" 2>/dev/null)\"\n" +
		"[ -d \"$a\" ] && [ ! -L \"$a\" ] || fail \"$a is not a plain directory after creation\"\n"
	return []string{"sh", "-c", script}
}
