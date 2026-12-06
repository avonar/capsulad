package webui

import (
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

// distFS is the independently built Vue SPA (web/), embedded compressed: the
// reviewable bundle in dist/ is produced by `make web`, and distgz/ is derived
// from it by `go generate` (see gendist). Each file is stored either as
// NAME.gz or, when gzip would not help (fonts), as NAME. It contains only
// static assets; all data arrives over /ws or the small session API.
//
//go:generate go run ./gendist
//go:embed all:distgz
var distFS embed.FS

const distRoot = "distgz"

// distFile is one served SPA file.
type distFile struct {
	stored      string // path inside distFS
	gzipped     bool
	size        int64 // decoded size
	contentType string
}

type distIndex map[string]distFile // keyed by the served, slash-relative name

// loadDist indexes the embedded bundle. Content types are derived exactly as
// http.FileServer did for the uncompressed tree: by extension, else by
// sniffing the first 512 decoded bytes.
func loadDist() (distIndex, error) {
	index := distIndex{}
	err := fs.WalkDir(distFS, distRoot, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		f := distFile{stored: name}
		served := strings.TrimPrefix(name, distRoot+"/")
		if strings.HasSuffix(served, ".gz") {
			served = strings.TrimSuffix(served, ".gz")
			f.gzipped = true
		}
		file, err := distFS.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		body := file.(io.ReadSeeker) // embed files are seekable
		stored, err := body.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}
		f.size = stored
		if f.gzipped {
			// ISIZE: decoded length mod 2^32; every bundle file is far below that.
			var trailer [4]byte
			if stored < 18 {
				return fmt.Errorf("%s: truncated gzip member", name)
			}
			if _, err := body.Seek(-4, io.SeekEnd); err != nil {
				return err
			}
			if _, err := io.ReadFull(body, trailer[:]); err != nil {
				return err
			}
			f.size = int64(binary.LittleEndian.Uint32(trailer[:]))
		}
		f.contentType = mime.TypeByExtension(path.Ext(served))
		if f.contentType == "" {
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				return err
			}
			var src io.Reader = body
			if f.gzipped {
				zr, err := gzip.NewReader(body)
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				src = zr
			}
			head := make([]byte, 512)
			n, err := io.ReadFull(src, head)
			if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
				return fmt.Errorf("%s: %w", name, err)
			}
			f.contentType = http.DetectContentType(head[:n])
		}
		index[served] = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	if _, ok := index["index.html"]; !ok {
		return nil, fmt.Errorf("index.html is missing")
	}
	return index, nil
}

func (s *Server) static() http.Handler {
	index, err := loadDist()
	if err != nil {
		panic("webui: embedded SPA: " + err.Error())
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// http.FileServer redirected an explicit /index.html to the root.
		if r.URL.Path == "/index.html" {
			target := "./"
			if q := r.URL.RawQuery; q != "" {
				target += "?" + q
			}
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Location", target)
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" {
			name = "index.html"
		}
		f, ok := index[name]
		if !ok {
			// Unknown paths are SPA routes: serve the shell so a deep link works.
			// Like before, the shell is a plain 200 without range handling.
			f = index["index.html"]
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			serveDistFile(w, r, f, false)
			return
		}
		if strings.HasPrefix(name, "assets/") {
			// Vite fingerprints asset names; they never change.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.Header().Set("Content-Type", f.contentType)
		serveDistFile(w, r, f, true)
	})
}

// serveDistFile writes one bundle file. A stored-gzip file goes out as-is
// with Content-Encoding: gzip when the client accepts it, and is decoded on
// the fly for the rare client that does not, so only one copy is embedded.
// ranges selects http.ServeContent semantics (Range, HEAD, Content-Length),
// which the static files had under http.FileServer.
func serveDistFile(w http.ResponseWriter, r *http.Request, f distFile, ranges bool) {
	file, err := distFS.Open(f.stored)
	if err != nil {
		http.Error(w, "SPA unavailable", http.StatusInternalServerError)
		return
	}
	defer file.Close()
	body := file.(io.ReadSeeker) // embed files are seekable
	if f.gzipped {
		w.Header().Add("Vary", "Accept-Encoding")
	}
	if !f.gzipped || acceptsGzip(r.Header.Values("Accept-Encoding")) {
		if f.gzipped {
			w.Header().Set("Content-Encoding", "gzip")
		}
		if ranges {
			http.ServeContent(w, r, "", time.Time{}, body)
			return
		}
		size, _ := body.Seek(0, io.SeekEnd)
		_, _ = body.Seek(0, io.SeekStart)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, body)
		}
		return
	}
	zr, err := gzip.NewReader(body)
	if err != nil {
		http.Error(w, "SPA unavailable", http.StatusInternalServerError)
		return
	}
	if ranges && r.Header.Get("Range") != "" {
		// A range over the decoded representation needs it seekable; only an
		// identity-only client asking for a range pays for one decoded copy.
		decoded, err := io.ReadAll(zr)
		if err != nil {
			http.Error(w, "SPA unavailable", http.StatusInternalServerError)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(decoded))
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(f.size, 10))
	if ranges {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, zr)
}

// acceptsGzip reports whether an Accept-Encoding field admits gzip: an
// explicit gzip or x-gzip coding, or "*", with a non-zero q-value. An absent
// header means identity only.
func acceptsGzip(values []string) bool {
	gzipQ, starQ := -1.0, -1.0
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			coding, params, _ := strings.Cut(strings.TrimSpace(part), ";")
			coding = strings.ToLower(strings.TrimSpace(coding))
			q := 1.0
			for _, p := range strings.Split(params, ";") {
				k, val, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					parsed, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
					if err != nil || parsed < 0 {
						parsed = 0
					}
					q = parsed
				}
			}
			switch coding {
			case "gzip", "x-gzip":
				if q > gzipQ {
					gzipQ = q
				}
			case "*":
				if q > starQ {
					starQ = q
				}
			}
		}
	}
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	return starQ > 0
}
