//go:build linux

package trainworker

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// selfExecutable names the running daemon image. /proc/self/exe stays valid
// even when a deployment has replaced or unlinked the file on disk, so the
// child is always exactly the code of the daemon that started it.
func selfExecutable() (string, error) { return "/proc/self/exe", nil }

// sysProcAttr puts the child in its own process group, so one kill reaches
// anything it might spawn, and asks the kernel to SIGKILL it if the thread
// that started it dies. The parent starts the child from a goroutine locked
// to its OS thread until the child is reaped, which makes the "thread"
// granularity of PR_SET_PDEATHSIG equivalent to the daemon's lifetime.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

// pdeathsigNeedsLockedThread reports that Pdeathsig is tied to the forking
// thread on this platform.
const pdeathsigNeedsLockedThread = true

// maxRSSKB converts rusage ru_maxrss, which Linux reports in KiB.
func maxRSSKB(ru *syscall.Rusage) int64 { return ru.Maxrss }

const schedBatch = 3 // SCHED_BATCH

// applyPriority lowers every thread of this process. On Linux niceness and
// scheduling policy are per thread and a new thread inherits them from the
// thread that creates it, so lowering every existing thread (repeating until
// no new thread appears) covers the threads the Go runtime starts later.
func applyPriority(l Limits) string {
	var notes []string
	if l.OOMScoreAdj > 0 {
		adj := min(l.OOMScoreAdj, 1000)
		if err := os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(adj)), 0); err != nil {
			notes = append(notes, "oom_score_adj unchanged: "+err.Error())
		} else {
			notes = append(notes, fmt.Sprintf("oom_score_adj %d", adj))
		}
	}
	if l.Nice <= 0 && !l.Batch {
		return strings.Join(append(notes, "default CPU priority"), ", ")
	}
	done := make(map[int]bool)
	var firstErr error
	for pass := 0; pass < 8; pass++ {
		tids, err := taskIDs()
		if err != nil {
			firstErr = err
			break
		}
		fresh := 0
		for _, tid := range tids {
			if done[tid] {
				continue
			}
			done[tid] = true
			fresh++
			if l.Batch {
				var param struct{ priority int32 }
				if _, _, errno := syscall.Syscall(syscall.SYS_SCHED_SETSCHEDULER, uintptr(tid), schedBatch, uintptr(unsafe.Pointer(&param))); errno != 0 && firstErr == nil {
					firstErr = fmt.Errorf("SCHED_BATCH: %w", errno)
				}
			}
			if l.Nice > 0 {
				if err := syscall.Setpriority(syscall.PRIO_PROCESS, tid, min(l.Nice, 19)); err != nil && firstErr == nil {
					firstErr = fmt.Errorf("nice: %w", err)
				}
			}
		}
		if fresh == 0 {
			break
		}
	}
	policy := "SCHED_OTHER"
	if l.Batch {
		policy = "SCHED_BATCH"
	}
	notes = append(notes, fmt.Sprintf("nice %d %s on %d threads", l.Nice, policy, len(done)))
	if firstErr != nil {
		notes = append(notes, "partly unapplied: "+firstErr.Error())
	}
	return strings.Join(notes, ", ")
}

func taskIDs() ([]int, error) {
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return nil, err
	}
	out := make([]int, 0, len(entries))
	for _, e := range entries {
		if tid, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, tid)
		}
	}
	return out, nil
}

// peakRSSKB reads this process's VmHWM.
func peakRSSKB() int64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				v, _ := strconv.ParseInt(fields[0], 10, 64)
				return v
			}
		}
	}
	return 0
}
