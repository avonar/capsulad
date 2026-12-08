package webui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/firstparty"
)

const testUnattestedSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// provenanceChallenge builds the daemon's typed consent refusal exactly as the
// framework service publishes it.
func provenanceChallenge(t *testing.T, appName, digest string) error {
	t.Helper()
	withDetails, err := status.New(codes.FailedPrecondition,
		"This application is a binary executable without GitHub build attestations.").
		WithDetails(&errdetails.ErrorInfo{
			Reason: provenanceReason,
			Domain: "capsulad.framework.v1",
			Metadata: map[string]string{
				provenanceMetadataAppName: appName,
				provenanceMetadataDigest:  digest,
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	return withDetails.Err()
}

func TestAppInstallReturnsStructuredProvenanceChallenge(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	csrf := csrfToken(t, c, env.ts.URL)

	env.back.mu.Lock()
	env.back.installErr = provenanceChallenge(t, "Test Player", testUnattestedSHA)
	env.back.mu.Unlock()

	code, body := rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps",
		strings.NewReader("archive"), "application/gzip", map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusConflict {
		t.Fatalf("challenge status = %d %v, want 409", code, body)
	}
	if body["code"] != provenanceConfirmationCode || body["app_name"] != "Test Player" ||
		body["artifact_sha256"] != testUnattestedSHA {
		t.Fatalf("challenge body = %v", body)
	}
	if message, _ := body["error"].(string); !strings.Contains(message, "attestations") {
		t.Fatalf("challenge message = %q", message)
	}
	env.back.mu.Lock()
	if len(env.back.installedArchive) != 0 {
		env.back.mu.Unlock()
		t.Fatal("challenge installed bytes")
	}
	env.back.installErr = nil
	env.back.mu.Unlock()

	code, body = rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps",
		strings.NewReader("archive"), "application/gzip", map[string]string{
			"X-Capsulad-CSRF":            csrf,
			provenanceConfirmationHeader: testUnattestedSHA,
		})
	if code != http.StatusOK {
		t.Fatalf("confirmed retry = %d %v, want 200", code, body)
	}
	env.back.mu.Lock()
	defer env.back.mu.Unlock()
	if env.back.installConfirmedSHA != testUnattestedSHA {
		t.Fatalf("daemon confirmation = %q, want the challenged digest", env.back.installConfirmedSHA)
	}
}

func TestAppInstallOrdinaryConflictHasNoProvenanceCode(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	csrf := csrfToken(t, c, env.ts.URL)
	env.back.mu.Lock()
	env.back.installErr = status.Error(codes.FailedPrecondition, "app is running")
	env.back.mu.Unlock()

	code, body := rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps",
		strings.NewReader("archive"), "application/gzip", map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusConflict {
		t.Fatalf("status = %d %v, want 409", code, body)
	}
	if _, present := body["code"]; present {
		t.Fatalf("ordinary conflict carried a provenance code: %v", body)
	}
}

func TestAppURLInstallRetriesWithConfirmedDigest(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	csrf := csrfToken(t, c, env.ts.URL)

	archive := []byte("\x1f\x8b\x08\x00url-provenance")
	fetches := 0
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches++
		_, _ = w.Write(archive)
	}))
	defer origin.Close()
	env.back.mu.Lock()
	env.back.installErr = provenanceChallenge(t, "URL Player", testUnattestedSHA)
	env.back.mu.Unlock()

	target := origin.URL + "/player.tar.gz"
	code, body, _ := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/apps/url",
		map[string]string{"url": target}, map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusConflict || body["code"] != provenanceConfirmationCode {
		t.Fatalf("challenge = %d %v", code, body)
	}
	if fetches != 1 {
		t.Fatalf("first attempt fetched %d times", fetches)
	}
	env.back.mu.Lock()
	env.back.installErr = nil
	env.back.mu.Unlock()

	code, body, _ = doJSON(t, c, http.MethodPost, env.ts.URL+"/api/apps/url",
		map[string]string{"url": target, "confirmed_unattested_sha256": testUnattestedSHA},
		map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusOK {
		t.Fatalf("confirmed retry = %d %v", code, body)
	}
	env.back.mu.Lock()
	defer env.back.mu.Unlock()
	if env.back.installConfirmedSHA != testUnattestedSHA {
		t.Fatalf("daemon confirmation = %q", env.back.installConfirmedSHA)
	}
}

