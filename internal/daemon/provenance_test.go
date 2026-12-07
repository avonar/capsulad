package daemon

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/artifact"
	"capsulad/internal/provenance"
	"capsulad/internal/provenance/provenancetest"
)

const testNonceHeader = "X-Test-Provenance-Nonce"

var daemonTestSigningKey = func() *ecdsa.PrivateKey {
	key, err := provenancetest.GenerateKey()
	if err != nil {
		panic(err)
	}
	return key
}()

func sigstoreTestBundle(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "provenance", "fixtures", "apps-bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type verifyRecorder struct {
	mu   sync.Mutex
	reqs []provenance.Request
	// responses lets one test change an outcome after the first request.
	responses []func(w http.ResponseWriter, req provenance.Request)
}

func (r *verifyRecorder) add(req provenance.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
}

func (r *verifyRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *verifyRecorder) last() provenance.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

func newVerifyServer(t *testing.T, responses ...func(w http.ResponseWriter, req provenance.Request)) (*httptest.Server, *verifyRecorder) {
	t.Helper()
	rec := &verifyRecorder{responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != provenance.VerifyPath {
			http.NotFound(w, r)
			return
		}
		var req provenance.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		rec.add(req)
		w.Header().Set(testNonceHeader, r.Header.Get(provenance.NonceHeader))
		rec.mu.Lock()
		var fn func(http.ResponseWriter, provenance.Request)
		if len(rec.responses) > 0 {
			fn = rec.responses[0]
			rec.responses = rec.responses[1:]
		}
		rec.mu.Unlock()
		if fn == nil {
			writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
			return
		}
		fn(w, req)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func writeVerified(w http.ResponseWriter, req provenance.Request, repo, workflow string) {
	writeVerifiedRef(w, req, repo, workflow, "refs/tags/apps-1")
}

func writeVerifiedRef(w http.ResponseWriter, req provenance.Request, repo, workflow, workflowRef string) {
	_ = provenancetest.WriteSignedJSON(w, daemonTestSigningKey, w.Header().Get(testNonceHeader), http.StatusOK, map[string]any{
		"status": "verified", "sha256": req.SHA256, "detail": "attestation matches",
		"repository": repo, "repository_id": "1454367395", "workflow": workflow,
		"workflow_ref": workflowRef,
		"commit_sha":   strings.Repeat("a", 40), "verified_at_unix_ms": 1790000000000,
		"trusted_root_current": true,
	})
}

func writeOutcome(w http.ResponseWriter, req provenance.Request, status string, code int) {
	_ = provenancetest.WriteSignedJSON(w, daemonTestSigningKey, w.Header().Get(testNonceHeader), code, map[string]any{"status": status, "sha256": req.SHA256, "detail": "outcome " + status})
}

func shaFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func enableVerifier(t *testing.T, d *Daemon, rawURL string) {
	t.Helper()
	client, err := provenance.NewClientWithResponseKeyForTest(rawURL, &daemonTestSigningKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	d.prov = client
}

func TestBinaryProvenanceFirstPartyPackageUsesCanonicalDigest(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("status = %v, want VERIFIED (%s)", res.GetStatus(), res.GetDetail())
	}
	if res.GetVerifiedRepository() != "m4l3vich/capsulad" || res.GetVerifiedCommitSha() == "" {
		t.Fatalf("verified identity = %+v", res)
	}
	app, _ := d.reg.Get("test.probe")
	want, err := artifact.Digest(app.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.last(); got.Kind != provenance.KindFirstPartyApp || got.SHA256 != want ||
		got.Repository != "" || got.Workflow != "" || got.Bundle != "" {
		t.Fatalf("request = %+v, want first_party_app digest %s only", got, want)
	}
	if res.GetSubjectSha256Hex() != want {
		t.Fatalf("subject = %s, want %s", res.GetSubjectSha256Hex(), want)
	}

	// A later watcher rebuild (refresh=false) must answer from cache.
	before := rec.count()
	for range 3 {
		if _, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"}); err != nil {
			t.Fatal(err)
		}
	}
	if rec.count() != before {
		t.Fatalf("cache-only watcher issued %d network requests", rec.count()-before)
	}
}

func TestBinaryProvenanceBuiltinUsesRunningCoreDigest(t *testing.T) {
	srv, rec := newVerifyServer(t, func(w http.ResponseWriter, req provenance.Request) {
		writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-core.yml")
	})
	corePath := filepath.Join(t.TempDir(), "capsulad")
	if err := os.WriteFile(corePath, []byte("running core image bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) {
		enableVerifier(t, d, srv.URL)
		d.coreExecutable = corePath
	})
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: clockAppID, Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("status = %v, want VERIFIED (%s)", res.GetStatus(), res.GetDetail())
	}
	want := shaFile(t, corePath)
	got := rec.last()
	if got.Kind != provenance.KindFirstPartyCore || got.SHA256 != want || got.Repository != "" || got.Bundle != "" {
		t.Fatalf("request = %+v, want first_party_core %s only", got, want)
	}
	if res.GetSubjectSha256Hex() != want {
		t.Fatalf("subject = %s, want %s", res.GetSubjectSha256Hex(), want)
	}
}

func TestBinaryProvenanceThirdPartyDeclaration(t *testing.T) {
	bundle := sigstoreTestBundle(t)
	manifest := []byte(`id = "test.thirdparty"
name = "Third party"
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
workflow = ".github/workflows/release.yml"
`)
	probe := buildProbe(t)
	srv, rec := newVerifyServer(t, func(w http.ResponseWriter, req provenance.Request) {
		writeVerified(w, req, "owner/repo", ".github/workflows/release.yml")
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
		appInstall{id: "test.thirdparty", binaryName: "app", binaryPath: probe, manifest: manifest,
			files: map[string][]byte{"provenance/bundle.json": []byte(bundle)}})
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.thirdparty", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("status = %v, want VERIFIED (%s)", res.GetStatus(), res.GetDetail())
	}
	app, _ := d.reg.Get("test.thirdparty")
	want := shaFile(t, filepath.Join(app.Dir, "app"))
	got := rec.last()
	if got.Kind != provenance.KindGitHubAttestation || got.SHA256 != want || got.Repository != "owner/repo" ||
		got.Workflow != ".github/workflows/release.yml" || got.Bundle != bundle {
		t.Fatalf("request = %+v, want declared executable digest and bundle", got)
	}
	if res.GetSubjectSha256Hex() != want {
		t.Fatalf("subject = %s, want entrypoint digest %s", res.GetSubjectSha256Hex(), want)
	}
}

func TestBinaryProvenanceRejectsUnrelatedSubjectAndMalformedBundle(t *testing.T) {
	probe := buildProbe(t)
	base := `id = "test.bad"
name = "Bad"
version = "1.0.0"

[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"

[github_attestation]
subject = %q
bundle = %q
repository = %q
`
	cases := []struct {
		name    string
		subject string
		bundle  string
		repo    string
		files   map[string][]byte
	}{
		{"subject mismatch", "helper", "bundle.json", "owner/repo", map[string][]byte{
			"helper": []byte("another binary"), "bundle.json": []byte(sigstoreTestBundle(t)),
		}},
		{"not a bundle", "app", "notes.txt", "owner/repo", map[string][]byte{
			"notes.txt": []byte("this is not a sigstore bundle"),
		}},
		{"invalid repository", "app", "bundle.json", "not a repo", map[string][]byte{
			"bundle.json": []byte(sigstoreTestBundle(t)),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := newVerifyServer(t)
			manifest := []byte(fmt.Sprintf(base, tc.subject, tc.bundle, tc.repo))
			files := tc.files
			d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
				appInstall{id: "test.bad", binaryName: "app", binaryPath: probe, manifest: manifest, files: files})
			ctx := context.Background()
			client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
			res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.bad", Refresh: true})
			if err != nil {
				t.Fatal(err)
			}
			if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
				t.Fatalf("status = %v, want VERIFICATION_FAILED (%s)", res.GetStatus(), res.GetDetail())
			}
			if rec.count() != 0 {
				t.Fatalf("malformed declaration reached the verifier %d times", rec.count())
			}
		})
	}
}

