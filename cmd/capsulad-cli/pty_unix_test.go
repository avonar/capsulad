//go:build darwin || linux

package main

import (
	"time"

	"golang.org/x/sys/unix"
)

// setTestPTYNonblock keeps the test's master read from blocking forever when no
// output is queued; production code never touches these descriptors.
// The descriptor is captured once by the caller: os.File.Fd puts the descriptor
// back into blocking mode, which would defeat this.
func setTestPTYNonblock(fd int) error {
	return unix.SetNonblock(fd, true)
}

// readTestPTY returns n, and noData when nothing is currently buffered.
func readTestPTY(fd int, p []byte) (n int, noData bool, err error) {
	n, err = unix.Read(fd, p)
	if err != nil {
		if errno, ok := err.(unix.Errno); ok && (errno == unix.EAGAIN || errno == unix.EWOULDBLOCK) {
			return 0, true, nil
		}
		return 0, false, err
	}
	return n, false, nil
}

func writeTestPTY(fd int, p []byte) error {
	for len(p) > 0 {
		n, err := unix.Write(fd, p)
		if n > 0 {
			p = p[n:]
			continue
		}
		if errno, ok := err.(unix.Errno); ok && (errno == unix.EAGAIN || errno == unix.EWOULDBLOCK) {
			time.Sleep(time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}
