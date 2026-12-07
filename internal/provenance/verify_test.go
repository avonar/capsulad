package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewClientRejectsUnsafeOrigins(t *testing.T) {
	for _, origin := range []string{
		"",
		"http://example.com",
		"https://",
		"ftp://example.com",
		"https://user:pass@example.com",
		"https://example.com/?x=1",
	} {
		if _, err := NewClient(origin); err == nil {
			t.Fatalf("NewClient(%q) was accepted", origin)
		}
	}
	if _, err := NewClient("https://example.com"); err != nil {
		t.Fatalf("https origin rejected: %v", err)
	}
	if _, err := NewClient("http://127.0.0.1:1234"); err != nil {
		t.Fatalf("loopback http origin rejected: %v", err)
	}
}

func trustedRoot() *bool {
	v := true
	return &v
}

func verifiedResult(sha string) Result {
	return Result{
		Status: StatusVerified, SHA256: sha, Repository: "m4l3vich/capsulad",
		RepositoryID: "1454367395", Workflow: ".github/workflows/release-apps.yml",
		WorkflowRef: "refs/tags/apps-1", CommitSHA: strings.Repeat("b", 40),
		VerifiedAtUnixMS: 1, TrustedRootCurrent: trustedRoot(),
	}
}

func TestVerifyFirstPartySendsOnlyDigest(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != VerifyPath {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(verifiedResult(strings.Repeat("a", 64)))
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	res, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusVerified {
		t.Fatalf("status = %s", res.Status)
	}
	if len(body) != 2 || body["kind"] != KindFirstPartyApp || body["sha256"] != digest {
		t.Fatalf("first-party body = %#v, want kind and sha256 only", body)
	}
}

func TestVerifyGitHubAttestationSendsEvidence(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		_ = json.NewEncoder(w).Encode(Result{Status: StatusNotFound, SHA256: strings.Repeat("c", 64)})
	}))
	defer srv.Close()
	client, _ := NewClient(srv.URL)
	digest := strings.Repeat("c", 64)
	res, err := client.Verify(context.Background(), Request{
		Kind: KindGitHubAttestation, SHA256: digest, Repository: "owner/repo",
		Workflow: ".github/workflows/release.yml", Bundle: `{"verificationMaterial":{}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusNotFound {
		t.Fatalf("status = %s", res.Status)
	}
	if body["kind"] != KindGitHubAttestation || body["repository"] != "owner/repo" ||
		body["workflow"] != ".github/workflows/release.yml" || body["bundle"] != `{"verificationMaterial":{}}` {
		t.Fatalf("github body = %#v", body)
	}
}

func TestVerifyRequestValidation(t *testing.T) {
	client, err := NewClient("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	cases := []Request{
		{Kind: "other", SHA256: digest},
		{Kind: KindFirstPartyApp, SHA256: "short"},
		{Kind: KindFirstPartyApp, SHA256: strings.ToUpper(digest)},
		{Kind: KindFirstPartyApp, SHA256: digest, Repository: "owner/repo"},
		{Kind: KindGitHubAttestation, SHA256: digest},
		{Kind: KindGitHubAttestation, SHA256: digest, Repository: "not a repo", Bundle: "{}"},
	}
	for _, req := range cases {
		if _, err := client.Verify(context.Background(), req); err == nil {
			t.Fatalf("request %+v was accepted", req)
		}
	}
}

func TestVerifyResponseValidation(t *testing.T) {
	digest := strings.Repeat("a", 64)
	verifiedJSON := func(mutate func(map[string]any)) string {
		m := map[string]any{
			"status": "verified", "sha256": digest, "repository": "o/r", "repository_id": "1454367395",
			"workflow": ".github/workflows/release.yml", "workflow_ref": "refs/heads/main",
			"commit_sha": strings.Repeat("b", 40), "verified_at_unix_ms": 1, "trusted_root_current": true,
		}
		if mutate != nil {
			mutate(m)
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	cases := []struct {
		name            string
		code            int
		body            string
		wantUnavailable bool
	}{
		{"server error is unavailable", http.StatusServiceUnavailable, `{"status":"unavailable","sha256":"` + digest + `"}`, true},
		{"bad request is an error", http.StatusBadRequest, `{"status":"invalid_request"}`, false},
		{"unknown status", http.StatusOK, `{"status":"maybe","sha256":"` + digest + `"}`, false},
		{"digest mismatch", http.StatusOK, `{"status":"not_found","sha256":"` + strings.Repeat("b", 64) + `"}`, false},
		{"verified missing repository", http.StatusOK, verifiedJSON(func(m map[string]any) { delete(m, "repository") }), false},
		{"verified missing workflow", http.StatusOK, verifiedJSON(func(m map[string]any) { delete(m, "workflow") }), false},
		{"verified missing workflow ref", http.StatusOK, verifiedJSON(func(m map[string]any) { delete(m, "workflow_ref") }), false},
		{"verified missing repository id", http.StatusOK, verifiedJSON(func(m map[string]any) { delete(m, "repository_id") }), false},
		{"verified malformed repository id", http.StatusOK, verifiedJSON(func(m map[string]any) { m["repository_id"] = "abc" }), false},
		{"verified missing timestamp", http.StatusOK, verifiedJSON(func(m map[string]any) { delete(m, "verified_at_unix_ms") }), false},
		{"verified stale trusted root", http.StatusOK, verifiedJSON(func(m map[string]any) { m["trusted_root_current"] = false }), false},
		{"verified with malformed commit", http.StatusOK, verifiedJSON(func(m map[string]any) { m["commit_sha"] = "xyz" }), false},
		{"trailing data", http.StatusOK, `{"status":"not_found","sha256":"` + digest + `"}{}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			client, _ := NewClient(srv.URL)
			res, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest})
			if tc.wantUnavailable {
				if err != nil || res.Status != StatusUnavailable {
					t.Fatalf("res=%+v err=%v, want unavailable outcome", res, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("response accepted: %+v", res)
			}
		})
	}
}

