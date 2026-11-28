//go:build linux

package updater

import (
	"fmt"
	"golang.org/x/sys/unix"
)

func checkStaging(tmp, data string) error {
	var stage, installed unix.Statfs_t
	if err := unix.Statfs(tmp, &stage); err != nil {
		return fmt.Errorf("inspect update staging: %w", err)
	}
	if err := unix.Statfs(data, &installed); err != nil {
		return fmt.Errorf("inspect data filesystem: %w", err)
	}
	if stage.Type != unix.TMPFS_MAGIC || stage.Fsid == installed.Fsid {
		return fmt.Errorf("update staging must be on tmpfs outside the data filesystem")
	}
	return nil
}
