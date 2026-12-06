package main

import (
	"os"
	"testing"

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
