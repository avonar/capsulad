package provenance

import (
	"os"
	"path/filepath"
	"testing"

	"capsulad/internal/manifest"
)

func TestStatusesWithoutEvidence(t *testing.T) {
	dir := t.TempDir()
	m := &manifest.Manifest{ID: "org.example.app", Entrypoint: manifest.Entrypoint{Runtime: manifest.RuntimeNative}}
	res := Verify(m.ID, dir, m, Config{})
	if res.Status != StatusNotProvided {
		t.Fatalf("status = %s, want NOT_PROVIDED", res.Status)
	}
	m.Entrypoint.Runtime = manifest.RuntimeQuickJS
	res = Verify(m.ID, dir, m, Config{})
	if res.Status != StatusUnsupported {
		t.Fatalf("status = %s, want UNSUPPORTED_RUNTIME", res.Status)
	}
	// Declared evidence with a missing subject fails loudly and is not marked verified.
	m.Entrypoint.Runtime = manifest.RuntimeNative
	subject := filepath.Join(dir, "bin")
	if err := os.MkdirAll(subject, 0o755); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(subject, "app")
	if err := os.WriteFile(binaryPath, []byte("not the attested binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.GitHubAttestation = &manifest.GitHubAttestation{
		Subject: "bin/app", Bundle: "missing.jsonl", Repository: "example/repo",
	}
	res = Verify(m.ID, dir, m, Config{TrustedRootPath: filepath.Join("testdata", "trusted-root-public-good.json")})
	want := StatusFailed
	if !VerifierAvailable() {
		want = StatusUnverified
	}
	if res.Status != want {
		t.Fatalf("status = %s, want %s (%s)", res.Status, want, res.Detail)
	}
	if res.SubjectSHA256 == "" {
		t.Fatal("subject digest was not computed")
	}
}