func TestBinaryProvenanceNoEvidenceAndFailure(t *testing.T) {
	srv, _ := newVerifyServer(t,
		func(w http.ResponseWriter, req provenance.Request) { writeOutcome(w, req, "not_found", http.StatusOK) },
		func(w http.ResponseWriter, req provenance.Request) {
			writeOutcome(w, req, "verification_failed", http.StatusOK)
		},
	)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED {
		t.Fatalf("not_found mapped to %v, want NOT_PROVIDED", res.GetStatus())
	}

	// A replacement identity gets its own lookup; the scripted/declaration-free
	// path still reports a completed failed verdict as a failure.
	srv2, _ := newVerifyServer(t, func(w http.ResponseWriter, req provenance.Request) {
		writeOutcome(w, req, "verification_failed", http.StatusOK)
	})
	d2, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv2.URL) })
	client2 := frameworkv1.NewApplicationServiceClient(dialTest(t, d2.cfg.SocketPath))
	res2, err := client2.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
		t.Fatalf("verification_failed mapped to %v", res2.GetStatus())
	}
}

func TestBinaryProvenanceOutageIsUnverifiedAndRefreshes(t *testing.T) {
	var requests int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req provenance.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set(testNonceHeader, r.Header.Get(provenance.NonceHeader))
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n == 1 {
			writeOutcome(w, req, "unavailable", http.StatusServiceUnavailable)
			return
		}
		writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
	}))
	defer srv.Close()
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || !strings.Contains(res.GetDetail(), "not a verification failure") {
		t.Fatalf("outage = %v (%s), want UNVERIFIED non-failure", res.GetStatus(), res.GetDetail())
	}
	if res.GetSubjectSha256Hex() == "" {
		t.Fatal("outage result lost the computed subject digest")
	}
	mu.Lock()
	afterFirst := requests
	mu.Unlock()

	// Watcher rebuilds use the cached outage and must not issue traffic.
	for range 3 {
		if _, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	if requests != afterFirst {
		t.Fatalf("cached unavailable result caused %d extra requests", requests-afterFirst)
	}
	mu.Unlock()

	// An explicit refresh retries after the cached outage and can recover.
	res, err = client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("refresh after outage = %v (%s), want VERIFIED", res.GetStatus(), res.GetDetail())
	}
}

