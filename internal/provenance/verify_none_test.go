//go:build !provenance

package provenance

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"capsulad/internal/manifest"
)

// A build without the verifier must never call declared evidence verified,
// even with a trusted root configured and a genuine bundle packaged. It still
// reports the executable digest, and the other statuses are unchanged.
func TestBuildWithoutVerifierReportsUnverified(t *testing.T) {
	if VerifierAvailable() {
		t.Fatal("default build reports a Sigstore verifier")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe := []byte("native executable bytes")
	if err := os.WriteFile(filepath.Join(dir, "bin", "app"), exe, 0o755); err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile(filepath.Join("testdata", "bundle-provenance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "attestation.jsonl"), bundle, 0o644); err != nil {
		t.Fatal(err)
	}
	m := &manifest.Manifest{
		ID:         "org.example.app",
		Entrypoint: manifest.Entrypoint{Runtime: manifest.RuntimeNative},
		GitHubAttestation: &manifest.GitHubAttestation{
			Subject: "bin/app", Bundle: "attestation.jsonl", Repository: "sigstore/sigstore-js",
		},
	}
	for _, root := range []string{"", filepath.Join("testdata", "trusted-root-public-good.json")} {
		res := Verify(m.ID, dir, m, Config{TrustedRootPath: root})
		if res.Status != StatusUnverified {
			t.Fatalf("root %q: status = %s, want UNVERIFIED (%s)", root, res.Status, res.Detail)
		}
		if res.Detail != NoVerifierDetail {
			t.Fatalf("root %q: detail = %q, want the no-verifier detail", root, res.Detail)
		}
		sum := sha256.Sum256(exe)
		if res.SubjectSHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("root %q: subject digest = %q", root, res.SubjectSHA256)
		}
		if res.Repository != "" || res.Workflow != "" || res.CommitSHA != "" || res.TrustedRootCurrent {
			t.Fatalf("root %q: unverified result carries verified identity: %+v", root, res)
		}
	}
	// A subject escaping the package still fails rather than being hashed.
	m.GitHubAttestation.Subject = "../outside"
	if res := Verify(m.ID, dir, m, Config{}); res.Status != StatusFailed {
		t.Fatalf("escaping subject: status = %s, want VERIFICATION_FAILED", res.Status)
	}
}
