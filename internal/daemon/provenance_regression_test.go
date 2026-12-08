package daemon

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/artifact"
	"capsulad/internal/provenance"
	"capsulad/internal/uichanges"
)

// awaitAppsInvalidation reports whether the Apps topic arrived within wait.
// Provenance shares the UI hub with unrelated topics: boot-time Bluetooth and
// Wi-Fi changes can reach a subscriber at any moment, so a provenance test must
// match the topic it asserts on instead of the next signal on the channel.
func awaitAppsInvalidation(t *testing.T, signals <-chan uichanges.Topic, wait time.Duration) bool {
	t.Helper()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		select {
		case topic, ok := <-signals:
			if !ok {
				return false
			}
			if topic == uichanges.Apps {
				return true
			}
		case <-deadline.C:
			return false
		}
	}
}

func TestProvenanceCacheOnlyDoesNotWaitForActiveCheck(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var blockOnce sync.Once
	srv, _ := newVerifyServer(t, func(w http.ResponseWriter, r provenance.Request) {
		blockOnce.Do(func() { close(started); <-release })
		writeVerified(w, r, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	done := make(chan struct{})
	go func() { defer close(done); _, _ = d.binaryProvenance(context.Background(), "test.probe", true) }()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r, err := d.binaryProvenance(ctx, "test.probe", false)
	close(release)
	<-done
	if err != nil || r.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED {
		t.Fatalf("cache-only result=%v err=%v", r, err)
	}
}

func TestJoinedProvenanceResultUsesOnlyThisChecksVerdict(t *testing.T) {
	verdict := &frameworkv1.BinaryProvenanceResult{AppId: "test.probe", Status: frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED}
	committed := joinedResult(&provCacheEntry{result: verdict, committed: true})
	if committed == nil || committed.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("committed joined result = %v", committed)
	}
	// A previous answer restored after an abandoned check, or a replacement's
	// receipt in a newer cache entry, is not the verdict of the check joined.
	if got := joinedResult(&provCacheEntry{result: verdict, previous: verdict}); got != nil {
		t.Fatalf("uncommitted joined result = %v, want none", got)
	}
	if got := joinedResult(&provCacheEntry{committed: true}); got != nil {
		t.Fatalf("committed entry without a result = %v, want none", got)
	}
	if got := joinedResult(nil); got != nil {
		t.Fatalf("nil entry = %v, want none", got)
	}
}

func TestProvenanceReplacementDuringCheckDiscardsResult(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var blockOnce sync.Once
	srv, _ := newVerifyServer(t, func(w http.ResponseWriter, r provenance.Request) {
		blockOnce.Do(func() { close(started); <-release })
		writeVerified(w, r, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	type outcome struct {
		res *frameworkv1.BinaryProvenanceResult
		err error
	}
	results := make(chan outcome, 1)
	go func() {
		r, err := d.binaryProvenance(context.Background(), "test.probe", true)
		results <- outcome{r, err}
	}()
	<-started
	dir := packageDirForTest(t, "test.probe", "2.0.0", "replacement")
	if _, err := installPackageDirForTest(t, d, context.Background(), dir); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	got := <-results
	if got.res != nil || status.Code(got.err) != codes.Aborted {
		t.Fatalf("replacement outcome = %+v, %v; want Aborted with no result", got.res, got.err)
	}
}

func TestProvenanceExplicitRefreshRetriesNotFound(t *testing.T) {
	srv, rec := newVerifyServer(t, func(w http.ResponseWriter, r provenance.Request) { writeOutcome(w, r, "not_found", http.StatusOK) }, func(w http.ResponseWriter, r provenance.Request) {
		writeVerified(w, r, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	a, _ := d.binaryProvenance(context.Background(), "test.probe", true)
	b, _ := d.binaryProvenance(context.Background(), "test.probe", true)
	if a.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED || b.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || rec.count() != 2 {
		t.Fatalf("first=%v second=%v requests=%d", a, b, rec.count())
	}
}

func TestProvenanceWorkflowRefDeclaration(t *testing.T) {
	probe := buildProbe(t)
	for _, tc := range []struct {
		ref  string
		want frameworkv1.ProvenanceStatus
	}{{"refs/tags/v1", frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED}, {"refs/heads/main", frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED}} {
		t.Run(tc.ref, func(t *testing.T) {
			srv, _ := newVerifyServer(t, func(w http.ResponseWriter, r provenance.Request) {
				if r.Workflow != ".github/workflows/release.yml@refs/tags/v1" {
					t.Errorf("request workflow %q", r.Workflow)
				}
				writeVerifiedRef(w, r, "owner/repo", ".github/workflows/release.yml", tc.ref)
			})
			mf := []byte(`id = "test.ref"
name = "Ref"
version = "1.0.0"
[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"
[github_attestation]
subject = "app"
bundle = "bundle.json"
repository = "owner/repo"
workflow = ".github/workflows/release.yml@refs/tags/v1"
`)
			d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) }, appInstall{id: "test.ref", binaryName: "app", binaryPath: probe, manifest: mf, files: map[string][]byte{"bundle.json": []byte(sigstoreTestBundle(t))}})
			r, err := d.binaryProvenance(context.Background(), "test.ref", true)
			if err != nil || r.GetStatus() != tc.want {
				t.Fatalf("result=%v err=%v", r, err)
			}
			if tc.want == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED && r.GetVerifiedWorkflow() != ".github/workflows/release.yml@refs/tags/v1" {
				t.Fatalf("workflow=%q", r.GetVerifiedWorkflow())
			}
		})
	}
}

func TestProvenanceRejectsSymlinkedPackageEvidence(t *testing.T) {
	probe := buildProbe(t)
	manifest := []byte(`id = "test.link"
name = "Link"
version = "1.0.0"

[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"

[github_attestation]
subject = "app"
bundle = "provenance/bundle.json"
repository = "owner/repo"
`)
	bundle := sigstoreTestBundle(t)
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
		appInstall{id: "test.link", binaryName: "app", binaryPath: probe, manifest: manifest,
			files: map[string][]byte{"provenance/bundle.json": []byte(bundle)}})
	app, _ := d.reg.Get("test.link")
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(bundle), 0o600); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(app.Dir, "provenance", "bundle.json")
	if err := os.Remove(bundlePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, bundlePath); err != nil {
		t.Fatal(err)
	}
	res, err := d.binaryProvenance(context.Background(), "test.link", true)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
		t.Fatalf("symlinked bundle = %v err=%v", res, err)
	}
	if rec.count() != 0 {
		t.Fatal("symlinked bundle reached the verifier")
	}

	appPath := filepath.Join(app.Dir, "app")
	if err := os.Remove(appPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, appPath); err != nil {
		t.Fatal(err)
	}
	res, err = d.binaryProvenance(context.Background(), "test.link", true)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
		t.Fatalf("symlinked executable = %v err=%v", res, err)
	}
	if rec.count() != 0 {
		t.Fatal("symlinked executable reached the verifier")
	}
}

func TestProvenanceRejectsInvalidWorkflowGrammar(t *testing.T) {
	probe := buildProbe(t)
	manifest := []byte(`id = "test.workflow"
name = "Workflow"
version = "1.0.0"

[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"

[github_attestation]
subject = "app"
bundle = "bundle.json"
repository = "owner/repo"
workflow = "release.yml"
`)
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
		appInstall{id: "test.workflow", binaryName: "app", binaryPath: probe, manifest: manifest,
			files: map[string][]byte{"bundle.json": []byte(sigstoreTestBundle(t))}})
	res, err := d.binaryProvenance(context.Background(), "test.workflow", true)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
		t.Fatalf("invalid workflow = %v err=%v", res, err)
	}
	if rec.count() != 0 {
		t.Fatal("invalid workflow reached the verifier")
	}
}

