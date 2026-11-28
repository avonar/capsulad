package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// runtimeBackup is an outside-data snapshot made before the service stops.
// Symlinks are copied as links, never followed. Special files are refused.
type runtimeBackup struct {
	path    string
	existed bool
}

func backupUpdateRuntime(dataDir, staging string) (*runtimeBackup, error) {
	src := filepath.Join(dataDir, "lib")
	info, err := os.Lstat(src)
	if os.IsNotExist(err) {
		return &runtimeBackup{}, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("runtime root %s is not a directory", src)
	}
	var total int64
	entries := 0
	err = filepath.WalkDir(src, func(path string, e fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		entries++
		if entries > bundleLimits.MaxEntries {
			return fmt.Errorf("runtime backup has too many entries")
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		switch {
		case info.IsDir(), info.Mode()&os.ModeSymlink != 0:
			return nil
		case info.Mode().IsRegular():
			if info.Size() > bundleLimits.MaxFileBytes || info.Size() > bundleLimits.MaxTotalBytes-total {
				return fmt.Errorf("runtime backup exceeds deployment limits")
			}
			total += info.Size()
			return nil
		default:
			return fmt.Errorf("unsupported runtime backup entry %s", path)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("inspect runtime backup: %w", err)
	}
	free, known, err := freeSpace(staging)
	if err != nil || !known {
		return nil, fmt.Errorf("cannot determine runtime backup free space")
	}
	if free < uint64(total)+stagingReserve {
		return nil, fmt.Errorf("runtime backup needs %s free plus %s rollback reserve", mib(uint64(total)), mib(stagingReserve))
	}
	dest := filepath.Join(staging, "runtime-backup")
	if err := copyRuntimeTree(src, dest); err != nil {
		return nil, fmt.Errorf("backup runtime: %w", err)
	}
	return &runtimeBackup{path: dest, existed: true}, nil
}

func (b *runtimeBackup) restore(dataDir string) error {
	dst := filepath.Join(dataDir, "lib")
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if !b.existed {
		return nil
	}
	return copyRuntimeTree(b.path, dst)
}

// copyRuntimeTree creates dst from scratch, checking the opened inode against
// Lstat before reading a regular file so a substituted symlink is not followed.
func copyRuntimeTree(src, dst string) error {
	type dirMode struct {
		path string
		mode fs.FileMode
	}
	var dirs []dirMode
	var total int64
	entries := 0
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		entries++
		if entries > bundleLimits.MaxEntries {
			return fmt.Errorf("runtime tree has too many entries")
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case info.IsDir():
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			dirs = append(dirs, dirMode{target, info.Mode().Perm()})
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			if info.Size() > bundleLimits.MaxFileBytes || info.Size() > bundleLimits.MaxTotalBytes-total {
				return fmt.Errorf("runtime tree exceeds deployment limits")
			}
			total += info.Size()
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			opened, err := in.Stat()
			if err != nil || !os.SameFile(info, opened) {
				in.Close()
				return fmt.Errorf("runtime file changed during backup: %s", path)
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err != nil {
				in.Close()
				return err
			}
			n, err := io.Copy(out, io.LimitReader(in, info.Size()+1))
			if err == nil && n != info.Size() {
				err = fmt.Errorf("runtime file changed during backup: %s", path)
			}
			if err == nil {
				err = out.Chmod(info.Mode().Perm())
			}
			if closeErr := out.Close(); err == nil {
				err = closeErr
			}
			if closeErr := in.Close(); err == nil {
				err = closeErr
			}
			return err
		default:
			return fmt.Errorf("unsupported runtime entry %s", path)
		}
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i].path, dirs[i].mode); err != nil {
			return err
		}
	}
	return nil
}
