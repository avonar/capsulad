package webui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"capsulad/internal/artifact"
	"capsulad/internal/firstparty"
	"capsulad/internal/version"
)

func (s *Server) officialCatalogClient() appCatalogClient {
	if s.catalogClient != nil {
		return s.catalogClient
	}
	if s.CatalogFixtureDir != "" {
		return firstparty.NewLocalClient(s.CatalogFixtureDir)
	}
	return firstparty.NewClient()
}

// catalogPlatform is the release slug the catalog is queried for. A fixture
// run pins a supported slug while the daemon still uses the simulator backend.
func (s *Server) catalogPlatform() string {
	if s.CatalogPlatform != "" {
		return s.CatalogPlatform
	}
	return s.Platform
}

func writeCatalogError(w http.ResponseWriter, err error) {
	if errors.Is(err, firstparty.ErrUnavailable) {
		writeJSONError(w, http.StatusNotFound, "The official app catalog is not available for this device")
		return
	}
	if errors.Is(err, firstparty.ErrIncompatible) {
		writeJSONError(w, http.StatusConflict, "The official app catalog requires a newer core version")
		return
	}
	writeJSONError(w, http.StatusBadGateway, "Unable to load the official app catalog")
}

// appCatalog exposes only compatible, official offers; URLs and digests never
// originate in the browser. A fresh catalog is fetched again at confirmation.
func (s *Server) appCatalog(w http.ResponseWriter, r *http.Request) {
	offers, err := s.officialCatalogClient().Apps(r.Context(), s.catalogPlatform(), version.Version)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	type entry struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Version   string `json:"version"`
		Token     string `json:"token"`
		Installed string `json:"installed"`
		State     string `json:"state"`
	}
	items := make([]entry, 0, len(offers))
	for _, offer := range offers {
		e := entry{ID: offer.ID, Name: offer.Name, Version: offer.Version, Token: offer.File.SHA256(), State: "available"}
		if s.Apps != nil {
			if app, ok := s.Apps.Get(offer.ID); ok {
				e.Installed = app.Manifest.Version
				cmp, err := firstparty.CompareVersions(offer.Version, e.Installed)
				if err != nil || cmp <= 0 {
					e.State = "installed"
				} else {
					e.State = "update"
				}
			}
		}
		items = append(items, e)
	}
	writeJSONValue(w, http.StatusOK, items)
}

func (s *Server) installCatalogApp(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(packageUploadReadBudget))
	var req struct {
		ID                        string `json:"id"`
		Version                   string `json:"version"`
		Token                     string `json:"token"`
		ConfirmedUnattestedSHA256 string `json:"confirmed_unattested_sha256"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.ID == "" || req.Version == "" || req.Token == "" {
		writeJSONError(w, http.StatusBadRequest, "Expected an app ID, confirmed version and offer token")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "Expected a single catalog request")
		return
	}
	client := s.officialCatalogClient()
	offers, err := client.Apps(r.Context(), s.catalogPlatform(), version.Version)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	for _, offer := range offers {
		if offer.ID != req.ID || offer.Version != req.Version || offer.File.SHA256() != req.Token {
			continue
		}
		if offer.File.Size() <= 0 || offer.File.Size() > artifact.MaxArchiveBytes {
			writeJSONError(w, http.StatusBadRequest, "Official package exceeds the archive limit")
			return
		}
		if s.InstallOfficial == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "Official installation is unavailable")
			return
		}
		if !s.catalogInstallMu.TryLock() {
			writeJSONError(w, http.StatusConflict, "Another official package installation is in progress")
			return
		}
		defer s.catalogInstallMu.Unlock()
		f, err := os.CreateTemp("", "capsulad-app-*.tar.gz")
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "Unable to stage the official package")
			return
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if err := client.Download(r.Context(), offer.File, f); err != nil {
			writeJSONError(w, http.StatusBadGateway, "Official package download or verification failed")
			return
		}
		if _, err := f.Seek(0, 0); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "Unable to read the official package")
			return
		}
		res, err := s.InstallOfficial(r.Context(), f, offer.ID, offer.Version,
			strings.TrimSpace(req.ConfirmedUnattestedSHA256))
		if err != nil {
			s.writePackageError(w, err)
			return
		}
		writePackageResult(w, res)
		return
	}
	writeJSONError(w, http.StatusConflict, "The confirmed offer is no longer available; refresh the catalog")
}
