package main

import (
	"context"
	"errors"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"capsulad/internal/backend/rockchip"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// runFatCal is the Fat Capsula-only administrative calibration entry point.
func runFatCal(args []string, jsonOut bool) error {
	_ = jsonOut
	fs := flag.NewFlagSet("platform fatcal", flag.ContinueOnError)
	ledDir := fs.String("led-dir", "/sys/class/leds", "LED class directory (Fat public sysfs)")
	switchDev := fs.String("switch-device", "/dev/input/event1", "EV_SW device for the microphone switch")
	brightness := fs.Int("brightness", 128, "per-channel brightness, 0-255 (bounded)")
	dwell := fs.Duration("dwell", 1200*time.Millisecond, "dwell per channel")
	gap := fs.Duration("gap", 400*time.Millisecond, "blank gap per channel")
	total := fs.Duration("total", 0, "overall duration cap (default 2m for LED modes; 0 is unlimited for switch-only)")
	switchOnly := fs.Bool("switch", false, "only read EV_SW raw values, no LED writes")
	ledOnly := fs.Bool("leds", false, "only sweep LEDs, no switch reads")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if *brightness < 0 || *brightness > 255 {
		return fmt.Errorf("-brightness %d out of range 0-255", *brightness)
	}
	if *dwell <= 0 || *gap < 0 {
		return fmt.Errorf("invalid timing: dwell=%s gap=%s", *dwell, *gap)
	}
	// LED takeover modes must finish within a conservative window so the
	// watchdog feeder (5 min) can be restarted in time.
	if !*switchOnly {
		if *total == 0 {
			*total = 2 * time.Minute
		}
		if *total < 0 || *total > 2*time.Minute {
			return fmt.Errorf("-total %s out of range 1s..2m for LED modes", *total)
		}
	}

	if err := guardFatStockAt(""); err != nil {
		return err
	}
	if !*switchOnly {
		if err := guardExclusiveOwnershipAt("/proc"); err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *total > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *total)
		defer cancel()
	}
	if !*switchOnly {
		if err := sweepFatLEDs(*ledDir, *brightness, *dwell, *gap, 0, ctx.Done()); err != nil {
			return err
		}
	}
	if !*ledOnly {
		return readFatSwitch(*switchDev, 0, ctx.Done())
	}
	return nil
}

func guardFatStockAt(rootPrefix string) error {
	return rockchip.BoardCompatible("fat-capsula-stock", rootPrefix)
}

func guardExclusiveOwnershipAt(procRoot string) error {
	procs, err := listProcCmdlines(procRoot)
	if err != nil {
		return fmt.Errorf("inspect processes: %w", err)
	}
	var blockers []string
	for _, p := range procs {
		name := strings.ToLower(p.cmdline)
		if name == "capsulad" || name == "voice-agent" || name == "sysmon" {
			blockers = append(blockers, name+" ("+p.pid+")")
		}
	}
	if len(blockers) > 0 {
		return fmt.Errorf("exclusive output ownership required; running: %s. Stop them through the documented safe handoff window; this tool never stops services or the watchdog", strings.Join(blockers, ", "))
	}
	return nil
}

func listProcCmdlines(procRoot string) ([]procInfo, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	self := fmt.Sprintf("%d", os.Getpid())
	var out []procInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !isNumeric(name) {
			continue
		}
		if name == self {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(procRoot, name, "comm"))
		if err != nil {
			continue
		}
		out = append(out, procInfo{pid: name, cmdline: strings.TrimSpace(string(comm))})
	}
	return out, nil
}
type procInfo struct {
	pid     string
	cmdline string
}
func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func sweepFatLEDs(ledDir string, brightness int, dwell, gap time.Duration, total time.Duration, cancel <-chan struct{}) (err error) {
	defer func() {
		if berr := blankFatLEDs(ledDir, 39); berr != nil {
			if err == nil {
				err = berr
			} else {
				err = fmt.Errorf("%v; cleanup: %w", err, berr)
			}
		}
	}()
	start := time.Now()
	for ch := 1; ch <= 39; ch++ {
		select {
		case <-cancel:
			return fmt.Errorf("cancelled")
		default:
		}
		if total > 0 && time.Since(start) > total {
			return fmt.Errorf("duration cap exceeded")
		}
		if berr := blankFatLEDs(ledDir, 39); berr != nil {
			return fmt.Errorf("blank: %w", berr)
		}
		triggerPath := filepath.Join(ledDir, fmt.Sprintf("led%d", ch), "trigger")
		if terr := os.WriteFile(triggerPath, []byte("none\n"), 0o644); terr != nil {
			return fmt.Errorf("channel %d trigger: %w", ch, terr)
		}
		brightnessPath := filepath.Join(ledDir, fmt.Sprintf("led%d", ch), "brightness")
		if werr := os.WriteFile(brightnessPath, []byte(fmt.Sprintf("%d\n", brightness)), 0o644); werr != nil {
			return fmt.Errorf("channel %d: %w", ch, werr)
		}
		fmt.Printf("channel %d on (brightness %d)\n", ch, brightness)
		select {
		case <-time.After(dwell):
		case <-cancel:
			return fmt.Errorf("cancelled")
		}
		if werr := os.WriteFile(brightnessPath, []byte("0\n"), 0o644); werr != nil {
			return fmt.Errorf("channel %d clear: %w", ch, werr)
		}
		select {
		case <-time.After(gap):
		case <-cancel:
			return fmt.Errorf("cancelled")
		}
	}
	return nil
}

func blankFatLEDs(ledDir string, count int) error {
	var errs []error
	for i := 1; i <= count; i++ {
		p := filepath.Join(ledDir, fmt.Sprintf("led%d", i), "brightness")
		if err := os.WriteFile(p, []byte("0\n"), 0o644); err != nil {
			errs = append(errs, fmt.Errorf("led%d: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

func readFatSwitch(dev string, total time.Duration, cancel <-chan struct{}) error {
	f, err := os.Open(dev)
	if err != nil {
		return fmt.Errorf("open %s: %w", dev, err)
	}
	defer f.Close()

	readState := func() (uint64, error) {
		var buf [8]byte
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0x8008451b, uintptr(unsafe.Pointer(&buf[0])))
		if errno != 0 {
			return 0, errno
		}
		return binary.LittleEndian.Uint64(buf[:]), nil
	}

	initial, err := readState()
	if err != nil {
		return fmt.Errorf("EVIOCGSW initial: %w", err)
	}
	fmt.Printf("initial EV_SW raw: 0x%x (bit 4 SW_MICROPHONE_INSERT = %d)\n", initial, (initial>>4)&1)
	fmt.Println("Toggle the switch; raw changes are reported. Ctrl-C to stop.")

	last := initial
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	start := time.Now()
	for {
		if total > 0 && time.Since(start) > total {
			return nil
		}
		select {
		case <-cancel:
			return nil
		case <-ticker.C:
			cur, err := readState()
			if err != nil {
				fmt.Fprintf(os.Stderr, "EVIOCGSW: %v\n", err)
				continue
			}
			if cur != last {
				fmt.Printf("changed EV_SW raw: 0x%x (bit4=%d)\n", cur, (cur>>4)&1)
				last = cur
			}
		}
	}
}