func TestAppCatalogInstallPassesConfirmedDigest(t *testing.T) {
	env := newTestEnv(t)
	env.srv.Platform = "CAPSULA_MINI_ROCKCHIP_STOCK"
	archive := "official provenance bytes"
	sum := sha256.Sum256([]byte(archive))
	manifest := fmt.Sprintf(`{"schema":1,"version":"1","core":"0.0.1","firmwares":{"rockchip-stock":{"apps":[{"id":"org.capsulad.airplay","version":"1.1.0","path":"airplay.tar.gz","size":%d,"sha256":"%x"}]}}}`, len(archive), sum)
	env.srv.catalogClient = firstparty.NewClientWithTransport(catalogTransport(func(r *http.Request) (*http.Response, error) {
		body := archive
		if strings.HasSuffix(r.URL.Path, "/apps.json") {
			body = manifest
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
	}))
	env.back.mu.Lock()
	env.back.installErr = nil
	env.back.mu.Unlock()
	var confirmed string
	called := false
	env.srv.InstallOfficial = func(_ context.Context, r io.Reader, id, version, digest string) (*frameworkv1.InstallApplicationResult, error) {
		if _, err := io.ReadAll(r); err != nil {
			t.Errorf("read official package: %v", err)
		}
		called, confirmed = true, digest
		return &frameworkv1.InstallApplicationResult{}, nil
	}
	c := env.client(t)
	loginSession(t, env, c)
	csrf := csrfToken(t, c, env.ts.URL)
	body := fmt.Sprintf(`{"id":"org.capsulad.airplay","version":"1.1.0","token":"%x","confirmed_unattested_sha256":%q}`,
		sum, testUnattestedSHA)
	code, result := rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps/catalog",
		strings.NewReader(body), "application/json", map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusOK || !called {
		t.Fatalf("catalog install = %d %v, called=%v", code, result, called)
	}
	if confirmed != testUnattestedSHA {
		t.Fatalf("InstallOfficial confirmation = %q", confirmed)
	}
}

func TestMCPInstallAppReturnsChallengeAndAcceptsDigest(t *testing.T) {
	env := newTestEnv(t)
	key := operatorKey(t, env, "ops")
	session := mcpInitialize(t, env, key)
	archive := []byte("mcp unattested package")

	env.back.mu.Lock()
	env.back.installErr = provenanceChallenge(t, "MCP Player", testUnattestedSHA)
	env.back.mu.Unlock()

	isErr, result := callTool(t, env, key, session, "install_app", map[string]any{
		"content_base64": base64.StdEncoding.EncodeToString(archive),
	})
	if !isErr {
		t.Fatalf("challenge was not a failed tool call: %v", result)
	}
	challenge := resultJSON(t, result)
	if challenge["code"] != provenanceConfirmationCode || challenge["confirmation_required"] != true || challenge["app_name"] != "MCP Player" ||
		challenge["artifact_sha256"] != testUnattestedSHA || challenge["retry_argument"] != "confirmed_unattested_sha256" {
		t.Fatalf("challenge = %v", challenge)
	}
	env.back.mu.Lock()
	if len(env.back.installedArchive) != 0 {
		env.back.mu.Unlock()
		t.Fatal("challenge installed bytes")
	}
	env.back.installErr = nil
	env.back.mu.Unlock()

	isErr, result = callTool(t, env, key, session, "install_app", map[string]any{
		"content_base64":              base64.StdEncoding.EncodeToString(archive),
		"confirmed_unattested_sha256": testUnattestedSHA,
	})
	if isErr {
		t.Fatalf("confirmed install_app failed: %v", result)
	}
	env.back.mu.Lock()
	defer env.back.mu.Unlock()
	if env.back.installConfirmedSHA != testUnattestedSHA {
		t.Fatalf("daemon confirmation = %q", env.back.installConfirmedSHA)
	}
}

func TestMCPStagedAppUploadAcceptsDigest(t *testing.T) {
	env := newTestEnv(t)
	key := operatorKey(t, env, "ops")
	session := mcpInitialize(t, env, key)
	archive := []byte("staged unattested package")

	isErr, result := callTool(t, env, key, session, "begin_upload", map[string]any{
		"kind": "app", "filename": "staged.tar.gz", "confirmed_unattested_sha256": testUnattestedSHA,
	})
	if isErr {
		t.Fatalf("begin_upload failed: %v", result)
	}
	uploadID := resultJSON(t, result)["upload_id"].(string)
	for _, part := range [][]byte{archive[:7], archive[7:]} {
		if isErr, result = callTool(t, env, key, session, "upload_chunk", map[string]any{
			"upload_id": uploadID, "content_base64": base64.StdEncoding.EncodeToString(part),
		}); isErr {
			t.Fatalf("upload_chunk failed: %v", result)
		}
	}
	if isErr, result = callTool(t, env, key, session, "complete_upload", map[string]any{
		"upload_id": uploadID,
	}); isErr {
		t.Fatalf("complete_upload failed: %v", result)
	}
	env.back.mu.Lock()
	defer env.back.mu.Unlock()
	if !bytes.Equal(env.back.installedArchive, archive) || env.back.installConfirmedSHA != testUnattestedSHA {
		t.Fatalf("staged upload bytes=%q confirmation=%q", env.back.installedArchive, env.back.installConfirmedSHA)
	}
}
