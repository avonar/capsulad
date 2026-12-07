package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/artifact"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/provenance"
	"capsulad/internal/registry"
)

// Package administration has two paths, and the choice is not a retry policy.
//
// While capsulad is listening, the daemon owns the package tree: the install is
// validated, swapped atomically and activated in the live registry, and the
// daemon refuses an app that is running. When nothing is listening the package
// is installed on disk exactly as before, which is what a deployment or a
// recovery needs, and the next daemon start activates it.
//
// The offline path is chosen only when the daemon is *proven* absent: its
// socket does not exist or actively refuses a connection. A timeout, a
// permission error or any other transport failure proves nothing, so the CLI
// reports it instead of writing to a tree a live daemon may be reading.

// installOptions carries the caller's explicit decision about packages that
// carry no build attestation. The zero value prompts on a terminal and refuses
// in a non-interactive session; only an explicit operator opt-in bypasses the
// question.
type installOptions struct {
	allowUnattested bool
	stdin           io.Reader
	stderr          io.Writer
	// terminal is nil in production so the real stdin is queried; tests set it
	// to exercise both the prompt and the non-interactive refusal.
	terminal *bool
}

func (o installOptions) input() io.Reader {
	if o.stdin != nil {
		return o.stdin
	}
	return os.Stdin
}

func (o installOptions) output() io.Writer {
	if o.stderr != nil {
		return o.stderr
	}
	return os.Stderr
}

