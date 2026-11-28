package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// legacyMigration represents the old stock layout, not an alternative install
// destination. An alias keeps the stopped daemon's feeder paths reachable
// until the next service takes the watchdog. Neither feeder is killed.
type legacyMigration struct {
	root, hook, stockHook, stockSupervisor string
	moved                                  bool
	btctl                                  *activation
}

func inspectLegacyMigration(root, dataDir, initScript, stockInitDir string) (*legacyMigration, error) {
	for _, p := range []string{dataDir, initScript, filepath.Join(root, "boot", "disabled")} {
		if _, err := os.Lstat(p); err == nil {
			return nil, fmt.Errorf("cannot migrate: %s already exists; no files will be merged or overwritten", p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	for _, p := range []string{root, filepath.Join(root, "run"), filepath.Join(root, "vendor-init")} {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("cannot migrate: %s must be a real directory", p)
		}
	}
	m := &legacyMigration{
		root:            root,
		hook:            filepath.Join(filepath.Dir(initScript), "S99btctl.sh"),
		stockHook:       filepath.Join(stockInitDir, "S99btctl.sh"),
		stockSupervisor: filepath.Join(stockInitDir, "S99sysmon.sh"),
	}
	legacy, err := readMigrationScript(m.hook)
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(legacy, []byte("DIR="+root+"\n")) || !bytes.Contains(legacy, []byte("CAPSULAD=$DIR/capsulad\n")) {
		return nil, fmt.Errorf("cannot migrate: %s is not the recognised legacy capsulad service", m.hook)
	}
	if err := requireBootService(m.hook); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(filepath.Join(root, daemonBinaryName)); err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("cannot migrate: %s has no installed capsulad executable", root)
	}
	for _, p := range []string{m.stockHook, m.stockSupervisor} {
		body, err := readMigrationScript(p)
		if err != nil {
			return nil, err
		}
		if bytes.Contains(bytes.ToLower(body), []byte("capsulad")) || bytes.Contains(body, []byte("capsdemo")) {
			return nil, fmt.Errorf("cannot migrate: %s is not an original stock hook", p)
		}
	}
	saved := filepath.Join(root, "vendor-init", "S99sysmon.sh")
	if _, err := os.Lstat(saved); !errors.Is(err, fs.ErrNotExist) {
		body, readErr := readMigrationScript(saved)
		if readErr != nil {
			return nil, readErr
		}
		if bytes.Contains(bytes.ToLower(body), []byte("capsulad")) || bytes.Contains(body, []byte("capsdemo")) {
			return nil, fmt.Errorf("cannot migrate: %s is not an original vendor supervisor", saved)
		}
	}
	return m, nil
}

func readMigrationScript(p string) ([]byte, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, fmt.Errorf("inspect migration hook %s: %w", p, err)
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return nil, fmt.Errorf("cannot migrate: %s is not a regular init script", p)
	}
	if err := validateShellScript(p); err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// moveMigrationRoot moves the directory on /data without duplicating the
// installed daemon or disturbing the watchdog feeder's open descriptor.
func moveMigrationRoot(from, to string) (moved bool, err error) {
	if _, err := os.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fs.ErrExist
		}
		return false, fmt.Errorf("move legacy data to %s: %w", to, err)
	}
	if err := os.Rename(from, to); err != nil {
		return false, err
	}
	if err := os.Symlink(to, from); err != nil {
		if undo := os.Rename(to, from); undo != nil {
			return true, fmt.Errorf("create watchdog path %s: %w; reversing the move failed: %v", from, err, undo)
		}
		return false, fmt.Errorf("create watchdog path %s: %w", from, err)
	}
	return true, nil
}

func removeMigrationAlias(link, target string) error {
	got, err := os.Readlink(link)
	if err != nil {
		return err
	}
	if got != target {
		return fmt.Errorf("%s points to %s, not %s", link, got, target)
	}
	return os.Remove(link)
}

func (d *deployment) previousDataDir() string {
	if d.legacy != nil {
		return d.legacy.root
	}
	return d.dataDir
}

func (d *deployment) previousBootService() (hook, data string) {
	if d.legacy != nil {
		return d.legacy.hook, d.legacy.root
	}
	return d.initScript, d.dataDir
}

func (d *deployment) stopFailedMigration() error {
	err := stopViaBootService(d.initScript, d.dataDir)
	if err == nil {
		err = waitDaemonStoppedFn(d.socket, filepath.Join(d.dataDir, "run", daemonPIDName), 2*time.Second)
	}
	if err != nil {
		d.keepStaging = true
		return fmt.Errorf("cannot safely roll back migration: %w; backups retained", err)
	}
	return nil
}

func (d *deployment) rollbackLegacy(cause error) error {
	m := d.legacy
	failed := func(err error) error {
		d.keepStaging = true
		return fmt.Errorf("%w; legacy migration rollback incomplete: %v", cause, err)
	}
	if m.moved {
		if err := removeMigrationAlias(m.root, d.dataDir); err != nil {
			return failed(err)
		}
		moved, err := moveMigrationRoot(d.dataDir, m.root)
		if err != nil {
			if !moved {
				err = errors.Join(err, os.Symlink(d.dataDir, m.root))
			}
			return failed(err)
		}
	}
	if err := runBootService(m.hook, "start", m.root, bootServiceTimeout); err != nil {
		return failed(err)
	}
	if err := waitDaemonHealthy(filepath.Join(m.root, daemonBinaryName), resolveSocket(m.root, ""), d.timeout); err != nil {
		return failed(err)
	}
	if m.moved {
		if err := removeMigrationAlias(d.dataDir, m.root); err != nil {
			return failed(err)
		}
	}
	return fmt.Errorf("deployment failed; the previous legacy install was restored and is healthy: %w", cause)
}
