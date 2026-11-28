//go:build !linux && !darwin

package updater

import (
	"errors"
	"os"
	"os/exec"
)

var ErrBusy = errors.New("another core update is in progress")

func lock(string) (*os.File, error) {
	return nil, errors.New("core updates are unsupported on this host")
}
func detach(*exec.Cmd) {}
