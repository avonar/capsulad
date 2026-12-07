package provenance

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Receipt is the durable provenance observation for one installed package
// generation. Digest is the canonical artifact digest the observation binds
// to; a cold load rehashes the installed tree and refuses to display a receipt
// whose digest no longer matches. The record deliberately contains no host
// path, verifier origin, credential or other environment detail.
type Receipt struct {
	VerifierFingerprint  string          `json:"verifier_fingerprint,omitempty"`
	SignerFingerprint    string          `json:"signer_fingerprint,omitempty"`
	AppID                string          `json:"app_id"`
	Version              string          `json:"version"`
	Digest               string          `json:"artifact_sha256"`
	Status               InstallStatus   `json:"status"`
	Evidence             InstallEvidence `json:"evidence"`
	SubjectSHA256        string          `json:"subject_sha256,omitempty"`
	Detail               string          `json:"detail,omitempty"`
	VerifiedRepository   string          `json:"verified_repository,omitempty"`
	VerifiedRepositoryID string          `json:"verified_repository_id,omitempty"`
	VerifiedWorkflow     string          `json:"verified_workflow,omitempty"`
	VerifiedCommitSHA    string          `json:"verified_commit_sha,omitempty"`
	VerifiedAtUnixMS     int64           `json:"verified_at_unix_ms,omitempty"`
	TrustedRootCurrent   bool            `json:"trusted_root_current,omitempty"`
	CheckedAtUnixMS      int64           `json:"checked_at_unix_ms"`
}

// receiptID matches the application identifier grammar the registry accepts.
// It is also the on-disk file name, so no separator can escape the directory.
var receiptID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// ReceiptStore keeps one file per app under <data-dir>/security/provenance-installs/.
// The daemon, the CLI and the deployment tools are separate processes that may
// write different apps' receipts; a single shared document would let the last
// writer drop the others. Per-app atomic rename makes independent writers
// safe. Reads refresh from disk so a process never serves its own stale map.
type ReceiptStore struct {
	mu      sync.Mutex
	dir     string
	entries map[string]Receipt
}

// OpenReceiptStore loads the current receipts. A missing directory is empty;
// an unreadable or malformed individual file is ignored rather than failing
// the whole store, because install evidence is optional and must not block
// startup.
func OpenReceiptStore(dataDir string) (*ReceiptStore, error) {
	s := &ReceiptStore{dir: filepath.Join(dataDir, "security", "provenance-installs"), entries: map[string]Receipt{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *ReceiptStore) reloadLocked() error {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		s.entries = map[string]Receipt{}
		return nil
	}
	if err != nil {
		return err
	}
	next := map[string]Receipt{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if !receiptID.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil || len(data) > MaxResponseBytes {
			continue
		}
		var r Receipt
		if err := json.Unmarshal(data, &r); err != nil || r.AppID != id || !sha256Pattern.MatchString(r.Digest) {
			continue
		}
		next[id] = r
	}
	s.entries = next
	return nil
}

func (s *ReceiptStore) Get(id string) (Receipt, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return Receipt{}, false
	}
	r, ok := s.entries[id]
	return r, ok
}

func (s *ReceiptStore) All() []Receipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return nil
	}
	out := make([]Receipt, 0, len(s.entries))
	for _, r := range s.entries {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AppID < out[j].AppID })
	return out
}

func (s *ReceiptStore) Put(r Receipt) error {
	if !receiptID.MatchString(r.AppID) || !sha256Pattern.MatchString(r.Digest) {
		return errors.New("invalid provenance receipt")
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(data) > MaxResponseBytes {
		return errors.New("provenance receipt is too large")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".receipt-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0o600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(name, filepath.Join(s.dir, r.AppID+".json")); err != nil {
		return err
	}
	s.entries[r.AppID] = r
	return nil
}

func (s *ReceiptStore) Delete(id string) error {
	if !receiptID.MatchString(id) {
		return fmt.Errorf("invalid app id %q", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(filepath.Join(s.dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.entries, id)
	return nil
}
