// Package provenance talks to the operator-configured build-provenance
// verifier. The daemon never trusts a verifier origin it was not given: an
// empty origin disables verification entirely, and the origin must be HTTPS
// (loopback HTTP is accepted for local test verifiers).
//
// The verifier compares a client-supplied SHA-256 against independently
// published Sigstore/GitHub attestations. This client submits digests and, for
// third-party declarations, the evidence bundle; it never uploads package or
// binary bytes.
//
// Every non-5xx response is authenticated before its JSON is decoded: the
// verifier signs the exact UTF-8 body with ECDSA P-384/SHA-384 and the client
// trusts only the embedded production public key. Requests carry a fresh
// 32-byte nonce that the signed body must echo exactly, so a replayed or
// unsigned response is unavailable, never a verdict.
package provenance

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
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

	// SignatureHeader carries the unpadded base64url ASN.1 DER ECDSA P-384
	// signature of SHA-384 over the exact response body bytes.
	SignatureHeader = "X-Capsulad-Provenance-Signature"
	// NonceHeader carries the per-request 32-byte nonce, unpadded base64url.
	NonceHeader = "X-Capsulad-Provenance-Nonce"

	// ResponseSigningPolicy identifies the pinned response-signature scheme.
	// Durable receipts bind to it so a policy or key change cannot inherit old
	// verified evidence.
	ResponseSigningPolicy = "capsulad-provenance-response/ecdsa-p384-sha384/v1"

	nonceBytes = 32
	// nonceTextLength is the unpadded base64url length of nonceBytes.
	nonceTextLength = (nonceBytes*8 + 5) / 6
	// maxSignatureHeaderBytes bounds the base64url text before decoding. A
	// P-384 DER signature is ~104 bytes; this leaves ample headroom while
	// refusing oversized or attacker-controlled header values early.
	maxSignatureHeaderBytes = 1024
)

// responseSigningPublicKeyPEM is the sole production response-signing pin. The
// Node deployment smoke test reads this exact file from the checkout; it is
// not needed by the hosted signer itself.
//
//go:embed response-signing.pub.pem
var responseSigningPublicKeyPEM []byte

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
	Nonce              string `json:"nonce,omitempty"`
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
	base64URLText       = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// Client is an origin-bound verifier client.
type Client struct {
	base   string
	scheme string
	host   string
	http   *http.Client
	pub    *ecdsa.PublicKey
}

// NewClient validates an operator-supplied verifier origin. An empty origin is
// rejected; callers treat that as "verification disabled" before calling.
// Only HTTPS is accepted, except for loopback hosts so a local verifier can be
// used in tests and offline setups. Every response is authenticated with the
// embedded production pin; loopback is never a bypass.
func NewClient(origin string) (*Client, error) {
	key, err := loadPinnedResponseKey()
	if err != nil {
		return nil, err
	}
	return newClient(origin, key)
}

// NewClientWithResponseKeyForTest is an explicit in-process test seam. It
// trusts key instead of the embedded production pin. No daemon or CLI
// configuration path calls it, and loopback remains authenticated.
func NewClientWithResponseKeyForTest(origin string, key *ecdsa.PublicKey) (*Client, error) {
	if key == nil || key.Curve != elliptic.P384() {
		return nil, errors.New("provenance test response key must be ECDSA P-384")
	}
	return newClient(origin, key)
}

