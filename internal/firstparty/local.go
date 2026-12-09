package firstparty

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// LocalClient serves the official app-channel contract from a development
// fixture directory: apps.json, an optional apps-meta.json and the package
// archives they name. It runs the same validation and digest checks as the
// GitHub client, so a fixture exercises the production catalog and install
// paths without a network or a second code path in the daemon.
type LocalClient struct{ root string }

// NewLocalClient returns a fixture client rooted at dir. Missing or malformed
// files surface from Apps, exactly as a broken channel would.
func NewLocalClient(dir string) *LocalClient { return &LocalClient{root: dir} }

// Apps validates the fixture manifest and returns the selected platform's
// offers with package-provided names.
func (c *LocalClient) Apps(ctx context.Context, platform, currentCore string) ([]AppOffer, error) {
	platform, err := releasePlatform(platform)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(c.root, "apps.json"))
	if err != nil {
		return nil, fmt.Errorf("catalog fixture: %w", err)
	}
	m, err := ParseApps(data)
	if err != nil {
		return nil, fmt.Errorf("catalog fixture: %w", err)
	}
	apps, err := compatibleApps(m, platform, currentCore)
	if err != nil {
		return nil, err
	}
	return buildAppOffers(apps, c.appsMeta())
}

// appsMeta treats the sidecar as advisory, matching the GitHub client.
func (c *LocalClient) appsMeta() map[string]AppMeta {
	data, err := os.ReadFile(filepath.Join(c.root, appsMetaName))
	if err != nil {
		return nil
	}
	m, err := ParseAppsMeta(data)
	if err != nil {
		return nil
	}
	return m.Apps
}

// Download reads one archive from the fixture root and requires the manifest's
// exact size and digest before reporting success.
func (c *LocalClient) Download(ctx context.Context, pinned PinnedFile, dst io.Writer) error {
	f, appChannel := pinned.file, pinned.appChannel
	max := int64(BundleLimit)
	if appChannel {
		max = AppLimit
	}
	if err := checkFile(f, max); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	archive, err := os.Open(filepath.Join(c.root, filepath.FromSlash(f.Path)))
	if err != nil {
		return fmt.Errorf("catalog fixture: %w", err)
	}
	defer archive.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(archive, f.Size+1))
	if err != nil {
		return err
	}
	if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("catalog fixture artifact size or sha256 mismatch")
	}
	return nil
}
