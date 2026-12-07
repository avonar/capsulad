package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/argon2"

	"capsulad/internal/websecurity"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == websecurity.PasswordWorkerCommand {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestPasswordWorkerPreservesCredentialCompatibility(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	local := websecurity.Open(root, websecurity.DefaultOptions())
	if err := local.SetPassword("old admin password"); err != nil {
		t.Fatal(err)
	}
	opts := websecurity.DefaultOptions()
	opts.PasswordWorker = exe
	daemon := websecurity.Open(root, opts)
	if err := daemon.Load(); err != nil {
		t.Fatal(err)
	}
	for password, want := range map[string]bool{"old admin password": true, "wrong": false} {
		if got, err := daemon.CheckPassword(password); got != want || err != nil {
			t.Fatalf("password verification = %v, %v; want %v", got, err, want)
		}
	}
	if err := daemon.SetPassword("new admin password"); err != nil {
		t.Fatal(err)
	}
	if err := local.Load(); err != nil {
		t.Fatal(err)
	}
	if !local.VerifyPassword("new admin password") || local.VerifyPassword("old admin password") {
		t.Fatal("worker-written credential is not compatible with local authentication")
	}
}

// A daemon upgrades in place: records written by the old binary stay
// verifiable through the bounded worker, and an ordinary login must not
// rewrite them.
func TestPasswordWorkerVerifiesLegacyRecordWithoutRewrite(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	salt := []byte("0123456789abcdef")
	hash := argon2.IDKey([]byte("legacy admin password"), salt, 3, 32*1024, 2, 32)
	doc := fmt.Sprintf(`{"password":{"salt":%q,"hash":%q,"time":3,"memory":32768,"threads":2,"key_len":32}}`,
		base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(hash))
	path := filepath.Join(root, "credentials.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	opts := websecurity.DefaultOptions()
	opts.PasswordWorker = exe
	daemon := websecurity.Open(root, opts)
	if err := daemon.Load(); err != nil {
		t.Fatal(err)
	}
	if got, err := daemon.CheckPassword("legacy admin password"); !got || err != nil {
		t.Fatalf("legacy password verification = %v, %v", got, err)
	}
	if got, err := daemon.CheckPassword("wrong"); got || err != nil {
		t.Fatalf("wrong legacy verification = %v, %v", got, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a legacy login rewrote the credential document")
	}
	if got := daemon.PasswordScheme(); got != websecurity.PasswordSchemeArgon2ID {
		t.Fatalf("scheme after login = %q", got)
	}
}
