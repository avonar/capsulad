// Package firstparty reads the official, independently published core and app
// channels. A channel manifest is trusted only as far as the GitHub account
// publishing it; hashes pin its artifacts, not the publisher's identity.
package firstparty

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	coreBase      = "https://github.com/m4l3vich/capsulad/releases/latest/download/"
	appsBase      = "https://github.com/m4l3vich/capsulad/releases/download/apps/"
	manifestLimit = 4 << 20
	BundleLimit   = 512 << 20
	AppLimit      = 256 << 20
)

// Official release identity. A verified first-party response must name this
// repository and the workflow that published the artifact kind.
const (
	Repository   = "m4l3vich/capsulad"
	RepositoryID = "1454367395"
	AppWorkflow  = ".github/workflows/release-apps.yml"
	CoreWorkflow = ".github/workflows/release-core.yml"
)

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type App struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}
type Platform struct {
	Label  string `json:"label"`
	Bundle File   `json:"bundle"`
	Apps   []App  `json:"apps"`
}
type CoreManifest struct {
	Schema    int                 `json:"schema"`
	Version   string              `json:"version"`
	Firmwares map[string]Platform `json:"firmwares"`
}
type AppPlatform struct {
	Label string `json:"label,omitempty"`
	Apps  []App  `json:"apps"`
}
type AppsManifest struct {
	Schema    int                    `json:"schema"`
	Version   string                 `json:"version"`
	Core      string                 `json:"core,omitempty"`
	Firmwares map[string]AppPlatform `json:"firmwares"`
}

func knownPlatform(s string) bool {
	switch s {
	case "rockchip-stock", "fat-capsula-stock", "amlogic-stock", "amlogic-alpine":
		return true
	}
	return false
}

// releasePlatform accepts both daemon platform identifiers and manifest slugs.
func releasePlatform(platform string) (string, error) {
	switch platform {
	case "CAPSULA_MINI_ROCKCHIP_STOCK":
		return "rockchip-stock", nil
	case "FAT_CAPSULA_STOCK":
		return "fat-capsula-stock", nil
	case "CAPSULA_MINI_AMLOGIC_STOCK":
		return "amlogic-stock", nil
	case "CAPSULA_MINI_AMLOGIC_ALPINE":
		return "amlogic-alpine", nil
	default:
		if knownPlatform(platform) {
			return platform, nil
		}
		return "", fmt.Errorf("%w: %s", ErrUnavailable, platform)
	}
}
func checkFile(f File, max int64) error {
	if f.Path == "" || strings.ContainsAny(f.Path, "\\%?#") || strings.HasPrefix(f.Path, "/") || path.Clean(f.Path) != f.Path || f.Path == "." || f.Path == ".." || strings.HasPrefix(f.Path, "../") {
		return fmt.Errorf("unsafe artifact path %q", f.Path)
	}
	if f.Size <= 0 || f.Size > max {
		return fmt.Errorf("invalid artifact size %d", f.Size)
	}
	if len(f.SHA256) != 64 {
		return fmt.Errorf("invalid sha256")
	}
	for _, c := range f.SHA256 {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return fmt.Errorf("invalid sha256")
		}
	}
	return nil
}
func checkApps(apps []App) error {
	seen := make(map[string]bool, len(apps))
	for _, a := range apps {
		if strings.TrimSpace(a.ID) == "" || strings.TrimSpace(a.Version) == "" || seen[a.ID] {
			return fmt.Errorf("invalid or duplicate app %q", a.ID)
		}
		seen[a.ID] = true
		if err := checkFile(File{a.Path, a.Size, a.SHA256}, AppLimit); err != nil {
			return fmt.Errorf("app %q: %w", a.ID, err)
		}
	}
	return nil
}
func decode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing manifest data")
	}
	return nil
}
func ParseCore(data []byte) (*CoreManifest, error) {
	var m CoreManifest
	if err := decode(data, &m); err != nil {
		return nil, err
	}
	if m.Schema != 1 || strings.TrimSpace(m.Version) == "" || len(m.Firmwares) == 0 {
		return nil, fmt.Errorf("invalid core manifest")
	}
	for name, p := range m.Firmwares {
		if !knownPlatform(name) {
			return nil, fmt.Errorf("unknown platform %q", name)
		}
		if err := checkFile(p.Bundle, BundleLimit); err != nil {
			return nil, fmt.Errorf("%s bundle: %w", name, err)
		}
		if err := checkApps(p.Apps); err != nil {
			return nil, err
		}
	}
	return &m, nil
}
func ParseApps(data []byte) (*AppsManifest, error) {
	var m AppsManifest
	if err := decode(data, &m); err != nil {
		return nil, err
	}
	if m.Schema != 1 || strings.TrimSpace(m.Version) == "" || len(m.Firmwares) == 0 {
		return nil, fmt.Errorf("invalid app manifest")
	}
	for name, p := range m.Firmwares {
		if !knownPlatform(name) {
			return nil, fmt.Errorf("unknown platform %q", name)
		}
		if err := checkApps(p.Apps); err != nil {
			return nil, err
		}
	}
	return &m, nil
}

// CompareVersions refuses non-semantic versions rather than treating an unknown
// local build as older than an official release. The leading v is optional.
func CompareVersions(a, b string) (int, error) {
	if !strings.HasPrefix(a, "v") {
		a = "v" + a
	}
	if !strings.HasPrefix(b, "v") {
		b = "v" + b
	}
	if !semver.IsValid(a) || !semver.IsValid(b) || semver.Canonical(a) != a || semver.Canonical(b) != b {
		return 0, fmt.Errorf("versions must be canonical semantic versions")
	}
	return semver.Compare(a, b), nil
}

