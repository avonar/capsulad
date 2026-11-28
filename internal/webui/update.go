package webui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"capsulad/internal/updater"
)

func (s *Server) updateDataDir() string {
	if s.DataDir != "" {
		return s.DataDir
	}
	if v := os.Getenv("CAPSULAD_DATA_DIR"); v != "" {
		return v
	}
	return ".capsulad"
}
func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	offer, err := updater.Check(ctx, s.Conn, s.updateDataDir())
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONValue(w, http.StatusOK, map[string]any{"current": offer.Current, "latest": offer.Latest, "available": offer.Available})
}
func (s *Server) updateStatus(w http.ResponseWriter, r *http.Request) {
	status, err := updater.ReadStatus(s.updateDataDir())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONValue(w, http.StatusOK, status)
}
func (s *Server) updateApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
		Confirm bool   `json:"confirm"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || !req.Confirm || req.Version == "" {
		writeJSONError(w, http.StatusBadRequest, "provide the checked version and confirm=true")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	dir := s.updateDataDir()
	offer, err := updater.Check(ctx, s.Conn, dir)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !offer.Available || offer.Latest != req.Version {
		writeJSONError(w, http.StatusConflict, "requested version is not the currently available update; check again")
		return
	}
	status, err := updater.Start(dir, filepath.Join(dir, "run", "hal.sock"), req.Version)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, updater.ErrBusy) {
			code = http.StatusConflict
		}
		writeJSONError(w, code, err.Error())
		return
	}
	writeJSONValue(w, http.StatusAccepted, status)
}