func TestBinaryProvenanceReplacementCannotReuseEvidence(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("initial status = %v", res.GetStatus())
	}
	firstDigest := rec.last().SHA256

	dir := packageDirForTest(t, "test.probe", "2.0.0", "replacement bytes")
	if _, err := installPackageDirForTest(t, d, ctx, dir); err != nil {
		t.Fatal(err)
	}

	// A watcher rebuild must not return the old verified verdict or hash the
	// replacement implicitly; it reports that this identity is unchecked.
	res, err = client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	appNow, ok := d.reg.Get("test.probe")
	if !ok {
		t.Fatal("replacement missing")
	}
	wantNow, derr := artifact.Digest(appNow.Dir)
	if derr != nil {
		t.Fatal(derr)
	}
	if res.GetStatus() == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED && res.GetSubjectSha256Hex() != wantNow {
		t.Fatal("stale verified result survived a package replacement")
	}
	if res.GetSubjectSha256Hex() != wantNow {
		t.Fatalf("replacement result subject %s, want fresh digest %s", res.GetSubjectSha256Hex(), wantNow)
	}

	res, err = client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("replacement refresh = %v (%s)", res.GetStatus(), res.GetDetail())
	}
	app, _ := d.reg.Get("test.probe")
	want, err := artifact.Digest(app.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if rec.last().SHA256 != want || rec.last().SHA256 == firstDigest {
		t.Fatalf("replacement request digest = %s, want new %s (old %s)", rec.last().SHA256, want, firstDigest)
	}
}