func TestProvenanceCachePrunedOnUninstall(t *testing.T) {
	srv, _ := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	res, err := d.binaryProvenance(ctx, "test.probe", true)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("initial = %v err=%v", res, err)
	}
	d.provMu.Lock()
	_, cached := d.provCache["test.probe"]
	d.provMu.Unlock()
	if !cached {
		t.Fatal("verified result was not cached")
	}
	if err := d.UninstallPackage("test.probe"); err != nil {
		t.Fatal(err)
	}
	d.provMu.Lock()
	_, cached = d.provCache["test.probe"]
	d.provMu.Unlock()
	if cached {
		t.Fatal("cache retained an uninstalled app")
	}
	if _, err := d.binaryProvenance(ctx, "test.probe", false); status.Code(err) != codes.NotFound {
		t.Fatalf("after uninstall = %v, want NotFound", err)
	}

	dir := packageDirForTest(t, "test.probe", "2.0.0", "reinstalled")
	if _, err := installPackageDirForTest(t, d, ctx, dir); err != nil {
		t.Fatal(err)
	}
	res, err = d.binaryProvenance(ctx, "test.probe", false)
	if err != nil {
		t.Fatal(err)
	}
	app, ok := d.reg.Get("test.probe")
	if !ok {
		t.Fatal("reinstalled app missing")
	}
	wantDigest, derr := artifact.Digest(app.Dir)
	if derr != nil {
		t.Fatal(derr)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || res.GetSubjectSha256Hex() != wantDigest {
		t.Fatalf("reinstalled result = %v subject=%s, want fresh verification of %s", res, res.GetSubjectSha256Hex(), wantDigest)
	}
}

