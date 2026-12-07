package device

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
)

// RemoteInstallDir is the tmpfs staging area the installer owns on the device.
// The deploy script, the pushed CLI, the bundle and its log live here.
const RemoteInstallDir = "/tmp/capsulad-installer"

// DeployLockName is the atomic device-side deployment lock inside RemoteDir.
// It is a symlink whose target is "<owner-pid>:<attempt-id>", created with
// ln -s so exactly one detached attempt can own it.
const DeployLockName = "deploy.lock"

// WorkerClaimedExit is returned by a duplicate detached wrapper. Exactly one
// wrapper may run per attempt; duplicates must not write the shared result.
const WorkerClaimedExit = 76

// WorkerOwnershipLostExit is returned before any write when a late wrapper
// finds the attempt token already invalidated or claimed away.
const WorkerOwnershipLostExit = 77

// DeployTimeout bounds the deployer's own health gate. The script passes it to
// `capsulad-cli deploy -timeout`.
const DeployTimeout = 180 * time.Second

// DeployPlan holds the exact remote paths one deployment uses.
type DeployPlan struct {
	RemoteDir       string
	Attempt         string
	ScriptPath      string
	LogPath         string
	CLIPath         string
	BundlePath      string
	ReleasePath     string
	WorkerPath      string
	DataDir         string
	Platform        Platform
	Timeout         time.Duration
	Jingle          bool
	MigrateCapsdemo bool
	DiscardArchive  bool
}

// NewDeployPlan fills the conventional layout. Deploy replaces the shared
// names with an attempt-specific plan before any artifact is pushed.
func NewDeployPlan(dataDir string, platform Platform, bundleName string, jingle bool) DeployPlan {
	if bundleName == "" {
		bundleName = "deploy-bundle.tar.gz"
	}
	return DeployPlan{
		RemoteDir:   RemoteInstallDir,
		ScriptPath:  path.Join(RemoteInstallDir, "deploy.sh"),
		LogPath:     path.Join(RemoteInstallDir, "deploy.log"),
		CLIPath:     path.Join(RemoteInstallDir, "capsulad-cli"),
		BundlePath:  path.Join(RemoteInstallDir, bundleName),
		ReleasePath: path.Join(RemoteInstallDir, "deploy.release"),
		WorkerPath:  path.Join(RemoteInstallDir, "deploy.worker"),
		DataDir:     dataDir,
		Platform:    platform,
		Timeout:     DeployTimeout,
		Jingle:      jingle,
	}
}

