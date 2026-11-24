package webui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"

	"capsulad/internal/bootrestart"
	"path/filepath"
	"time"
)

// restartDaemon is an administrator-only, detached daemon restart. It returns
// before the daemon shuts down; the browser reconnects through its normal
// mechanisms. Repeat or ineligible requests are rejected.
func (s *Server) restartDaemon(w http.ResponseWriter, r *http.Request) {
	s.restartMu.Lock()
	if s.restartPending {
		s.restartMu.Unlock()
		writeJSONError(w, http.StatusConflict, "a daemon restart is already pending")
		return
	}
	s.restartPending = true
	s.restartMu.Unlock()

	dataDir := s.DataDir
	if dataDir == "" {
		dataDir = os.Getenv("CAPSULAD_DATA_DIR")
	}
	if dataDir == "" {
		dataDir = ".capsulad"
	}
	if !bootrestart.IsManagedPlatform(s.Platform) {
		s.clearRestartPending()
		writeJSONError(w, http.StatusBadRequest, "this target is not a managed service install")
		return
	}
	initScript := bootrestart.InitScriptForPlatform(s.Platform)
	if err := bootrestart.Eligible(dataDir, initScript); err != nil {
		s.clearRestartPending()
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	exe, err := os.Executable()
	if err != nil {
		s.clearRestartPending()
		writeJSONError(w, http.StatusInternalServerError, "cannot locate the daemon executable")
		return
	}
	logPath := filepath.Join(dataDir, "restart.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		s.clearRestartPending()
		writeJSONError(w, http.StatusInternalServerError, "cannot open the restart log")
		return
	}
	cmd := exec.Command(exe, "restart", "-data-dir", dataDir, "-platform", s.Platform)
	cmd.Env = append(os.Environ(), "CAPSULAD_DATA_DIR="+dataDir)
	cmd.Stdout = f
	cmd.Stderr = f
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		f.Close()
		s.clearRestartPending()
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("could not start the restart helper: %v", err))
		return
	}
	// Do not wait: the helper must outlive this daemon.
	go func() { _ = cmd.Wait(); f.Close() }()
	// Clear pending after a window so a failed restart can be retried.
	go func() {
		time.Sleep(60 * time.Second)
		s.clearRestartPending()
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"message": "restart requested",
	})
}

func (s *Server) clearRestartPending() {
	s.restartMu.Lock()
	s.restartPending = false
	s.restartMu.Unlock()
}
