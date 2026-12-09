package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// AppsMetaFile is the optional sidecar that carries the display name and
// description extracted from each app package's root manifest.toml. It is
// separate from apps.json so shipped installers that do not know it keep
// working: they simply never request it.
const AppsMetaFile = "apps-meta.json"

// AppMeta is the package-provided presentation data for one app.
type AppMeta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// AppsMeta is the sidecar document, keyed by app ID. Entries are shared across
// platforms because first-party packages are built from the same source.
type AppsMeta struct {
	Schema int                `json:"schema"`
	Apps   map[string]AppMeta `json:"apps"`
}

var appMetaID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// LoadAppsMeta parses and validates a sidecar document.
func LoadAppsMeta(data []byte) (*AppsMeta, error) {
	var m AppsMeta
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("app metadata: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("app metadata: trailing JSON after the document")
		}
		return nil, fmt.Errorf("app metadata: trailing data: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// LoadAppsMetaFile reads a sidecar from disk.
func LoadAppsMetaFile(name string) (*AppsMeta, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	m, err := LoadAppsMeta(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return m, nil
}

// Validate checks the sidecar before it reaches the selection screen.
func (m *AppsMeta) Validate() error {
	if m.Schema != Schema {
		return fmt.Errorf("app metadata: unsupported schema %d (want %d)", m.Schema, Schema)
	}
	for id, meta := range m.Apps {
		if !appMetaID.MatchString(id) {
			return fmt.Errorf("app metadata: invalid app ID %q", id)
		}
		if strings.TrimSpace(meta.Name) == "" {
			return fmt.Errorf("app metadata: app %q has no name", id)
		}
	}
	return nil
}

// Lookup returns one app's package-provided presentation data.
func (m *AppsMeta) Lookup(id string) (AppMeta, bool) {
	if m == nil {
		return AppMeta{}, false
	}
	a, ok := m.Apps[id]
	return a, ok
}

// Merge copies entries over the receiver, preserving unrelated apps.
func (m *AppsMeta) Merge(entries map[string]AppMeta) {
	if m.Apps == nil {
		m.Apps = map[string]AppMeta{}
	}
	for id, meta := range entries {
		m.Apps[id] = meta
	}
}

// MergeAppsMetaFile updates OUT/apps-meta.json without dropping apps staged for
// another platform or build.
func MergeAppsMetaFile(name string, entries map[string]AppMeta) error {
	if len(entries) == 0 {
		return nil
	}
	m := &AppsMeta{Schema: Schema, Apps: map[string]AppMeta{}}
	if data, err := os.ReadFile(name); err == nil {
		loaded, err := LoadAppsMeta(data)
		if err != nil {
			return fmt.Errorf("existing %s is invalid: %w", name, err)
		}
		m = loaded
	} else if !os.IsNotExist(err) {
		return err
	}
	m.Schema = Schema
	m.Merge(entries)
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomic(name, data, 0o644)
}