func TestBinaryProvenanceWithoutVerifierIsVisibleToCacheOnlyRead(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || !strings.Contains(res.GetDetail(), "unavailable") {
		t.Fatalf("explicit check = %v (%s)", res.GetStatus(), res.GetDetail())
	}
	// The Web UI follows the explicit command with a cache-only snapshot. That
	// read must show the same reason instead of the "not checked yet"
	// placeholder, or the button appears to do nothing.
	cached, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	if cached.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || cached.GetDetail() != res.GetDetail() {
		t.Fatalf("cache-only read = %v (%s), want %q", cached.GetStatus(), cached.GetDetail(), res.GetDetail())
	}
}

func TestBinaryProvenanceScriptedPackage(t *testing.T) {
	script := filepath.Join(t.TempDir(), "main.js")
	if err := os.WriteFile(script, []byte("print('hi')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`id = "test.script"
name = "Script"
version = "1.0.0"

[entrypoint]
runtime = "quickjs"
path = "main.js"
`)
	cases := []struct {
		name   string
		reply  func(w http.ResponseWriter, req provenance.Request)
		status frameworkv1.ProvenanceStatus
	}{
		{"official release verifies", func(w http.ResponseWriter, req provenance.Request) {
			writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
		}, frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED},
		{"unofficial script has no published archive", func(w http.ResponseWriter, req provenance.Request) {
			writeOutcome(w, req, "not_found", http.StatusOK)
		}, frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := newVerifyServer(t, tc.reply)
			d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
				appInstall{id: "test.script", binaryName: "main.js", binaryPath: script, manifest: manifest})
			ctx := context.Background()
			client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
			res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.script", Refresh: true})
			if err != nil {
				t.Fatal(err)
			}
			if res.GetStatus() != tc.status {
				t.Fatalf("status = %v, want %v (%s)", res.GetStatus(), tc.status, res.GetDetail())
			}
			if rec.last().Kind != provenance.KindFirstPartyApp {
				t.Fatalf("scripted package used kind %q, want first_party_app", rec.last().Kind)
			}
		})
	}
}

func TestBinaryProvenanceRejectsMismatchedVerifiedIdentity(t *testing.T) {
	bundle := sigstoreTestBundle(t)
	manifest := []byte(`id = "test.identity"
name = "Identity"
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
`)
	probe := buildProbe(t)
	srv, _ := newVerifyServer(t, func(w http.ResponseWriter, req provenance.Request) {
		// The digest verifies, but against a different repository than declared.
		writeVerified(w, req, "evil/repo", ".github/workflows/release.yml")
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
		appInstall{id: "test.identity", binaryName: "app", binaryPath: probe, manifest: manifest,
			files: map[string][]byte{"bundle.json": []byte(bundle)}})
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.identity", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED {
		t.Fatalf("status = %v, want UNVERIFIED malformed response (%s)", res.GetStatus(), res.GetDetail())
	}
	if res.GetVerifiedRepository() != "" || res.GetVerifiedWorkflow() != "" || res.GetVerifiedCommitSha() != "" {
		t.Fatalf("malformed verified response left identity fields: %+v", res)
	}
}

func TestBinaryProvenanceWatcherWithoutCacheDoesNotContactVerifier(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || !strings.Contains(res.GetDetail(), "not been checked") {
		t.Fatalf("cache-only miss = %v (%s)", res.GetStatus(), res.GetDetail())
	}
	if rec.count() != 0 {
		t.Fatalf("cache-only miss issued %d verifier requests", rec.count())
	}
}
