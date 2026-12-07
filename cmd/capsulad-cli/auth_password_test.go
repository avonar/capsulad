package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/term"

	"capsulad/internal/websecurity"
)

// legacyCredential writes the pre-migration record shape so the CLI's
// compatibility paths are exercised without the old binary.
func legacyCredential(t *testing.T, dataDir, password string) []byte {
	t.Helper()
	dir := filepath.Join(dataDir, "security")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	salt := []byte("0123456789abcdef")
	hash := argon2.IDKey([]byte(password), salt, 3, 32*1024, 2, 32)
	doc := fmt.Sprintf(`{"password":{"salt":%q,"hash":%q,"time":3,"memory":32768,"threads":2,"key_len":32}}`,
		base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(hash))
	path := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func credentialBytes(t *testing.T, dataDir string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataDir, "security", "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The installer passes the kept password on stdin. Leading and trailing spaces
// are part of the password bytes the Web login accepted before the upgrade, so
// verification and migration must not trim them.
func TestAuthVerifyAndMigratePreserveStdinPasswordBytes(t *testing.T) {
	dataDir := t.TempDir()
	const password = "  spaced secret  "
	before := legacyCredential(t, dataDir, password)

	withStdin(t, password+"\n")
	var out string
	out, err := captureStdout(t, func() error {
		return runAuth([]string{"verify-password", "-password-stdin"}, dataDir, "")
	})
	if err != nil || !strings.Contains(out, "admin password verified") {
		t.Fatalf("verify = %q, %v", out, err)
	}
	if !bytes.Equal(before, credentialBytes(t, dataDir)) {
		t.Fatal("verify-password wrote the credential document")
	}

	withStdin(t, password+"\n")
	out, err = captureStdout(t, func() error {
		return runAuth([]string{"migrate-password", "-password-stdin"}, dataDir, "")
	})
	if err != nil || !strings.Contains(out, "migrated to pbkdf2-sha256") {
		t.Fatalf("migrate = %q, %v", out, err)
	}
	store := websecurity.Open(filepath.Join(dataDir, "security"), websecurity.DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if got := store.PasswordScheme(); got != websecurity.PasswordSchemePBKDF2 {
		t.Fatalf("scheme = %q", got)
	}
	if !store.VerifyPassword(password) {
		t.Fatal("migrated password does not verify")
	}

	withStdin(t, password+"\n")
	out, err = captureStdout(t, func() error {
		return runAuth([]string{"migrate-password", "-password-stdin"}, dataDir, "")
	})
	if err != nil || !strings.Contains(out, "already uses pbkdf2-sha256") {
		t.Fatalf("repeat migrate = %q, %v", out, err)
	}
}

func TestAuthVerifyAndMigrateRejectWrongPasswordWithoutWriting(t *testing.T) {
	dataDir := t.TempDir()
	before := legacyCredential(t, dataDir, "correct admin password")

	withStdin(t, "wrong admin password\n")
	err := runAuth([]string{"verify-password", "-password-stdin"}, dataDir, "")
	if !errors.Is(err, websecurity.ErrPasswordMismatch) {
		t.Fatalf("verify wrong password = %v", err)
	}

	withStdin(t, "wrong admin password\n")
	err = runAuth([]string{"migrate-password", "-password-stdin"}, dataDir, "")
	if !errors.Is(err, websecurity.ErrPasswordMismatch) {
		t.Fatalf("migrate wrong password = %v", err)
	}
	if !bytes.Equal(before, credentialBytes(t, dataDir)) {
		t.Fatal("rejected commands wrote the credential document")
	}

	// No argv secret is accepted for the new commands.
	if err := runAuth([]string{"verify-password", "-password", "correct admin password"}, dataDir, ""); err == nil {
		t.Fatal("verify-password accepted a -password argv secret")
	}
}

func TestAuthStatusReportsStableSchemeLine(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dataDir string)
		want  string
	}{
		{
			name: "pbkdf2",
			setup: func(t *testing.T, dataDir string) {
				if err := runAuth([]string{"init", "-hostname", "localhost", "-password", "correct horse battery"}, dataDir, ""); err != nil {
					t.Fatal(err)
				}
			},
			want: "password scheme: pbkdf2-sha256\n",
		},
		{
			name: "legacy",
			setup: func(t *testing.T, dataDir string) {
				legacyCredential(t, dataDir, "correct horse battery")
			},
			want: "password scheme: argon2id\n",
		},
		{
			name:  "none",
			setup: func(t *testing.T, dataDir string) {},
			want:  "password scheme: none\n",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			tt.setup(t, dataDir)
			out, err := captureStdout(t, func() error {
				return runAuth([]string{"status"}, dataDir, "")
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, tt.want) {
				t.Fatalf("status = %q, want line %q", out, tt.want)
			}
		})
	}
}

func TestAuthVerifyAndMigrateBase64PreserveBinaryPassword(t *testing.T) {
	dataDir := t.TempDir()
	const password = "first line\r\nsecond line\x00tail"
	before := legacyCredential(t, dataDir, password)
	encoded := base64.StdEncoding.EncodeToString([]byte(password))

	withStdin(t, encoded+"\n")
	out, err := captureStdout(t, func() error {
		return runAuth([]string{"verify-password", "-password-stdin-base64"}, dataDir, "")
	})
	if err != nil || !strings.Contains(out, "admin password verified") {
		t.Fatalf("base64 verify = %q, %v", out, err)
	}
	if !bytes.Equal(before, credentialBytes(t, dataDir)) {
		t.Fatal("base64 verify-password wrote the credential document")
	}

	withStdin(t, encoded+"\n")
	out, err = captureStdout(t, func() error {
		return runAuth([]string{"migrate-password", "-password-stdin-base64"}, dataDir, "")
	})
	if err != nil || !strings.Contains(out, "migrated to pbkdf2-sha256") {
		t.Fatalf("base64 migrate = %q, %v", out, err)
	}
	store := websecurity.Open(filepath.Join(dataDir, "security"), websecurity.DefaultOptions())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if !store.VerifyPassword(password) {
		t.Fatal("migrated binary password does not verify")
	}
	if store.VerifyPassword("first line\r second line\x00tail") {
		t.Fatal("migrated password lost its exact bytes")
	}

	withStdin(t, encoded+"\n")
	out, err = captureStdout(t, func() error {
		return runAuth([]string{"migrate-password", "-password-stdin-base64"}, dataDir, "")
	})
	if err != nil || !strings.Contains(out, "already uses pbkdf2-sha256") {
		t.Fatalf("repeat base64 migrate = %q, %v", out, err)
	}
}

// A single-line TUI cannot produce CR, LF or NUL, so the encoded mode is the
// only way to carry an existing credential with those bytes through migration.
func TestAuthVerifyBase64Boundaries(t *testing.T) {
	password := bytes.Repeat([]byte{0x00, 0xff, '\r'}, 341)
	password = append(password, 'x')
	dataDir := t.TempDir()
	legacyCredential(t, dataDir, string(password))
	encoded := base64.StdEncoding.EncodeToString(password)
	if len(encoded) != maxStdinBase64PasswordLen {
		t.Fatalf("fixture base64 length = %d, want %d", len(encoded), maxStdinBase64PasswordLen)
	}
	withStdin(t, encoded+"\n")
	if err := runAuth([]string{"verify-password", "-password-stdin-base64"}, dataDir, ""); err != nil {
		t.Fatalf("1024-byte credential: %v", err)
	}
	// A stock ADB PTY may echo a line ending as CRLF; only the transport's
	// line ending is normalised, never the encoded payload.
	withStdin(t, encoded+"\r\n")
	if err := runAuth([]string{"verify-password", "-password-stdin-base64"}, dataDir, ""); err != nil {
		t.Fatalf("CRLF transport framing: %v", err)
	}
	// The frame does not depend on a trailing newline at all.
	withStdin(t, encoded)
	if err := runAuth([]string{"verify-password", "-password-stdin-base64"}, dataDir, ""); err != nil {
		t.Fatalf("unterminated frame: %v", err)
	}
}

// Only one CRLF pair or one bare LF is a line ending. A preceding CR is
// payload, so credentials and settings that contain CR survive the frame.
func TestReadStdinLineStripsOnlyOneLineEnding(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{"abc\n", "abc"},
		{"abc\r\n", "abc"},
		{"abc\r\r\n", "abc\r"},
		{"abc\rdef\r\n", "abc\rdef"},
		{"abc\r", "abc\r"},
		{"abc", "abc"},
	} {
		got, err := readStdinLine(strings.NewReader(tc.input))
		if err != nil || got != tc.want {
			t.Errorf("input %q: got %q, %v; want %q", tc.input, got, err, tc.want)
		}
	}
	if _, err := readStdinLine(strings.NewReader("")); !errors.Is(err, errNoStdinLine) {
		t.Fatalf("empty stream error = %v", err)
	}
}

