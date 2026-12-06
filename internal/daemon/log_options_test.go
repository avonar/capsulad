package daemon

import (
	"path/filepath"
	"testing"

	"capsulad/internal/logbus"
)

func TestLogOptionsPersistOnlyErrorsByDefault(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DataDir = "/data/capsulad"
	cfg.LogArchiveDir = "/tmp/capsulad-logs"
	opts := logOptions(cfg, nil)
	if opts.Path != filepath.Join(cfg.DataDir, "capsulad.log") || opts.ArchiveDir != cfg.LogArchiveDir {
		t.Fatalf("default log file = %q archive %q", opts.Path, opts.ArchiveDir)
	}
	if opts.FileMinLevel != logbus.Error {
		t.Fatalf("default file level = %v, want ERROR", opts.FileMinLevel)
	}

	cfg.LogFile = "/tmp/explicit.log"
	if opts := logOptions(cfg, nil); opts.Path != cfg.LogFile {
		t.Fatalf("explicit -log-file ignored: %q", opts.Path)
	}

	cfg.LogErrorsToDisk = false
	if opts := logOptions(cfg, nil); opts.Path != "" || opts.ArchiveDir != "" {
		t.Fatalf("memory-only log still has a file: %q archive %q", opts.Path, opts.ArchiveDir)
	}
}
