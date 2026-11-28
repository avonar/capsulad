//go:build linux || darwin

package updater

import (
	"errors"
	"testing"
)

func TestStatusReconcilesInterruptedWorker(t *testing.T) {
	dir := t.TempDir()
	s, err := ReadStatus(dir)
	if err != nil || s.State != "idle" {
		t.Fatalf("initial status: %+v, %v", s, err)
	}
	if err := Store(dir, Status{State: "downloading", Version: "1.2.3"}); err != nil {
		t.Fatal(err)
	}
	f, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock(dir); !errors.Is(err, ErrBusy) {
		t.Fatalf("second lock: %v", err)
	}
	s, err = ReadStatus(dir)
	if err != nil || s.State != "downloading" {
		t.Fatalf("live status: %+v, %v", s, err)
	}
	f.Close()
	s, err = ReadStatus(dir)
	if err != nil || s.State != "failed" || s.Error == "" || s.Version != "1.2.3" {
		t.Fatalf("reconciled status: %+v, %v", s, err)
	}
	s, err = ReadStatus(dir)
	if err != nil || s.State != "failed" {
		t.Fatalf("durable status: %+v, %v", s, err)
	}
}