// The line discipline caps canonical input below the 1368-character frame, so
// a real terminal must be read in raw mode. The prompt is the readiness signal:
// it is emitted only after raw mode is active, so a prompt-driven client cannot
// have its answer echoed. This also proves the previous settings are restored.
func TestAuthVerifyBase64LongFrameOverPTY(t *testing.T) {
	dataDir := t.TempDir()
	password := bytes.Repeat([]byte{0x00, 0xff, '\r'}, 341)
	password = append(password, 'x')
	legacyCredential(t, dataDir, string(password))
	encoded := base64.StdEncoding.EncodeToString(password)

	master, slave := openTestPTY(t)
	masterFD := int(master.Fd())
	if err := setTestPTYNonblock(masterFD); err != nil {
		t.Fatalf("make pty master nonblocking: %v", err)
	}
	before, err := term.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatalf("read terminal state: %v", err)
	}
	oldStdin, oldStderr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = slave, slave
	t.Cleanup(func() {
		os.Stdin, os.Stderr = oldStdin, oldStderr
	})
	fail := func(format string, args ...any) {
		os.Stdin, os.Stderr = oldStdin, oldStderr
		t.Fatalf(format, args...)
	}

	res := make(chan error, 1)
	go func() {
		res <- runAuth([]string{"verify-password", "-password-stdin-base64"}, dataDir, "")
	}()

	var output []byte
	var chunk [256]byte
	promptSeen := false
	promptDeadline := time.Now().Add(5 * time.Second)
	for !promptSeen {
		n, noData, readErr := readTestPTY(masterFD, chunk[:])
		if readErr != nil {
			fail("read pty prompt: %v", readErr)
		}
		if n > 0 {
			output = append(output, chunk[:n]...)
			promptSeen = bytes.Contains(output, []byte("Admin password"))
			continue
		}
		if !noData {
			fail("pty closed before the prompt")
		}
		if time.Now().After(promptDeadline) {
			fail("prompt was not emitted after raw mode")
		}
		time.Sleep(time.Millisecond)
	}
	// Answering the prompt is now safe: the terminal has no echo.
	if err := writeTestPTY(masterFD, []byte(encoded+"\n")); err != nil {
		fail("write frame to pty: %v", err)
	}
	select {
	case err = <-res:
	case <-time.After(10 * time.Second):
		fail("verify over pty did not finish")
	}
	after, stateErr := term.GetState(int(slave.Fd()))
	if err != nil {
		fail("verify over pty: %v", err)
	}
	if stateErr != nil {
		fail("read restored terminal state: %v", stateErr)
	}
	if !reflect.DeepEqual(before, after) {
		fail("terminal settings were not restored after the encoded frame")
	}
	// runAuth has returned, so this drains only the prompt and the restored
	// newline; any echoed input would still be queued here.
	drainUntil := time.Now().Add(50 * time.Millisecond)
	for time.Now().Before(drainUntil) {
		n, _, readErr := readTestPTY(masterFD, chunk[:])
		if readErr != nil {
			fail("drain pty output: %v", readErr)
		}
		if n == 0 {
			break
		}
		output = append(output, chunk[:n]...)
	}
	os.Stdin, os.Stderr = oldStdin, oldStderr
	if strings.Contains(string(output), encoded) {
		t.Fatal("the encoded secret was echoed by the terminal")
	}
	if strings.Contains(string(output), string(password)) {
		t.Fatal("the decoded secret was echoed by the terminal")
	}
}

