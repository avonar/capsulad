// Package provenance talks to the operator-configured build-provenance
// verifier. The daemon never trusts a verifier origin it was not given: an
// empty origin disables verification entirely, and the origin must be HTTPS
// (loopback HTTP is accepted for local test verifiers).
//
// The verifier compares a client-supplied SHA-256 against independently
// published Sigstore/GitHub attestations. This client submits digests and, for
// third-party declarations, the evidence bundle; it never uploads package or
// binary bytes.
package provenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Request kinds accepted by POST /api/v1/verify.
const (
	KindFirstPartyApp     = "first_party_app"
	KindFirstPartyCore    = "first_party_core"
	KindGitHubAttestation = "github_attestation"
)

// Result statuses returned by the verifier.
const (
	StatusVerified           = "verified"
	StatusNotFound           = "not_found"
	StatusVerificationFailed = "verification_failed"
	StatusUnavailable        = "unavailable"
)

const (
	// VerifyPath is the single verification endpoint.
	VerifyPath = "/api/v1/verify"
	// DeploymentPath is the health/metadata endpoint.
	DeploymentPath = "/api/v1/deployment"

	// MaxResponseBytes bounds one verifier response. Outcomes are small JSON.
	MaxResponseBytes = 256 << 10
	// MaxRequestBodyBytes matches the deployed verifier's admitted JSON body
	// size. The encoded request is checked before it leaves the device.
	MaxRequestBodyBytes = 1 << 20
	// MaxBundleBytes bounds the raw attestation bundle read from an installed
	// package. A Sigstore bundle is tens of kilobytes; the lower raw cap leaves
	// headroom for JSON string escaping under MaxRequestBodyBytes.
	MaxBundleBytes = 768 << 10
)

// ErrInvalidRequest marks a locally rejected request shape, as opposed to an
// unavailable verifier. A declared third-party declaration that fails these
// checks is malformed evidence, not an outage.
var ErrInvalidRequest = errors.New("invalid provenance request")

// Request is the verifier request body. Repository, Workflow and Bundle are
// only sent for github_attestation; first-party kinds carry the digest alone.
type Request struct {
	Kind       string `json:"kind"`
	SHA256     string `json:"sha256"`
	Repository string `json:"repository,omitempty"`
	Workflow   string `json:"workflow,omitempty"`
	Bundle     string `json:"bundle,omitempty"`
}

// Result is the verifier outcome. SHA256 is the digest the verifier evaluated
// and is checked against the request.
type Result struct {
	Status             string `json:"status"`
	SHA256             string `json:"sha256"`
	Detail             string `json:"detail"`
	Repository         string `json:"repository,omitempty"`
	RepositoryID       string `json:"repository_id,omitempty"`
	Workflow           string `json:"workflow,omitempty"`
	WorkflowRef        string `json:"workflow_ref,omitempty"`
	CommitSHA          string `json:"commit_sha,omitempty"`
	VerifiedAtUnixMS   int64  `json:"verified_at_unix_ms,omitempty"`
	TrustedRootCurrent *bool  `json:"trusted_root_current,omitempty"`
}

