//go:build provenance

package provenance

import (
	"encoding/hex"
	"path/filepath"
	"testing"
)

func TestGenuineSigstoreFixtureVerifies(t *testing.T) {
	bundlePath := filepath.Join("testdata", "bundle-provenance.json")
	rootPath := filepath.Join("testdata", "trusted-root-public-good.json")
	digest, err := hex.DecodeString("76176ffa33808b54602c7c35de5c6e9a4deb96066dba6533f50ac234f4f1f4c6b3527515dc17c06fbe2860030f410eee69ea20079bd3a2c6f3dcf3b329b10751")
	if err != nil {
		t.Fatal(err)
	}
	out, err := verifyBundle(bundlePath, rootPath, "sigstore/sigstore-js", ".github/workflows/release.yml", "sha512", digest)
	if err != nil {
		t.Fatalf("genuine bundle failed verification: %v", err)
	}
	if out.Repository != "sigstore/sigstore-js" {
		t.Fatalf("repository = %q", out.Repository)
	}
	if out.Workflow != ".github/workflows/release.yml" {
		t.Fatalf("workflow = %q", out.Workflow)
	}
	if out.CommitSHA == "" {
		t.Fatal("commit SHA was not extracted from the SLSA predicate")
	}
	// Wrong repository identity must fail.
	if _, err := verifyBundle(bundlePath, rootPath, "attacker/repo", "", "sha512", digest); err == nil {
		t.Fatal("bundle verified for a mismatched repository")
	}
	// Wrong digest must fail.
	bad := append([]byte(nil), digest...)
	bad[0] ^= 0xff
	if _, err := verifyBundle(bundlePath, rootPath, "sigstore/sigstore-js", "", "sha512", bad); err == nil {
		t.Fatal("bundle verified for a mismatched artifact digest")
	}
}
