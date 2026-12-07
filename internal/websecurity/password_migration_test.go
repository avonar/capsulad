package websecurity

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/pbkdf2"
)

func encodeField(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

// legacyRecord builds the exact record shape written before the migration. The
// test writes it directly because SetPassword now always uses PBKDF2.
func legacyRecord(password string) *passwordRecord {
	salt := []byte("0123456789abcdef")
	hash := argon2.IDKey([]byte(password), salt, 3, 32*1024, 2, 32)
	return &passwordRecord{
		Salt: encodeField(salt), Hash: encodeField(hash),
		Time: 3, Memory: 32 * 1024, Threads: 2, KeyLen: 32,
	}
}

func writePasswordDoc(t *testing.T, dir string, rec *passwordRecord) []byte {
	t.Helper()
	if rec == nil {
		t.Fatal("writePasswordDoc requires a record")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(persisted{Password: rec}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func readPasswordDoc(t *testing.T, dir string) (persisted, []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc persisted
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc, raw
}

func TestNewPasswordUsesPBKDF2WithExplicitFactors(t *testing.T) {
	dir := t.TempDir()
	store := Open(dir, DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPassword("correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if got := store.PasswordScheme(); got != PasswordSchemePBKDF2 {
		t.Fatalf("scheme = %q, want %q", got, PasswordSchemePBKDF2)
	}
	if !store.VerifyPassword("correct horse battery") || store.VerifyPassword("wrong") {
		t.Fatal("PBKDF2 password verification incorrect")
	}

	doc, raw := readPasswordDoc(t, dir)
	rec := doc.Password
	if rec == nil || rec.PBKDF2 == nil {
		t.Fatalf("set password did not write a PBKDF2 record: %s", raw)
	}
	if rec.PBKDF2.Scheme != PasswordSchemePBKDF2 || rec.PBKDF2.Iterations != pbkdf2Iterations ||
		rec.PBKDF2.KeyLen != pbkdf2KeyLen {
		t.Fatalf("explicit factors = %+v", rec.PBKDF2)
	}
	salt, err := decodeExact(rec.PBKDF2.Salt, pbkdf2SaltLen)
	if err != nil {
		t.Fatal(err)
	}
	want, err := decodeExact(rec.PBKDF2.Hash, pbkdf2KeyLen)
	if err != nil {
		t.Fatal(err)
	}
	derived := pbkdf2.Key([]byte("correct horse battery"), salt, pbkdf2Iterations, pbkdf2KeyLen, sha256.New)
	if !bytes.Equal(derived, want) {
		t.Fatal("stored PBKDF2 hash is not a direct derivation of the password")
	}
	if rec.Salt != "" || rec.Hash != "" || rec.Time != 0 {
		t.Fatalf("new record unexpectedly retains legacy fields: %+v", rec)
	}
	if bytes.Contains(raw, []byte("correct horse battery")) {
		t.Fatal("plaintext password persisted")
	}

	cases := map[string]func(*pbkdf2Record){
		"scheme":     func(r *pbkdf2Record) { r.Scheme = "argon2id" },
		"iterations": func(r *pbkdf2Record) { r.Iterations = 1 },
		"key length": func(r *pbkdf2Record) { r.KeyLen = 16 },
		"salt":       func(r *pbkdf2Record) { r.Salt = encodeField(make([]byte, 8)) },
		"hash":       func(r *pbkdf2Record) { r.Hash = encodeField(make([]byte, 31)) },
	}
	for name, mutate := range cases {
		t.Run("rejects "+name, func(t *testing.T) {
			tampered := *rec
			inner := *rec.PBKDF2
			mutate(&inner)
			tampered.PBKDF2 = &inner
			writePasswordDoc(t, dir, &tampered)
			fresh := Open(dir, DefaultOptions())
			if err := fresh.Load(); err != nil {
				t.Fatal(err)
			}
			if fresh.VerifyPassword("correct horse battery") {
				t.Fatalf("tampered %s record still authenticates", name)
			}
		})
	}
}

func TestLegacyRecordVerifiesWithoutRewrite(t *testing.T) {
	dir := t.TempDir()
	writePasswordDoc(t, dir, legacyRecord("old admin password"))
	before, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))

	store := Open(dir, DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if got := store.PasswordScheme(); got != PasswordSchemeArgon2ID {
		t.Fatalf("scheme = %q, want %q", got, PasswordSchemeArgon2ID)
	}
	if !store.VerifyPassword("old admin password") || store.VerifyPassword("wrong") {
		t.Fatal("legacy password verification incorrect")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("a legacy login rewrote the credential document")
	}

	// Out-of-bounds work factors fail closed instead of attempting Argon2.
	for name, mutate := range map[string]func(*passwordRecord){
		"time":    func(r *passwordRecord) { r.Time = legacyMaxTime + 1 },
		"memory":  func(r *passwordRecord) { r.Memory = legacyMaxMemory + 1 },
		"threads": func(r *passwordRecord) { r.Threads = legacyMaxThreads + 1 },
		"keylen":  func(r *passwordRecord) { r.KeyLen = 16 },
		"salt":    func(r *passwordRecord) { r.Salt = encodeField(make([]byte, 4)) },
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			rec := legacyRecord("old admin password")
			mutate(rec)
			writePasswordDoc(t, dir, rec)
			fresh := Open(dir, DefaultOptions())
			if err := fresh.Load(); err != nil {
				t.Fatal(err)
			}
			if fresh.VerifyPassword("old admin password") {
				t.Fatalf("out-of-bounds %s record authenticated", name)
			}
		})
	}
}

func TestMigratePasswordCommitsPBKDF2OnlyAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	legacy := legacyRecord("old admin password")
	writePasswordDoc(t, dir, legacy)

	store := Open(dir, DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	changed, err := store.MigratePassword("old admin password")
	if err != nil || !changed {
		t.Fatalf("migrate = %v, %v; want changed", changed, err)
	}
	if got := store.PasswordScheme(); got != PasswordSchemePBKDF2 {
		t.Fatalf("scheme after migration = %q", got)
	}
	if !store.VerifyPassword("old admin password") || store.VerifyPassword("wrong") {
		t.Fatal("migrated password verification incorrect")
	}

	doc, raw := readPasswordDoc(t, dir)
	rec := doc.Password
	if rec == nil || rec.PBKDF2 == nil {
		t.Fatalf("migration did not add a PBKDF2 record: %s", raw)
	}
	if rec.Salt != "" || rec.Hash != "" || rec.Time != 0 || rec.Memory != 0 ||
		rec.Threads != 0 || rec.KeyLen != 0 {
		t.Fatalf("migration left a durable legacy verifier: %+v", rec)
	}
	if bytes.Contains(raw, []byte("old admin password")) {
		t.Fatal("migration persisted plaintext")
	}

	again, err := store.MigratePassword("old admin password")
	if err != nil || again {
		t.Fatalf("second migrate = %v, %v; want no change", again, err)
	}
}

func TestMigratePasswordWrongInputWritesNothing(t *testing.T) {
	dir := t.TempDir()
	writePasswordDoc(t, dir, legacyRecord("old admin password"))
	before, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))

	store := Open(dir, DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.MigratePassword("wrong password"); changed || !errors.Is(err, ErrPasswordMismatch) {
		t.Fatalf("wrong-input migrate = %v, %v", changed, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("a rejected migration wrote the document")
	}
	if !store.VerifyPassword("old admin password") {
		t.Fatal("the original password stopped working")
	}
}

func TestMigratePreservesAPIKeysAndCertificate(t *testing.T) {
	dir := t.TempDir()
	writePasswordDoc(t, dir, legacyRecord("old admin password"))
	store := Open(dir, DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InitServerCert(CertOptions{Hostname: "localhost"}); err != nil {
		t.Fatal(err)
	}
	certBefore, err := store.CertStatus()
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := store.CreateAPIKeyWithScopes("installer", []string{ScopeOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MigratePassword("old admin password"); err != nil {
		t.Fatal(err)
	}

	restarted := Open(dir, DefaultOptions())
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	if !restarted.VerifyPassword("old admin password") {
		t.Fatal("password lost across restart")
	}
	if _, scopes, ok := restarted.APIKeyScopes(token); !ok || len(scopes) != 1 || scopes[0] != ScopeOperator {
		t.Fatalf("API key grant changed across migration: %v %v", scopes, ok)
	}
	certAfter, err := restarted.CertStatus()
	if err != nil {
		t.Fatal(err)
	}
	if certBefore.Fingerprint != certAfter.Fingerprint {
		t.Fatal("migration replaced the server certificate")
	}

	// The commit is one-way: a pre-migration daemon finds no legacy verifier.
	// Rolling back after this point requires setting a new password there.
	doc, _ := readPasswordDoc(t, dir)
	rec := doc.Password
	if rec == nil || rec.PBKDF2 == nil {
		t.Fatal("migration did not write a PBKDF2 record")
	}
	if rec.Salt != "" || rec.Hash != "" || rec.Time != 0 || rec.Memory != 0 ||
		rec.Threads != 0 || rec.KeyLen != 0 {
		t.Fatalf("committed migration retained legacy fields: %+v", rec)
	}
}

func TestMigrateRejectsStaleRecord(t *testing.T) {
	dir := t.TempDir()
	writePasswordDoc(t, dir, legacyRecord("old admin password"))

	stale := Open(dir, DefaultOptions())
	if err := stale.Load(); err != nil {
		t.Fatal(err)
	}
	current := Open(dir, DefaultOptions())
	if err := current.Load(); err != nil {
		t.Fatal(err)
	}
	if err := current.SetPassword("new password from the CLI"); err != nil {
		t.Fatal(err)
	}

	changed, err := stale.MigratePassword("old admin password")
	if changed || !errors.Is(err, ErrPasswordRecordChanged) {
		t.Fatalf("stale migrate = %v, %v; want ErrPasswordRecordChanged", changed, err)
	}
	reloaded := Open(dir, DefaultOptions())
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	if !reloaded.VerifyPassword("new password from the CLI") || reloaded.VerifyPassword("old admin password") {
		t.Fatal("stale migration overwrote a concurrent password change")
	}

	// A concurrent legacy rewrite is also rejected, not adopted.
	writePasswordDoc(t, dir, legacyRecord("another admin password"))
	stale2 := Open(dir, DefaultOptions())
	if err := stale2.Load(); err != nil {
		t.Fatal(err)
	}
	writePasswordDoc(t, dir, legacyRecord("third admin password"))
	before, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if changed, err := stale2.MigratePassword("another admin password"); changed || !errors.Is(err, ErrPasswordRecordChanged) {
		t.Fatalf("changed legacy record migrate = %v, %v", changed, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("stale migration overwrote a replaced legacy record")
	}
}

func TestConcurrentMigrationsConverge(t *testing.T) {
	dir := t.TempDir()
	writePasswordDoc(t, dir, legacyRecord("old admin password"))
	first := Open(dir, DefaultOptions())
	if err := first.Load(); err != nil {
		t.Fatal(err)
	}
	second := Open(dir, DefaultOptions())
	if err := second.Load(); err != nil {
		t.Fatal(err)
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		changed int
		fail    error
	)
	run := func(store *Store) {
		defer wg.Done()
		did, err := store.MigratePassword("old admin password")
		mu.Lock()
		defer mu.Unlock()
		if err != nil && fail == nil {
			fail = err
		}
		if did {
			changed++
		}
	}
	wg.Add(2)
	go run(first)
	go run(second)
	wg.Wait()
	if fail != nil {
		t.Fatal(fail)
	}
	if changed != 1 {
		t.Fatalf("successful rewrites = %d, want exactly 1", changed)
	}
	reloaded := Open(dir, DefaultOptions())
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	if !reloaded.VerifyPassword("old admin password") {
		t.Fatal("concurrent migration lost the password")
	}
	doc, _ := readPasswordDoc(t, dir)
	if doc.Password == nil || doc.Password.PBKDF2 == nil ||
		doc.Password.Hash != "" || doc.Password.Salt != "" {
		t.Fatalf("concurrent migration did not converge on a PBKDF2-only record: %+v", doc.Password)
	}
}

func TestReloadNoticesMigrationAndRevokesSessions(t *testing.T) {
	dir := t.TempDir()
	writePasswordDoc(t, dir, legacyRecord("old admin password"))
	daemon := Open(dir, DefaultOptions())
	if err := daemon.Load(); err != nil {
		t.Fatal(err)
	}
	session, _, err := daemon.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	cli := Open(dir, DefaultOptions())
	if err := cli.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.MigratePassword("old admin password"); err != nil {
		t.Fatal(err)
	}

	changed, err := daemon.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("reload did not report the migration")
	}
	if daemon.ValidateSession(session) {
		t.Fatal("session survived the password-record migration")
	}
	if !daemon.VerifyPassword("old admin password") {
		t.Fatal("daemon does not verify the migrated password")
	}
}

func TestMigrateLeavesUnknownSchemeUntouched(t *testing.T) {
	dir := t.TempDir()
	rec := &passwordRecord{PBKDF2: &pbkdf2Record{
		Scheme: "future-scheme", Salt: encodeField(make([]byte, pbkdf2SaltLen)),
		Hash: encodeField(make([]byte, pbkdf2KeyLen)), Iterations: pbkdf2Iterations, KeyLen: pbkdf2KeyLen,
	}}
	writePasswordDoc(t, dir, rec)
	before, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))

	store := Open(dir, DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.MigratePassword("any password"); changed || !errors.Is(err, ErrPasswordSchemeUnsupported) {
		t.Fatalf("unknown-scheme migrate = %v, %v", changed, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("unknown scheme record was rewritten")
	}
}

func TestPBKDF2VerificationDoesNotUseLegacyWorker(t *testing.T) {
	dir := t.TempDir()
	local := Open(dir, DefaultOptions())
	if err := local.Load(); err != nil {
		t.Fatal(err)
	}
	if err := local.SetPassword("current admin password"); err != nil {
		t.Fatal(err)
	}

	opts := DefaultOptions()
	opts.PasswordWorker = filepath.Join(dir, "missing-worker")
	store := Open(dir, opts)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if valid, err := store.CheckPassword("current admin password"); !valid || err != nil {
		t.Fatalf("PBKDF2 verification used the legacy worker: %v, %v", valid, err)
	}

	// A legacy record still goes through the isolated worker, so a broken
	// worker is reported as an error rather than silently accepted.
	writePasswordDoc(t, dir, legacyRecord("legacy admin password"))
	legacy := Open(dir, opts)
	if err := legacy.Load(); err != nil {
		t.Fatal(err)
	}
	if valid, err := legacy.CheckPassword("legacy admin password"); valid || err == nil {
		t.Fatalf("legacy verification without a working worker = %v, %v", valid, err)
	}
}