func (o installOptions) interactive() bool {
	if o.terminal != nil {
		return *o.terminal
	}
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// unattestedWarning is the operator-facing explanation shown before a native
// binary without observable GitHub build evidence is installed. It states what
// the attestation would have proven rather than implying the package is known
// to be malicious.
const unattestedWarning = "This application is a binary executable without GitHub build attestations. Its source code and build process cannot be independently verified, which may pose a risk to your privacy."

// confirmUnattestedInstall obtains consent for one package digest. It returns
// true only for an explicit "y"/"yes" on an interactive terminal, or when the
// operator supplied -allow-unattested. A non-interactive session without that
// flag is refused rather than silently accepting or silently cancelling, and
// EOF or any other answer declines.
func (o installOptions) confirmUnattestedInstall(appName, artifactSHA string) (bool, error) {
	if o.allowUnattested {
		return true, nil
	}
	name := sanitizeInstallDisplayName(appName)
	if !o.interactive() {
		return false, fmt.Errorf("refusing to install %s without build attestations in a non-interactive session; re-run with -allow-unattested to accept the privacy and origin risk", name)
	}
	fmt.Fprintf(o.output(), "%s\n\nAre you sure you want to install %s? [y/N] ", unattestedWarning, name)
	line, err := readStdinLine(o.input())
	if err != nil {
		fmt.Fprintln(o.output())
		if errors.Is(err, errNoStdinLine) {
			return false, nil
		}
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

// sanitizeInstallDisplayName makes a package-controlled name safe to print in
// a terminal prompt: no escape sequences, control characters or bidi overrides,
// valid UTF-8 and a bounded length. The name is presentation only; the digest
// is what binds the approval.
func sanitizeInstallDisplayName(name string) string {
	name = strings.ToValidUTF8(name, "\uFFFD")
	var b strings.Builder
	runes := 0
	lastSpace := false
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if runes == 120 {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		lastSpace = false
		runes++
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "this application"
	}
	if !utf8.ValidString(out) {
		return "this application"
	}
	return out
}

// installAppPackage installs or atomically replaces one package.
func installAppPackage(src, dataDir, socket, nativeLibDir string, opts ...installOptions) error {
	opt := installOptions{}
	if len(opts) > 0 {
		opt = opts[0]
	}
	listening, err := daemonListening(resolveSocket(dataDir, socket))
	if err != nil {
		return err
	}
	if listening {
		return installThroughDaemon(src, dataDir, socket, opt)
	}
	return installOffline(src, dataDir, socket, nativeLibDir, opt)
}

// removeAppPackage removes one installed package.
func removeAppPackage(appID, dataDir, socket string) error {
	listening, err := daemonListening(resolveSocket(dataDir, socket))
	if err != nil {
		return err
	}
	if listening {
		return removeThroughDaemon(appID, dataDir, socket)
	}
	return removeOffline(appID, dataDir, socket)
}

// daemonListening reports whether a daemon accepts connections on socket.
// Only an absent socket file or an actively refused connection reports false;
// every other failure is returned because it cannot distinguish a stopped
// daemon from an unreachable one.
func daemonListening(socket string) (bool, error) {
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err == nil {
		_ = conn.Close()
		return true, nil
	}
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ENOTSOCK):
		return false, nil
	}
	return false, fmt.Errorf("cannot tell whether capsulad is running on %s (%v); refusing to change the package tree behind a daemon that may be live", socket, err)
}

// errInstallCancelled reports an operator decision rather than a failure: the
// daemon discarded its staging tree when it asked for confirmation and nothing
// was installed.
var errInstallCancelled = errors.New("installation cancelled; nothing was installed")

// nativeProvenanceConfirmationReason is the gRPC google.rpc.ErrorInfo reason
// the daemon uses when a native package has no observable GitHub build
// evidence and needs an explicit operator decision.
const nativeProvenanceConfirmationReason = "NATIVE_PROVENANCE_CONFIRMATION_REQUIRED"

// unattestedChallenge is the daemon's request for consent, bound to the exact
// canonical package digest it validated.
type unattestedChallenge struct {
	appName     string
	artifactSHA string
}

// installThroughDaemon streams the package to the running daemon, which
// activates it in the live registry. A native package without build evidence
// is validated into staging first and then released before the daemon asks for
// consent; after an affirmative answer the exact same source is streamed again
// with the validated digest, which the daemon re-checks against its own
// canonical digest before committing.
func installThroughDaemon(src, dataDir, socket string, opt installOptions) error {
	archive, cleanup, err := packageForStream(src)
	if err != nil {
		return err
	}
	defer cleanup()
	conn, err := dial(resolveSocket(dataDir, socket))
	if err != nil {
		return err
	}
	defer conn.Close()
	confirmedSHA := ""
	for attempt := 0; ; attempt++ {
		res, err := sendInstallStream(conn, archive, confirmedSHA)
		if err == nil {
			return printInstallResult(res, dataDir)
		}
		challenge, ok := confirmationRequired(err)
		if !ok {
			return daemonPackageError(err, "install")
		}
		if attempt > 0 || confirmedSHA != "" {
			return fmt.Errorf("the daemon still requires provenance confirmation after it was given; nothing was installed")
		}
		accepted, cerr := opt.confirmUnattestedInstall(challenge.appName, challenge.artifactSHA)
		if cerr != nil {
			return cerr
		}
		if !accepted {
			return errInstallCancelled
		}
		confirmedSHA = challenge.artifactSHA
	}
}

// sendInstallStream performs one complete upload. confirmedSHA is empty for the
// first attempt; on a retry it is the digest the operator approved, so the
// daemon can refuse changed bytes instead of trusting the prompt.
func sendInstallStream(conn *grpc.ClientConn, archive, confirmedSHA string) (*frameworkv1.InstallApplicationResult, error) {
	// The upload is local and the daemon unpacks as it receives, but a
	// maximum-size package on a slow device still needs more than the usual
	// administration timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	stream, err := frameworkv1.NewApplicationServiceClient(conn).InstallApplication(ctx)
	if err != nil {
		return nil, err
	}
	open := &frameworkv1.InstallApplicationOpen{FileName: filepath.Base(archive), ConfirmedUnattestedSha256: confirmedSHA}
	if err := stream.Send(&frameworkv1.InstallApplicationRequest{
		Chunk: &frameworkv1.InstallApplicationRequest_Open{Open: open},
	}); err != nil {
		return nil, streamOutcome(stream, err)
	}
	f, err := os.Open(archive)
	if err != nil {
		_ = stream.CloseSend()
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			if err := stream.Send(&frameworkv1.InstallApplicationRequest{
				Chunk: &frameworkv1.InstallApplicationRequest_Content{Content: buf[:n]},
			}); err != nil {
				return nil, streamOutcome(stream, err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = stream.CloseSend()
			return nil, readErr
		}
	}
	return stream.CloseAndRecv()
}

// streamOutcome recovers the server's status when Send reports io.EOF, which is
// how a client-streaming RPC surfaces an early server rejection.
func streamOutcome(stream frameworkv1.ApplicationService_InstallApplicationClient, sendErr error) error {
	if errors.Is(sendErr, io.EOF) {
		if _, err := stream.CloseAndRecv(); err != nil {
			return err
		}
	}
	return sendErr
}

// confirmationRequired extracts the daemon's consent challenge. Only a
// FailedPrecondition carrying the documented ErrorInfo reason counts; a plain
// failure message is never enough to trigger a prompt.
func confirmationRequired(err error) (unattestedChallenge, bool) {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition {
		return unattestedChallenge{}, false
	}
	var info *errdetails.ErrorInfo
	for _, d := range st.Details() {
		if got, ok := d.(*errdetails.ErrorInfo); ok && got.GetReason() == nativeProvenanceConfirmationReason {
			info = got
			break
		}
	}
	if info == nil {
		return unattestedChallenge{}, false
	}
	sha := strings.ToLower(strings.TrimSpace(info.GetMetadata()["artifact_sha256"]))
	if !isSHA256Hex(sha) {
		return unattestedChallenge{}, false
	}
	return unattestedChallenge{
		appName:     info.GetMetadata()["app_name"],
		artifactSHA: sha,
	}, true
}

func isSHA256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func printInstallResult(res *frameworkv1.InstallApplicationResult, dataDir string) error {
	app := res.GetApplication()
	dir := filepath.Join(resolveDataDir(dataDir), "apps", app.GetAppId())
	switch {
	case !res.GetReplaced():
		fmt.Printf("installed %s (%s) into %s\n", app.GetAppId(), app.GetVersion(), dir)
	case res.GetPreviousVersion() == app.GetVersion():
		fmt.Printf("reinstalled %s (%s) into %s\n", app.GetAppId(), app.GetVersion(), dir)
	default:
		fmt.Printf("updated %s (%s -> %s) into %s\n", app.GetAppId(), res.GetPreviousVersion(), app.GetVersion(), dir)
	}
	fmt.Println("active now: the daemon reloaded its application registry")
	return nil
}

// removeThroughDaemon removes the package through the running daemon, which
// refuses an app that is running and keeps the app's stored settings.
func removeThroughDaemon(appID, dataDir, socket string) error {
	conn, err := dial(resolveSocket(dataDir, socket))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := frameworkv1.NewApplicationServiceClient(conn).UninstallApplication(ctx,
		&frameworkv1.UninstallApplicationRequest{AppId: appID}); err != nil {
		return daemonPackageError(err, "remove")
	}
	fmt.Printf("removed %s\n", appID)
	return nil
}

// daemonPackageError keeps the daemon's own refusal text (a running app, a
// rejected archive, a missing app) and gives a version-skew answer its own
// explanation. It never falls back to the on-disk path: the daemon is live.
func daemonPackageError(err error, operation string) error {
	st, _ := status.FromError(err)
	if st.Code() == codes.Unimplemented {
		return fmt.Errorf("the running daemon does not support package %s over its control socket; deploy the matching capsulad and capsulad-cli together, or stop capsulad and run this command offline", operation)
	}
	if st.Message() != "" {
		return errors.New(st.Message())
	}
	return err
}

// packageForStream returns a .tar.gz path for src. An archive is used as it
// is; a package directory is packaged into a temporary archive because the
// transport carries an archive, not a directory. The returned cleanup removes
// only the temporary file this call created.
func packageForStream(src string) (string, func(), error) {
	info, err := os.Stat(src)
	if err != nil {
		return "", nil, err
	}
	if !info.IsDir() {
		return src, func() {}, nil
	}
	out, err := os.CreateTemp("", "capsulad-package-*.tar.gz")
	if err != nil {
		return "", nil, err
	}
	name := out.Name()
	if err := out.Close(); err != nil {
		_ = os.Remove(name)
		return "", nil, err
	}
	if err := artifact.Write(src, name); err != nil {
		_ = os.Remove(name)
		return "", nil, err
	}
	return name, func() { _ = os.Remove(name) }, nil
}

// installOffline installs into <data-dir>/apps with nothing running. This is
// the documented deployment and recovery path; it prints the restart reminder
// because the daemon is not there to reload its registry.
func installOffline(src, dataDir, socket, nativeLibDir string, opt installOptions) error {
	archive, cleanup, err := packageForStream(src)
	if err != nil {
		return err
	}
	defer cleanup()
	confirmed := ""
	for {
		challenge, err := installOfflineAttempt(archive, dataDir, socket, nativeLibDir, confirmed, opt.allowUnattested)
		if err != nil {
			return err
		}
		if challenge == nil {
			return nil
		}
		if !isSHA256Hex(challenge.artifactSHA) {
			return fmt.Errorf("cannot bind provenance confirmation without a canonical package digest; nothing was installed")
		}
		accepted, err := opt.confirmUnattestedInstall(challenge.appName, challenge.artifactSHA)
		if err != nil {
			return err
		}
		if !accepted {
			return errInstallCancelled
		}
		confirmed = challenge.artifactSHA
	}
}

func installOfflineAttempt(src, dataDir, socket, nativeLibDir, confirmed string, allowUnattested bool) (*unattestedChallenge, error) {
	root := filepath.Join(resolveDataDir(dataDir), "apps")
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	pkg, err := artifact.OpenIn(staging, src)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	m := pkg.Manifest
	if err := checkNativeSDKRequirement(m, dataDir, nativeLibDir); err != nil {
		return nil, err
	}
	// Refuse a running app before asking for provenance consent: there is no
	// point in collecting an answer for an install that cannot proceed.
	if run := liveRun(dataDir, socket, m.ID); run != "" {
		return nil, fmt.Errorf("app %s is running (run %s); stop it before replacing the package", m.ID, run)
	}
	out, err := checkInstallProvenance(resolveDataDir(dataDir), pkg)
	if err != nil {
		return nil, err
	}
	if confirmed != "" && confirmed != out.Digest {
		return nil, fmt.Errorf("package changed after provenance confirmation; nothing was installed")
	}
	if err := provenance.ValidateInstallConfirmation(out, confirmed, allowUnattested); err != nil {
		if confirmed == "" && out.RequiresConfirmation() {
			return &unattestedChallenge{appName: out.AppName, artifactSHA: out.Digest}, nil
		}
		return nil, err
	}
	// The provenance check and an operator prompt can take long enough for the
	// service to start. Writing the package tree under a live daemon is the
	// exact failure the online path exists to avoid, so re-prove absence.
	listening, err := daemonListening(resolveSocket(dataDir, socket))
	if err != nil {
		return nil, err
	}
	if listening {
		return nil, fmt.Errorf("capsulad started while the package was being checked; nothing was installed — re-run the install so the daemon owns it")
	}
	store, err := provenance.OpenReceiptStore(resolveDataDir(dataDir))
	if err != nil {
		return nil, err
	}
	installed := false
	if _, err := os.Stat(filepath.Join(root, m.ID)); err == nil {
		installed = true
	}
	// A running app keeps its binary mapped: replacing the package under a
	// live run would leave the old process running from a deleted tree and
	// consume the space a retry needs. Require an explicit stop first. This is
	// a defensive re-check: the caller already proved no daemon is listening,
	// so an unreachable-daemon answer here can only mean it appeared since.
	if run := liveRun(dataDir, socket, m.ID); run != "" {
		return nil, fmt.Errorf("app %s is running (run %s); stop it before replacing the package", m.ID, run)
	}
	logs, _ := logbus.Open(logbus.Options{Clock: ids.NewClock(), MaxEntries: 100})
	reg, err := registry.Open(root, logs)
	if err != nil {
		return nil, err
	}
	app, err := reg.InstallPackage(pkg)
	if err != nil {
		return nil, err
	}
	if err := store.Put(out.InstallReceipt(app.ID(), app.Manifest.Version)); err != nil {
		// The package is already committed; a receipt write failure is
		// reported but must not turn a successful install into a failure.
		fmt.Fprintf(os.Stderr, "warning: package installed but its provenance receipt could not be saved: %v\n", err)
	}
	verb := "installed"
	if installed {
		verb = "updated"
	}
	fmt.Printf("%s %s (%s) into %s\n", verb, app.ID(), app.Manifest.Version, app.Dir)
	fmt.Println("restart capsulad to activate the installed package")
	return nil, nil
}

// provenanceVerifierForTest is set only by in-process CLI tests. Production
// configuration has no way to supply it.
var provenanceVerifierForTest func(dataDir, origin string, explicit bool) (*provenance.Client, error)

func checkInstallProvenance(dataDir string, pkg *artifact.Package) (provenance.InstallOutcome, error) {
	// Match the daemon's configuration precedence: CAPSULAD_PROVENANCE_VERIFIER
	// (including an explicit empty value) wins over the durable startup file.
	origin, explicit := os.LookupEnv("CAPSULAD_PROVENANCE_VERIFIER")
	resolve := provenance.ResolveVerifier
	if provenanceVerifierForTest != nil {
		resolve = provenanceVerifierForTest
	}
	client, configErr := resolve(dataDir, origin, explicit)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := provenance.CheckInstall(ctx, client, pkg)
	out, err = informationalCheckTimeout(out, err)
	if configErr != nil && err == nil {
		out.Status = provenance.InstallUnavailable
		out.Detail = "the provenance verifier configuration is unavailable"
	}
	return out, err
}

// informationalCheckTimeout turns a deadline into an unverified install only
// when the staged bytes already have a canonical digest. Without one the
// receipt would be empty, so the timeout must still abort the install.
func informationalCheckTimeout(out provenance.InstallOutcome, err error) (provenance.InstallOutcome, error) {
	if errors.Is(err, context.DeadlineExceeded) && isSHA256Hex(out.Digest) {
		out.Status = provenance.InstallUnavailable
		out.Detail = "the provenance check timed out; this is not a verification failure"
		return out, nil
	}
	return out, err
}

// removeOffline deletes one installed package directory with nothing running.
func removeOffline(appID, dataDir, socket string) error {
	if run := liveRun(dataDir, socket, appID); run != "" {
		return fmt.Errorf("app %s is running (run %s); stop it before removing", appID, run)
	}
	root := filepath.Join(resolveDataDir(dataDir), "apps")
	logs, _ := logbus.Open(logbus.Options{Clock: ids.NewClock(), MaxEntries: 100})
	reg, err := registry.Open(root, logs)
	if err != nil {
		return err
	}
	if err := reg.Uninstall(appID); err != nil {
		return err
	}
	if store, err := provenance.OpenReceiptStore(resolveDataDir(dataDir)); err == nil {
		if err := store.Delete(appID); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not remove provenance receipt: %v\n", err)
		}
	} else {
		fmt.Fprintf(os.Stderr, "warning: could not open provenance receipts: %v\n", err)
	}
	fmt.Printf("removed %s\n", appID)
	return nil
}