// NewAttemptID returns an unguessable identifier for one detached deployment.
func NewAttemptID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("create deployment attempt id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// WithAttempt isolates one attempt's script, CLI, bundle and log. Two runs can
// never read each other's exit marker, even if an earlier detached deployer is
// still alive when a new one starts.
func (p DeployPlan) WithAttempt(attempt string) DeployPlan {
	if attempt == "" {
		return p
	}
	p.Attempt = attempt
	p.ScriptPath = path.Join(p.RemoteDir, "deploy-"+attempt+".sh")
	p.LogPath = path.Join(p.RemoteDir, "deploy-"+attempt+".log")
	p.CLIPath = path.Join(p.RemoteDir, "capsulad-cli-"+attempt)
	p.BundlePath = path.Join(p.RemoteDir, "bundle-"+attempt+".tar.gz")
	p.ReleasePath = path.Join(p.RemoteDir, "deploy-"+attempt+".release")
	p.WorkerPath = path.Join(p.RemoteDir, "deploy-"+attempt+".worker")
	return p
}

// DeployLockPath is the single device-wide lock for live deployments.
func DeployLockPath(remoteDir string) string {
	return path.Join(remoteDir, DeployLockName)
}

// MaxDiagnosticLogBytes bounds the attempt log kept after release. The host may
// read up to its own transport cap while the deployer runs; the retained tail
// is only for post-mortem diagnostics.
const MaxDiagnosticLogBytes = 16 << 10

// DeployScript is the detached deployment: the stock daemon owns Wi-Fi, so the
// transport dies while the daemon stops and restarts. The script keeps the
// process alive, writes the exact result to its attempt-specific log and keeps
// umask 022 so app-visible directory components stay traversable.
//
// The host claims the device-wide lock atomically before any artifact is
// pushed. This script verifies that same ownership token, refuses to start if
// it is not the owner, and never reclaims a lock automatically. It publishes
// one terminal result after its deployer child has stopped, then holds the
// lock until the host writes the attempt's release marker. A killed wrapper or
// host therefore leaves the lock in place; /tmp clears it on reboot, and
// otherwise an operator must verify no deployer is running before removing it.
//
// No secret appears here; the deployment has none.
func DeployScript(p DeployPlan) string {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DeployTimeout
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# Written by capsulad-installer. Detached because the daemon owns Wi-Fi.\n")
	b.WriteString("umask 022\n")
	fmt.Fprintf(&b, "LOCK=%s\n", ShellQuote(DeployLockPath(p.RemoteDir)))
	fmt.Fprintf(&b, "OWNER=%s\n", ShellQuote(p.Attempt))
	fmt.Fprintf(&b, "SCRIPT=%s\n", ShellQuote(p.ScriptPath))
	fmt.Fprintf(&b, "CLI=%s\n", ShellQuote(p.CLIPath))
	fmt.Fprintf(&b, "BUNDLE=%s\n", ShellQuote(p.BundlePath))
	fmt.Fprintf(&b, "LOG=%s\n", ShellQuote(p.LogPath))
	fmt.Fprintf(&b, "RELEASE=%s\n", ShellQuote(p.ReleasePath))
	fmt.Fprintf(&b, "WORKER=%s\n", ShellQuote(p.WorkerPath))
	fmt.Fprintf(&b, "MAXLOG=%d\n", MaxDiagnosticLogBytes)
	// Ownership and the single-use worker claim are checked before any log
	// write. A duplicate wrapper exits silently; a late wrapper that finds the
	// token already invalidated also exits without touching the accepted log.
	b.WriteString("if [ \"$(cat \"$LOCK/owner\" 2>/dev/null)\" != \"$OWNER\" ]; then exit " + strconv.Itoa(WorkerOwnershipLostExit) + "; fi\n")
	b.WriteString("if ! mkdir \"$WORKER\" 2>/dev/null; then exit " + strconv.Itoa(WorkerClaimedExit) + "; fi\n")
	// Cleanup invalidates the token before removing the worker claim, so a
	// wrapper that passed the first check must re-check after claiming.
	b.WriteString("if [ \"$(cat \"$LOCK/owner\" 2>/dev/null)\" != \"$OWNER\" ]; then rm -rf \"$WORKER\"; exit " + strconv.Itoa(WorkerOwnershipLostExit) + "; fi\n")
	b.WriteString("published=0\n")
	b.WriteString("terminating=0\n")
	b.WriteString("child=\n")
	b.WriteString("publish() {\n")
	b.WriteString("  [ \"$published\" = 1 ] && return 0\n")
	b.WriteString("  published=1\n")
	b.WriteString("  printf 'exit=%s\\n' \"$1\" >> \"$LOG\" 2>/dev/null\n")
	b.WriteString("}\n")
	b.WriteString("cleanup() {\n")
	// Invalidate the attempt token before releasing the worker claim. The
	// lock directory itself stays until every artifact has been removed, so a
	// late claimant cannot pass the ownership check during cleanup.
	b.WriteString("  rm -f \"$LOCK/owner\"\n")
	b.WriteString("  rm -rf \"$WORKER\"\n")
	b.WriteString("  if [ -f \"$LOG\" ]; then\n")
	b.WriteString("    tail -c \"$MAXLOG\" \"$LOG\" > \"$LOG.tmp\" 2>/dev/null && mv \"$LOG.tmp\" \"$LOG\" 2>/dev/null\n")
	b.WriteString("  fi\n")
	b.WriteString("  rm -f \"$SCRIPT\" \"$CLI\" \"$BUNDLE\" \"$RELEASE\"\n")
	b.WriteString("  rm -rf \"$LOCK\"\n")
	b.WriteString("}\n")
	b.WriteString("wait_release() {\n")
	b.WriteString("  while [ ! -e \"$RELEASE\" ]; do sleep 1; done\n")
	b.WriteString("}\n")
	b.WriteString("terminate() {\n")
	// After a terminal result only the host marker may release ownership.
	b.WriteString("  if [ \"$published\" = 1 ]; then return 0; fi\n")
	b.WriteString("  if [ \"$terminating\" = 1 ]; then exit 0; fi\n")
	b.WriteString("  terminating=1\n")
	b.WriteString("  if [ -n \"$child\" ] && kill -0 \"$child\" 2>/dev/null; then\n")
	b.WriteString("    kill -TERM \"$child\" 2>/dev/null\n")
	b.WriteString("    wait \"$child\" 2>/dev/null\n")
	b.WriteString("  fi\n")
	// The deployer starts boot-service children that can outlive it. Do not
	// publish a terminal marker or release the lock: the host must treat this
	// attempt as unconfirmed and leave ownership and artifacts for recovery.
	b.WriteString("  printf '%s\\n' 'deployment interrupted by a signal; outcome unconfirmed' >> \"$LOG\" 2>/dev/null\n")
	b.WriteString("  exit 0\n")
	b.WriteString("}\n")
	b.WriteString("trap 'terminate 130' INT\n")
	b.WriteString("trap 'terminate 143' TERM\n")
	b.WriteString("trap 'terminate 129' HUP\n")
	migrate := ""
	if p.MigrateCapsdemo {
		migrate = " -migrate-capsdemo"
	}
	if p.DiscardArchive {
		migrate += " -discard-staged-archive"
	}
	fmt.Fprintf(&b, "%s -data-dir %s deploy %s -platform %s -staging /run -timeout %ds%s > \"$LOG\" 2>&1 &\n",
		ShellQuote(p.CLIPath), ShellQuote(p.DataDir), ShellQuote(p.BundlePath),
		ShellQuote(string(p.Platform)), int(timeout.Seconds()), migrate)
	b.WriteString("child=$!\n")
	b.WriteString("wait \"$child\"\n")
	b.WriteString("code=$?\n")
	b.WriteString("child=\n")
	// A signal exit (128+N) can mean the child was terminated externally and
	// descendants may still be changing the service. Publish no releasable
	// result; the host sees an unconfirmed attempt and keeps ownership.
	b.WriteString("if [ \"$code\" -ge 128 ]; then\n")
	b.WriteString("  printf '%s\\n' 'deployer wait returned a signal status; outcome unconfirmed' >> \"$LOG\" 2>/dev/null\n")
	b.WriteString("  exit 0\n")
	b.WriteString("fi\n")
	b.WriteString("publish \"$code\"\n")
	b.WriteString("wait_release\n")
	b.WriteString("cleanup\n")
	b.WriteString("exit \"$code\"\n")
	return b.String()
}

// DetachedLaunch returns the launch attempts in order. The first uses the
// image's init helper; the second is the portable fallback.
func DetachedLaunch(script string) [][]string {
	return [][]string{
		{"start-stop-daemon", "-S", "-b", "-x", script},
		{"setsid", "sh", "-c", "sh " + ShellQuote(script) + " </dev/null >/dev/null 2>&1 &"},
	}
}

// StartupMarker returns the command that writes or removes
// <data>/startup-sound.played. The daemon plays its one-shot cue on the first
// boot only; writing the marker before the deploy keeps the jingle off.
//
// The parent is created first: a fresh image may not have the data directory
// until the deploy runs, and a silently failed touch would turn the jingle on.
func StartupMarker(p DeployPlan) Command {
	marker := path.Join(p.DataDir, "startup-sound.played")
	if p.Jingle {
		return Command{Args: []string{"rm", "-f", marker}}
	}
	script := "mkdir -p " + ShellQuote(p.DataDir) + " && touch " + ShellQuote(marker)
	return Command{Args: []string{"sh", "-c", script}}
}

// ParseDeployExit finds the final `exit=N` line written by DeployScript.
func ParseDeployExit(log string) (int, bool) {
	lines := strings.Split(log, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "exit=") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(line, "exit="))
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

// LogTail returns the last n non-empty lines, for an error report.
func LogTail(log string, n int) string {
	lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// RecoveryAdvice is the unreachable-device guidance, parameterised by the
// setup AP details when the Wi-Fi status exposed them.
func RecoveryAdvice(address, apSSID, apHint string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The device stopped answering at %s. The daemon owns the Wi-Fi interface, so the link drops while it restarts.\n", address)
	b.WriteString("Wait for the device to come back on the same IP, or connect to its setup access point:\n")
	if apSSID != "" {
		fmt.Fprintf(&b, "  network: %s\n", apSSID)
	}
	if apHint != "" {
		fmt.Fprintf(&b, "  password hint: %s\n", apHint)
	} else {
		b.WriteString("  password: see the device label or your saved Wi-Fi password\n")
	}
	b.WriteString("  portal: http://192.168.4.1\n")
	b.WriteString("Then re-enter the device address and retry.")
	return b.String()
}
