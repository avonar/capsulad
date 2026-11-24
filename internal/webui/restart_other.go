//go:build !linux && !darwin

package webui

import "os/exec"

func detachProcess(cmd *exec.Cmd) {}