// Client has no caller-controlled URL. Tests in this package may inject a
// transport; production requests and every redirect are constrained to GitHub.
type Client struct{ client *http.Client }

func NewClient() *Client { return NewClientWithTransport(nil) }

// NewClientWithTransport supplies a transport without changing the official URLs.
func NewClientWithTransport(transport http.RoundTripper) *Client {
	return &Client{client: &http.Client{Transport: transport, Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.Scheme != "https" || (req.URL.Host != "github.com" && req.URL.Host != "release-assets.githubusercontent.com") {
			return fmt.Errorf("untrusted release redirect")
		}
		return nil
	}}}
}
func (c *Client) get(ctx context.Context, base, name string, limit int64, dst io.Writer) (int64, error) {
	u, err := url.JoinPath(base, name)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("release server: HTTP %s", resp.Status)
	}
	if resp.ContentLength > limit {
		return 0, fmt.Errorf("release response exceeds limit")
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, fmt.Errorf("release response exceeds limit")
	}
	return n, nil
}
func (c *Client) coreManifest(ctx context.Context) (*CoreManifest, error) {
	var b bytes.Buffer
	if _, err := c.get(ctx, coreBase, "release.json", manifestLimit, &b); err != nil {
		return nil, err
	}
	return ParseCore(b.Bytes())
}
func (c *Client) appsManifest(ctx context.Context) (*AppsManifest, error) {
	var b bytes.Buffer
	if _, err := c.get(ctx, appsBase, "apps.json", manifestLimit, &b); err != nil {
		return nil, err
	}
	return ParseApps(b.Bytes())
}

// ErrUnavailable denotes an unsupported or absent firmware channel.
var ErrUnavailable = errors.New("first-party release unavailable for platform")

// ErrIncompatible denotes an app channel requiring a newer core.
var ErrIncompatible = errors.New("first-party app channel requires a newer core")

// PinnedFile is an opaque artifact selected from a validated manifest.
type PinnedFile struct {
	file       File
	appChannel bool
}

func (p PinnedFile) Size() int64 { return p.file.Size }

// SHA256 identifies the exact validated artifact without exposing its URL.
func (p PinnedFile) SHA256() string { return p.file.SHA256 }

type CoreOffer struct {
	Current   string
	Latest    string
	Available bool
	File      PinnedFile
}
type AppOffer struct {
	ID      string
	Version string
	File    PinnedFile
}

// Core never offers a downgrade or reinstallation. Unknown versions fail closed.
func (c *Client) Core(ctx context.Context, platform, current string) (CoreOffer, error) {
	platform, err := releasePlatform(platform)
	if err != nil {
		return CoreOffer{}, err
	}
	m, err := c.coreManifest(ctx)
	if err != nil {
		return CoreOffer{}, err
	}
	p, ok := m.Firmwares[platform]
	if !ok || !knownPlatform(platform) {
		return CoreOffer{}, fmt.Errorf("%w: %s", ErrUnavailable, platform)
	}
	cmp, err := CompareVersions(m.Version, current)
	if err != nil {
		return CoreOffer{}, err
	}
	offer := CoreOffer{Current: current, Latest: m.Version, Available: cmp > 0}
	if offer.Available {
		offer.File = PinnedFile{file: p.Bundle}
	}
	return offer, nil
}

// Apps checks the channel's minimum core version before exposing entries.
func (c *Client) Apps(ctx context.Context, platform, currentCore string) ([]AppOffer, error) {
	platform, err := releasePlatform(platform)
	if err != nil {
		return nil, err
	}
	m, err := c.appsManifest(ctx)
	if err != nil {
		return nil, err
	}
	p, ok := m.Firmwares[platform]
	if !ok || !knownPlatform(platform) {
		return nil, fmt.Errorf("%w: %s", ErrUnavailable, platform)
	}
	if m.Core == "" {
		return nil, fmt.Errorf("app channel has no minimum core version")
	}
	cmp, err := CompareVersions(currentCore, m.Core)
	if err != nil {
		return nil, err
	}
	if cmp < 0 {
		return nil, fmt.Errorf("%w: %s", ErrIncompatible, m.Core)
	}
	offers := make([]AppOffer, 0, len(p.Apps))
	for _, a := range p.Apps {
		if _, err := CompareVersions(a.Version, a.Version); err != nil {
			return nil, fmt.Errorf("app %s: %w", a.ID, err)
		}
		offers = append(offers, AppOffer{ID: a.ID, Version: a.Version, File: PinnedFile{file: File{a.Path, a.Size, a.SHA256}, appChannel: true}})
	}
	return offers, nil
}

// Download writes only bytes pinned by a validated manifest. The caller must
// discard dst on any error; no installation should begin until it succeeds.
func (c *Client) Download(ctx context.Context, pinned PinnedFile, dst io.Writer) error {
	f, appChannel := pinned.file, pinned.appChannel
	base, max := coreBase, int64(BundleLimit)
	if appChannel {
		base, max = appsBase, AppLimit
	}
	if err := checkFile(f, max); err != nil {
		return err
	}
	h := sha256.New()
	n, err := c.get(ctx, base, f.Path, f.Size, io.MultiWriter(dst, h))
	if err != nil {
		return err
	}
	if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("release artifact size or sha256 mismatch")
	}
	return nil
}
