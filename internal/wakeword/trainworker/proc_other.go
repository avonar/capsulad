//go:build unix && !linux

package trainworker

import (
	"fmt"
	"os"
	"syscall"
)

// selfExecutable names the running daemon image. Outside Linux there is no
// /proc/self/exe; the path can name a newer file if the binary was replaced
// while the daemon ran, which only development hosts do.
func selfExecutable() (string, error) { return os.Executable() }

// sysProcAttr puts the child in its own process group. There is no parent-death
// signal outside Linux: an orphaned child notices EOF on its stdin lifeline
// and exits, which covers a daemon crash but not a daemon wedged with the pipe
// still open (that daemon still kills the child on cancellation).
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

const pdeathsigNeedsLockedThread = false

// maxRSSKB converts rusage ru_maxrss, which BSD-derived kernels report in
// bytes.
func maxRSSKB(ru *syscall.Rusage) int64 { return ru.Maxrss >> 10 }

// applyPriority applies niceness to the whole process; there is no
// SCHED_BATCH or oom_score_adj here.
func applyPriority(l Limits) string {
	if l.Nice <= 0 {
		return "default CPU priority"
	}
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, min(l.Nice, 19)); err != nil {
		return "nice unchanged: " + err.Error()
	}
	return fmt.Sprintf("nice %d", min(l.Nice, 19))
}

func peakRSSKB() int64 { return 0 }