func TestVerifyDecodesWorkflowRef(t *testing.T) {
	digest := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(verifiedResult(digest))
	}))
	defer srv.Close()
	client, _ := NewClient(srv.URL)
	res, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest})
	if err != nil {
		t.Fatal(err)
	}
	if res.Workflow != ".github/workflows/release-apps.yml" || res.WorkflowRef != "refs/tags/apps-1" {
		t.Fatalf("workflow=%q workflow_ref=%q", res.Workflow, res.WorkflowRef)
	}
	if res.TrustedRootCurrent == nil || !*res.TrustedRootCurrent {
		t.Fatal("trusted root not decoded")
	}
}

func TestVerifyRejectsOffOriginRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect target was followed")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+VerifyPath, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	client, _ := NewClient(srv.URL)
	_, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: strings.Repeat("a", 64)})
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("off-origin redirect err = %v", err)
	}
}

func TestVerifyRejectsRequestThatEscapesPastBodyLimit(t *testing.T) {
	// A raw bundle under MaxBundleBytes can still exceed the encoded body limit
	// once JSON string escaping is applied; it must be refused locally.
	client, err := NewClient("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	bundle := strings.Repeat(`"`, 600<<10)
	if int64(len(bundle)) > MaxBundleBytes {
		t.Fatalf("test bundle %d exceeds raw cap %d", len(bundle), MaxBundleBytes)
	}
	_, err = client.Verify(context.Background(), Request{
		Kind: KindGitHubAttestation, SHA256: strings.Repeat("a", 64),
		Repository: "owner/repo", Bundle: bundle,
	})
	if err == nil || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("oversized encoded request err = %v, want ErrInvalidRequest", err)
	}
}

func TestVerifyDocumentedInvalidRequestOutcome(t *testing.T) {
	digest := strings.Repeat("a", 64)
	body := `{"status":"invalid_request","detail":"workflow is not accepted"}`
	serve := func(status int, payload string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, payload)
		}))
	}
	github := Request{Kind: KindGitHubAttestation, SHA256: digest, Repository: "owner/repo",
		Workflow: ".github/workflows/release.yml", Bundle: "{}"}
	for _, tc := range []struct {
		name        string
		req         Request
		wantInvalid bool
	}{
		{"third-party declaration rejected", github, true},
		{"first-party request is our contract drift", Request{Kind: KindFirstPartyApp, SHA256: digest}, false},
		{"third-party malformed 400 body", github, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := body
			if tc.name == "third-party malformed 400 body" {
				payload = "not json"
			}
			srv := serve(http.StatusBadRequest, payload)
			defer srv.Close()
			client, _ := NewClient(srv.URL)
			_, err := client.Verify(context.Background(), tc.req)
			if err == nil || errors.Is(err, ErrInvalidRequest) != tc.wantInvalid {
				t.Fatalf("err=%v, wantInvalid=%v", err, tc.wantInvalid)
			}
			if !tc.wantInvalid && errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("unrelated 400 became a declaration failure: %v", err)
			}
		})
	}
}

func TestValidateWorkflowGrammar(t *testing.T) {
	digest := strings.Repeat("a", 64)
	base := Request{Kind: KindGitHubAttestation, SHA256: digest, Repository: "owner/repo", Bundle: "{}"}
	for _, workflow := range []string{
		"",
		".github/workflows/release.yml",
		".github/workflows/release.yaml@refs/tags/v1.2.3",
		".github/workflows/deploy.yml@refs/heads/main",
	} {
		req := base
		req.Workflow = workflow
		if err := validateRequest(req); err != nil {
			t.Fatalf("workflow %q rejected: %v", workflow, err)
		}
	}
	for _, workflow := range []string{
		"release.yml",
		".github/workflows/release.yml@main",
		".github/workflows/release.yml@refs/pull/1",
		".github/workflows/../release.yml",
		"https://github.com/o/r/.github/workflows/release.yml",
	} {
		req := base
		req.Workflow = workflow
		if err := validateRequest(req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("workflow %q = %v, want ErrInvalidRequest", workflow, err)
		}
	}
}
