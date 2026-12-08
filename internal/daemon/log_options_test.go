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
	if opts.ErrorContext != logbus.DefaultErrorContext {
		t.Fatalf("default error context = %d, want %d", opts.ErrorContext, logbus.DefaultErrorContext)
	}
	cfg.LogErrorContext = 0
	if opts := logOptions(cfg, nil); opts.ErrorContext != 0 {
		t.Fatalf("-log-error-context=0 ignored: %d", opts.ErrorContext)
	}
	cfg.LogErrorContext = logbus.DefaultErrorContext

	cfg.LogFile = "/tmp/explicit.log"
	if opts := logOptions(cfg, nil); opts.Path != cfg.LogFile {
		t.Fatalf("explicit -log-file ignored: %q", opts.Path)
	}

	cfg.LogErrorsToDisk = false
	if opts := logOptions(cfg, nil); opts.Path != "" || opts.ArchiveDir != "" {
		t.Fatalf("memory-only log still has a file: %q archive %q", opts.Path, opts.ArchiveDir)
	}
}