func newClient(origin string, key *ecdsa.PublicKey) (*Client, error) {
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
	c := &Client{base: base, scheme: u.Scheme, host: u.Host, pub: key}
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

var (
	pinnedKeyOnce sync.Once
	pinnedKey     *ecdsa.PublicKey
	pinnedKeyErr  error
)

func loadPinnedResponseKey() (*ecdsa.PublicKey, error) {
	pinnedKeyOnce.Do(func() {
		block, _ := pem.Decode(responseSigningPublicKeyPEM)
		if block == nil || block.Type != "PUBLIC KEY" {
			pinnedKeyErr = errors.New("provenance response-signing pin is not a public key")
			return
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			pinnedKeyErr = fmt.Errorf("provenance response-signing pin: %w", err)
			return
		}
		key, ok := parsed.(*ecdsa.PublicKey)
		if !ok || key.Curve != elliptic.P384() {
			pinnedKeyErr = errors.New("provenance response-signing pin must be ECDSA P-384")
			return
		}
		pinnedKey = key
	})
	return pinnedKey, pinnedKeyErr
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
	nonce, err := newRequestNonce()
	if err != nil {
		return Result{}, fmt.Errorf("provenance verifier nonce: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+VerifyPath, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set(NonceHeader, nonce)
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
	encodedSignature, err := responseSignatureHeader(resp.Header)
	if err != nil {
		return Result{}, err
	}
	if err := c.verifyResponseSignature(encodedSignature, data); err != nil {
		return Result{}, err
	}
	if resp.StatusCode == http.StatusBadRequest {
		// The verifier documents a JSON invalid_request outcome for a
		// declaration it rejects. Only a third-party declaration can be at
		// fault; a first-party 400 means the daemon/verifier contract drifted
		// and stays an availability problem. Anything else is not this shape.
		// The detail is only read after the signature authenticates the body.
		if req.Kind == KindGitHubAttestation {
			if detail, ok := invalidRequestOutcome(data, nonce); ok {
				return Result{}, fmt.Errorf("%w: %s", ErrInvalidRequest, detail)
			}
		}
		return Result{}, fmt.Errorf("provenance verifier rejected the request: HTTP %s", resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("provenance verifier returned HTTP %s", resp.Status)
	}
	out, err := decodeResult(data, req.SHA256, nonce)
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

// responseSignatureHeader returns the single signature header value. Repeated
// headers and comma-folded values are refused so an intermediary cannot smuggle
// a second signature past the verifier check.
func responseSignatureHeader(header http.Header) (string, error) {
	values := header.Values(SignatureHeader)
	if len(values) != 1 {
		return "", errors.New("provenance verifier response must carry one signature header")
	}
	value := values[0]
	if value == "" || len(value) > maxSignatureHeaderBytes || !base64URLText.MatchString(value) {
		return "", errors.New("provenance verifier signature header is malformed")
	}
	return value, nil
}

func (c *Client) verifyResponseSignature(encoded string, body []byte) error {
	if c == nil || c.pub == nil {
		return errors.New("provenance verifier response key is unavailable")
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(signature) == 0 {
		return errors.New("provenance verifier signature is malformed")
	}
	digest := sha512.Sum384(body)
	if !ecdsa.VerifyASN1(c.pub, digest[:], signature) {
		return errors.New("provenance verifier response signature does not verify")
	}
	return nil
}

func newRequestNonce() (string, error) {
	var raw [nonceBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func validResponseNonce(nonce string) bool {
	if len(nonce) != nonceTextLength || !base64URLText.MatchString(nonce) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(nonce)
	return err == nil && len(decoded) == nonceBytes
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

// invalidRequestOutcome recognizes the documented HTTP 400 body, but only when
// the signed body echoes this request's nonce. A malformed, replayed or
// unrelated body is not treated as a declaration error.
func invalidRequestOutcome(data []byte, wantNonce string) (string, bool) {
	var body struct {
		Status string `json:"status"`
		Detail string `json:"detail"`
		Nonce  string `json:"nonce"`
	}
	if err := json.Unmarshal(data, &body); err != nil || body.Status != "invalid_request" {
		return "", false
	}
	// Error detail is remote text. Use it only when the signed body proves it
	// answers this exact request, never a replayed or unsigned response.
	if wantNonce != "" && (body.Nonce == "" || !validResponseNonce(body.Nonce) || body.Nonce != wantNonce) {
		return "", false
	}
	return body.Detail, true
}

// decodeResult enforces the verifier response contract. A mismatched digest,
// unknown status, or replayed nonce is an error, never a silent pass.
func decodeResult(data []byte, wantSHA, wantNonce string) (Result, error) {
	var out Result
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&out); err != nil {
		return Result{}, fmt.Errorf("decode verifier response: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Result{}, errors.New("verifier response has trailing data")
	}
	if wantNonce != "" {
		if out.Nonce == "" {
			return Result{}, errors.New("verifier response omitted the request nonce")
		}
		if !validResponseNonce(out.Nonce) || out.Nonce != wantNonce {
			return Result{}, errors.New("verifier response nonce does not match the request")
		}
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

// SignerFingerprint returns a stable non-secret identifier for the response
// signing policy and public key this client trusts. Durable receipts bind to it
// so a receipt verified under an older signer is not restored as trusted.
func (c *Client) SignerFingerprint() string {
	if c == nil || c.pub == nil {
		return ""
	}
	der, err := x509.MarshalPKIXPublicKey(c.pub)
	if err != nil {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(ResponseSigningPolicy))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(der)
	return hex.EncodeToString(h.Sum(nil))
}
