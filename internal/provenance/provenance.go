// Package provenance verifies optional GitHub Artifact Attestations evidence
// for native app binaries.
//
// The daemon computes the status; a manifest cannot declare itself verified.
// Verification uses an offline Sigstore trusted root and checks the shipped
// executable digest, DSSE signature, certificate chain, transparency-log
// inclusion/timestamp and the expected GitHub repository/workflow identity.
// Verified origin attests build integrity under that trust policy; it is not a
// statement that the source or runtime behavior is safe.
//
// The Sigstore verifier is a build option: it is linked only with
// -tags provenance (make PROVENANCE=1). Without it the package still reports
// runtime support, absent evidence and the executable digest, and reports
// declared evidence as PROVENANCE_UNVERIFIED with a detail naming the build.
package provenance

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"capsulad/internal/manifest"
)

type Status string

const (
	StatusNotProvided Status = "PROVENANCE_NOT_PROVIDED"
	StatusVerified    Status = "PROVENANCE_VERIFIED"
	StatusFailed      Status = "PROVENANCE_VERIFICATION_FAILED"
	StatusUnverified  Status = "PROVENANCE_UNVERIFIED"
	StatusUnsupported Status = "PROVENANCE_UNSUPPORTED_RUNTIME"
)

// NoVerifierDetail is the detail reported for declared evidence by a build
// without the Sigstore verifier.
const NoVerifierDetail = "this capsulad build has no Sigstore verifier (built without the provenance tag); evidence cannot be evaluated"

// VerifierAvailable reports whether this build links the Sigstore verifier.
func VerifierAvailable() bool { return verifierAvailable }

type Result struct {
	AppID              string
	Status             Status
	Detail             string
	SubjectSHA256      string
	Repository         string
	RepositoryID       string
	Workflow           string
	CommitSHA          string
	VerifiedAt         time.Time
	TrustedRootCurrent bool
}

// Config controls the trust policy.
type Config struct {
	// TrustedRootPath is an offline Sigstore trusted_root.json. Verification
	// never depends on GitHub reachability at app startup.
	TrustedRootPath string
	// MaxRootAge flags a stale root in diagnostics; it does not block
	// verification because trust-root update policy is an operator decision.
	MaxRootAge time.Duration
}

// Verify checks one installed native package. It reads the executable once,
// streaming it through SHA-256 rather than loading it into memory.
func Verify(appID, appDir string, m *manifest.Manifest, cfg Config) Result {
	res := Result{AppID: appID, VerifiedAt: time.Now().UTC()}
	if m.Entrypoint.Runtime != manifest.RuntimeNative {
		res.Status = StatusUnsupported
		res.Detail = "provenance verification applies to native binaries only; script packages report unsupported"
		return res
	}
	if m.GitHubAttestation == nil {
		res.Status = StatusNotProvided
		res.Detail = "no GitHub attestation evidence packaged"
		return res
	}
	decl := m.GitHubAttestation
	subjectPath, err := safeJoin(appDir, decl.Subject)
	if err != nil {
		res.Status = StatusFailed
		res.Detail = "attestation subject: " + err.Error()
		return res
	}
	digest, err := hashFile(subjectPath)
	if err != nil {
		res.Status = StatusFailed
		res.Detail = "read executable: " + err.Error()
		return res
	}
	res.SubjectSHA256 = hex.EncodeToString(digest)

	if !verifierAvailable {
		res.Status = StatusUnverified
		res.Detail = NoVerifierDetail
		return res
	}
	if cfg.TrustedRootPath == "" {
		res.Status = StatusUnverified
		res.Detail = "no Sigstore trusted root configured; evidence cannot be evaluated"
		return res
	}
	bundlePath, err := safeJoin(appDir, decl.Bundle)
	if err != nil {
		res.Status = StatusFailed
		res.Detail = "attestation bundle: " + err.Error()
		return res
	}
	out, err := verifyBundle(bundlePath, cfg.TrustedRootPath, decl.Repository, decl.Workflow, "sha256", digest)
	if err != nil {
		res.Status = StatusFailed
		res.Detail = err.Error()
		return res
	}
	res.Status = StatusVerified
	res.Repository = out.Repository
	res.Workflow = out.Workflow
	res.CommitSHA = out.CommitSHA
	res.Detail = "verified executable digest, DSSE signature, certificate chain, transparency log and GitHub workflow identity; " +
		"verified origin is not a safety guarantee"
	if exp, ok := rootExpiry(cfg.TrustedRootPath); ok {
		res.TrustedRootCurrent = time.Since(exp) < 0
	}
	return res
}

type verifyOutcome struct {
	Repository string
	Workflow   string
	CommitSHA  string
	SAN        string
	Issuer     string
}

// hashFile streams path through SHA-256. A native executable can be tens of
// MiB; reading it whole would put that much transient garbage on a 240 MB
// device for a display-only status.
func hashFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, fmt.Errorf("hash %s: %w", filepath.Base(path), err)
	}
	return h.Sum(nil), nil
}

func safeJoin(root, rel string) (string, error) {
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) || clean == "." || strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("path %q escapes the package", rel)
	}
	full := filepath.Join(root, clean)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(absFull, absRoot+string(filepath.Separator)) && absFull != absRoot {
		return "", fmt.Errorf("path %q escapes the package", rel)
	}
	return absFull, nil
}

func rootExpiry(path string) (time.Time, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}, false
	}
	return st.ModTime().Add(30 * 24 * time.Hour), true
}