func TestAuthPasswordBase64RejectsInvalidFraming(t *testing.T) {
	overInput := strings.Repeat("A", maxStdinBase64PasswordLen+1)
	overDecoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'x'}, maxAdminPasswordBytes+2))
	if len(overDecoded) > maxStdinBase64PasswordLen {
		t.Fatalf("fixture must stay inside the input bound: %d", len(overDecoded))
	}
	cases := []struct {
		name  string
		input string
	}{
		{"no input", ""},
		{"empty line", "\n"},
		{"leading space", " QQ==\n"},
		{"trailing space", "QQ== \n"},
		{"noncanonical padding bits", "QR==\n"},
		{"missing padding", "QUJ\n"},
		{"invalid character", "QQ==!\n"},
		{"over input maximum", overInput + "\n"},
		{"over decoded maximum", overDecoded + "\n"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			before := legacyCredential(t, dataDir, "irrelevant")
			for _, sub := range []string{"verify-password", "migrate-password"} {
				withStdin(t, tt.input)
				err := runAuth([]string{sub, "-password-stdin-base64"}, dataDir, "")
				if err == nil {
					t.Fatalf("%s accepted %s input", sub, tt.name)
				}
				if tt.input != "" && strings.Contains(err.Error(), tt.input) {
					t.Fatalf("%s disclosed the input in %q", sub, err)
				}
				if !bytes.Equal(before, credentialBytes(t, dataDir)) {
					t.Fatalf("%s rewrote the credential document", sub)
				}
			}
		})
	}
}