var (
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// GitHub owner names cannot lead or trail with a hyphen; repository names
	// allow dots, hyphens and underscores. The verifier is authoritative, but
	// an obviously malformed declaration must fail before any request.
	repositoryName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?/[A-Za-z0-9_.-]{1,100}$`)
	// A workflow declaration is the exact path the verifier matches, with an
	// optional pinned ref: .github/workflows/<name>.yml[@refs/(heads|tags)/...].
	workflowDeclaration = regexp.MustCompile(`^\.github/workflows/[^\s/@]+\.ya?ml(@refs/(heads|tags)/[^\s@]+)?$`)
	commitSHAPattern    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	digitsPattern       = regexp.MustCompile(`^[0-9]+$`)
)

// Client is an origin-bound verifier client.
type Client struct {
	base   string
	scheme string
	host   string
	http   *http.Client
}

// NewClient validates an operator-supplied verifier origin. An empty origin is
// rejected; callers treat that as "verification disabled" before calling.
// Only HTTPS is accepted, except for loopback hosts so a local verifier can be
// used in tests and offline setups.
func NewClient(origin string) (*Client, error) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return nil, errors.New("provenance verifier origin is empty")
	}
	u, err := url.Parse(origin)
	if err != nil {
		return nil, fmt.Errorf("provenance verifier origin: %w", err)
	}
	if u.User != nil {
		return nil, errors.New("provenance verifier origin must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("provenance verifier origin must not contain a query or fragment")
	}
	if u.Host == "" {
		return nil, errors.New("provenance verifier origin needs a host")
	}
	loopback := isLoopbackHost(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, errors.New("provenance verifier origin must use https (http is accepted only for loopback)")
	}
	base := strings.TrimRight(origin, "/")
	c := &Client{base: base, scheme: u.Scheme, host: u.Host}
	c.http = &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("provenance verifier redirected too many times")
			}
			if req.URL.Scheme != c.scheme || req.URL.Host != c.host {
				return errors.New("provenance verifier redirected off its configured origin")
			}
			return nil
		},
	}
	return c, nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Verify posts req and returns the parsed outcome. A nil error with
// StatusUnavailable means the upstream verifier could not answer (HTTP 5xx);
// transport failures and malformed responses are returned as errors so the
// caller can report unavailability without calling it a verification failure.
func (c *Client) Verify(ctx context.Context, req Request) (Result, error) {
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Result{}, fmt.Errorf("encode verifier request: %w", err)
	}
	if len(body) > MaxRequestBodyBytes {
		return Result{}, fmt.Errorf("%w: encoded request exceeds the %d-byte verifier limit", ErrInvalidRequest, MaxRequestBodyBytes)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+VerifyPath, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return Result{}, fmt.Errorf("provenance verifier: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return Result{}, fmt.Errorf("provenance verifier response: %w", err)
	}
	if len(data) > MaxResponseBytes {
		return Result{}, errors.New("provenance verifier response exceeds limit")
	}
	if resp.StatusCode >= 500 {
		return Result{Status: StatusUnavailable, SHA256: req.SHA256,
			Detail: fmt.Sprintf("verifier returned HTTP %s", resp.Status)}, nil
	}
	if resp.StatusCode == http.StatusBadRequest {
		// The verifier documents a JSON invalid_request outcome for a
		// declaration it rejects. Only a third-party declaration can be at
		// fault; a first-party 400 means the daemon/verifier contract drifted
		// and stays an availability problem. Anything else is not this shape.
		if req.Kind == KindGitHubAttestation {
			if detail, ok := invalidRequestOutcome(data); ok {
				return Result{}, fmt.Errorf("%w: %s", ErrInvalidRequest, detail)
			}
		}
		return Result{}, fmt.Errorf("provenance verifier rejected the request: HTTP %s", resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("provenance verifier returned HTTP %s", resp.Status)
	}
	out, err := decodeResult(data, req.SHA256)
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

func validateRequest(req Request) error {
	switch req.Kind {
	case KindFirstPartyApp, KindFirstPartyCore, KindGitHubAttestation:
	default:
		return fmt.Errorf("%w: unsupported kind %q", ErrInvalidRequest, req.Kind)
	}
	if !sha256Pattern.MatchString(req.SHA256) {
		return fmt.Errorf("%w: subject sha256 must be 64 lowercase hexadecimal characters", ErrInvalidRequest)
	}
	if req.Kind == KindGitHubAttestation {
		if !repositoryName.MatchString(req.Repository) {
			return fmt.Errorf("%w: repository must be owner/repo", ErrInvalidRequest)
		}
		if req.Bundle == "" {
			return fmt.Errorf("%w: github attestation requires the evidence bundle", ErrInvalidRequest)
		}
		if len(req.Bundle) > MaxBundleBytes {
			return fmt.Errorf("%w: attestation bundle exceeds the size limit", ErrInvalidRequest)
		}
		if req.Workflow != "" && !workflowDeclaration.MatchString(req.Workflow) {
			return fmt.Errorf("%w: workflow must be .github/workflows/<name>.yml with an optional @refs/... pin", ErrInvalidRequest)
		}
		return nil
	}
	if req.Repository != "" || req.Workflow != "" || req.Bundle != "" {
		return fmt.Errorf("%w: first-party verification accepts only the subject digest", ErrInvalidRequest)
	}
	return nil
}

// invalidRequestOutcome recognizes the documented HTTP 400 body. A malformed
// or unrelated body is not treated as a declaration error.
func invalidRequestOutcome(data []byte) (string, bool) {
	var body struct {
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(data, &body); err != nil || body.Status != "invalid_request" {
		return "", false
	}
	return body.Detail, true
}

// decodeResult enforces the verifier response contract. A mismatched digest or
// unknown status is an error, never a silent pass.
func decodeResult(data []byte, wantSHA string) (Result, error) {
	var out Result
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&out); err != nil {
		return Result{}, fmt.Errorf("decode verifier response: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Result{}, errors.New("verifier response has trailing data")
	}
	switch out.Status {
	case StatusVerified, StatusNotFound, StatusVerificationFailed, StatusUnavailable:
	default:
		return Result{}, fmt.Errorf("verifier returned unknown status %q", out.Status)
	}
	if out.SHA256 == "" {
		return Result{}, errors.New("verifier response omitted the evaluated sha256")
	}
	if !strings.EqualFold(out.SHA256, wantSHA) {
		return Result{}, errors.New("verifier evaluated a different digest")
	}
	out.SHA256 = wantSHA
	if out.Status == StatusVerified {
		// A verified outcome must name the signed repository, workflow path,
		// workflow ref and commit. Missing required metadata is a malformed
		// remote answer, never evidence against the artifact.
		if out.Repository == "" {
			return Result{}, errors.New("verified outcome omitted the repository")
		}
		if out.Workflow == "" {
			return Result{}, errors.New("verified outcome omitted the workflow path")
		}
		if out.WorkflowRef == "" {
			return Result{}, errors.New("verified outcome omitted the workflow ref")
		}
		if !commitSHAPattern.MatchString(out.CommitSHA) {
			return Result{}, errors.New("verified outcome has no valid commit sha")
		}
		if out.RepositoryID == "" || !digitsPattern.MatchString(out.RepositoryID) {
			return Result{}, errors.New("verified outcome has no valid repository id")
		}
		if out.VerifiedAtUnixMS <= 0 {
			return Result{}, errors.New("verified outcome has no verification timestamp")
		}
		if out.TrustedRootCurrent == nil || !*out.TrustedRootCurrent {
			return Result{}, errors.New("verified outcome did not use a current trusted root")
		}
	}
	return out, nil
}

// Fingerprint returns a stable non-secret identifier for the configured
// origin. Durable receipts use it to avoid showing verified evidence after the
// operator points the device at a different (or disabled) verifier.
func (c *Client) Fingerprint() string {
	if c == nil {
		return ""
	}
	h := sha256.Sum256([]byte(c.base))
	return hex.EncodeToString(h[:])
}
