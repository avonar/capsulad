package release

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/BurntSushi/toml"
)

// maxManifestBytes bounds the root manifest read from one package archive.
const maxManifestBytes = 8 << 20

// packageManifest is the subset of a package's root manifest.toml the staged
// sidecar needs. Other fields are ignored.
type packageManifest struct {
	ID          string `toml:"id"`
	Name        string `toml:"name"`
	Description string `toml:"description"`
}

// ReadPackageMeta extracts the display name and description from the root
// manifest.toml of an app archive. wantID is the ID derived from the archive
// name; a manifest that disagrees is a packaging error.
func ReadPackageMeta(name, wantID string) (AppMeta, error) {
	f, err := os.Open(name)
	if err != nil {
		return AppMeta{}, err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return AppMeta{}, fmt.Errorf("not a gzip archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var raw []byte
	found := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return AppMeta{}, err
		}
		if path.Clean(hdr.Name) != "manifest.toml" {
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return AppMeta{}, fmt.Errorf("manifest.toml is not a regular file")
		}
		if hdr.Size < 0 || hdr.Size > maxManifestBytes {
			return AppMeta{}, fmt.Errorf("manifest.toml is %d bytes, over the %d byte cap", hdr.Size, maxManifestBytes)
		}
		raw, err = io.ReadAll(io.LimitReader(tr, maxManifestBytes+1))
		if err != nil {
			return AppMeta{}, fmt.Errorf("manifest.toml: %w", err)
		}
		if len(raw) > maxManifestBytes {
			return AppMeta{}, fmt.Errorf("manifest.toml is over the %d byte cap", maxManifestBytes)
		}
		found = true
		break
	}
	if !found {
		return AppMeta{}, fmt.Errorf("archive has no root manifest.toml")
	}

	var pm packageManifest
	if _, err := toml.Decode(string(raw), &pm); err != nil {
		return AppMeta{}, fmt.Errorf("manifest.toml: %w", err)
	}
	if pm.ID != wantID {
		return AppMeta{}, fmt.Errorf("manifest id %q does not match archive id %q", pm.ID, wantID)
	}
	if strings.TrimSpace(pm.Name) == "" {
		return AppMeta{}, fmt.Errorf("manifest has no name")
	}
	return AppMeta{
		Name:        strings.TrimSpace(pm.Name),
		Description: strings.TrimSpace(pm.Description),
	}, nil
}