func TestAuthPasswordStdinFlagsAreUnambiguous(t *testing.T) {
	dataDir := t.TempDir()
	legacyCredential(t, dataDir, "irrelevant")

	withStdin(t, "QQ==\n")
	err := runAuth([]string{"verify-password", "-password-stdin", "-password-stdin-base64"}, dataDir, "")
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("both flags = %v", err)
	}

	withStdin(t, "QQ==\n")
	err = runAuth([]string{"migrate-password"}, dataDir, "")
	if err == nil || !strings.Contains(err.Error(), "-password-stdin") {
		t.Fatalf("no flag = %v", err)
	}
}

func TestAuthVerifyLeavesUnknownSchemeAlone(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "security")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "credentials.json")
	doc := `{"password":{"pbkdf2":{"scheme":"future-scheme","salt":"MDEyMzQ1Njc4OWFiY2RlZg==","hash":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","iterations":600000,"key_len":32}}}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	withStdin(t, "any password\n")
	err := runAuth([]string{"verify-password", "-password-stdin"}, dataDir, "")
	if !errors.Is(err, websecurity.ErrPasswordSchemeUnsupported) {
		t.Fatalf("verify unknown scheme = %v", err)
	}
	withStdin(t, "any password\n")
	if err := runAuth([]string{"migrate-password", "-password-stdin"}, dataDir, ""); !errors.Is(err, websecurity.ErrPasswordSchemeUnsupported) {
		t.Fatalf("migrate unknown scheme = %v", err)
	}
	if !bytes.Equal([]byte(doc), credentialBytes(t, dataDir)) {
		t.Fatal("unknown scheme record was rewritten")
	}
}