func TestProvenanceInvalidationWhenEvidenceChanges(t *testing.T) {
	srv, _ := newVerifyServer(t,
		func(w http.ResponseWriter, req provenance.Request) {
			writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
		},
		func(w http.ResponseWriter, req provenance.Request) {
			writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
		},
		func(w http.ResponseWriter, req provenance.Request) {
			writeOutcome(w, req, "unavailable", http.StatusServiceUnavailable)
		},
	)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	signals, stop := d.uiChanges.Subscribe()
	defer stop()
	ctx := context.Background()

	waitSignal := func() {
		t.Helper()
		if !awaitAppsInvalidation(t, signals, 2*time.Second) {
			t.Fatal("expected an Apps invalidation")
		}
	}
	noSignal := func() {
		t.Helper()
		if awaitAppsInvalidation(t, signals, 200*time.Millisecond) {
			t.Fatal("unchanged evidence woke watchers")
		}
	}

	if res, err := d.binaryProvenance(ctx, "test.probe", true); err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("first check = %v err=%v", res, err)
	}
	waitSignal() // first population is a change
	if res, err := d.binaryProvenance(ctx, "test.probe", true); err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("repeat check = %v err=%v", res, err)
	}
	noSignal()
	res, err := d.binaryProvenance(ctx, "test.probe", true)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED {
		t.Fatalf("outage check = %v err=%v", res, err)
	}
	waitSignal() // Verified -> Unverified must notify
}

func TestProvenanceInternalTimeoutCachesOutcome(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	// The helper sends its default verified response for the first request and
	// the blocking callback for the second.
	srv, _ := newVerifyServer(t, nil, nil, func(w http.ResponseWriter, req provenance.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})
	t.Cleanup(unblock)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	small := packageDirForTest(t, "test.small", "1.0.0", "small")
	if _, err := installPackageDirForTest(t, d, ctx, small); err != nil {
		t.Fatal(err)
	}
	// Subscribe before the first check so its first-population invalidation is
	// not missed; the hub does not replay signals.
	signals, stop := d.uiChanges.Subscribe()
	defer stop()
	res, err := d.binaryProvenance(ctx, "test.small", true)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("first check = %v err=%v", res, err)
	}
	// A generous internal budget keeps hashing under -race from consuming it
	// before the verifier is reached; the handler then blocks until it expires.
	d.provTimeout = time.Second
	results := make(chan *frameworkv1.BinaryProvenanceResult, 1)
	errs := make(chan error, 1)
	go func() {
		r, e := d.binaryProvenance(ctx, "test.small", true)
		results <- r
		errs <- e
	}()
	select {
	case <-entered:
	case r := <-results:
		t.Fatalf("second check returned before verifier: %v err=%v", r, <-errs)
	case <-time.After(5 * time.Second):
		t.Fatal("second check never reached the verifier")
	}
	res, err = <-results, <-errs
	unblock()
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || !strings.Contains(res.GetDetail(), "timed out") {
		t.Fatalf("internal timeout = %v err=%v", res, err)
	}
	// The cached outcome must be what cache-only readers see, not "not checked"
	// and not the previous Verified result.
	cached, err := d.binaryProvenance(ctx, "test.small", false)
	if err != nil || cached.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || !strings.Contains(cached.GetDetail(), "timed out") {
		t.Fatalf("cache-only after timeout = %v err=%v", cached, err)
	}
	if !awaitAppsInvalidation(t, signals, 5*time.Second) {
		t.Fatal("Verified -> Unverified did not notify peer sessions")
	}
}

func TestProvenanceCancelKeepsPreviousVerdict(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	srv, _ := newVerifyServer(t, nil, nil, func(w http.ResponseWriter, req provenance.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})
	t.Cleanup(unblock)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	base := context.Background()
	small := packageDirForTest(t, "test.small", "1.0.0", "small")
	if _, err := installPackageDirForTest(t, d, base, small); err != nil {
		t.Fatal(err)
	}
	signals, stop := d.uiChanges.Subscribe()
	defer stop()
	res, err := d.binaryProvenance(base, "test.small", true)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("first check = %v err=%v", res, err)
	}
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	errs := make(chan error, 1)
	go func() {
		_, e := d.binaryProvenance(ctx, "test.small", true)
		errs <- e
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("second check never reached the verifier")
	}
	// While the refresh is in flight, cache-only readers keep the previous
	// completed answer instead of observing a pending state.
	during, err := d.binaryProvenance(base, "test.small", false)
	if err != nil || during.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("cache-only during refresh = %v err=%v", during, err)
	}
	cancel()
	if err := <-errs; status.Code(err) != codes.Canceled {
		t.Fatalf("canceled check err = %v, want Canceled", err)
	}
	unblock()
	after, err := d.binaryProvenance(base, "test.small", false)
	if err != nil || after.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("cache-only after cancel = %v err=%v", after, err)
	}
	if awaitAppsInvalidation(t, signals, 300*time.Millisecond) {
		t.Fatal("cancellation published an evidence invalidation")
	}
}
