//go:build !linux

package updater

import "errors"

func checkStaging(_, _ string) error {
	return errors.New("core update staging requires a Linux managed board")
}
