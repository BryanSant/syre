package controller

import (
	"errors"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/config"
)

// REST for the blob store (docs/design/factory.md, "Blobs and artifacts"):
//
//	PUT  /api/blobs/{digest}   store the body as the blob (machine credential only); the
//	                           bytes are checked against the digest: a mismatch is 400
//	                           and nothing is kept. 201 when stored, 200 when it was there.
//	GET  /api/blobs/{digest}   the blob's bytes (machine credential, or a person's session
//	HEAD /api/blobs/{digest}   for the web app's downloads); ?name= names the download.
//
// syred itself uploads artifacts over its machine link (hub_blob.go), which every
// transport has; these endpoints serve the web app, tools and machines that reach the
// hub over HTTP.

func (s *Server) registerBlobRoutes() {
	s.mux.Handle("PUT /api/blobs/{digest}", s.requireMachine(s.handlePutBlob))
	s.mux.Handle("GET /api/blobs/{digest}", s.requireMachineOrBrowser(s.handleGetBlob))
}

// requireMachine admits a request carrying an active machine credential (any request
// with --no-auth).
func (s *Server) requireMachine(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := s.authenticateMachine(r); !ok || b.removed != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "a machine credential is required"})
			return
		}
		next(w, r)
	})
}

// requireMachineOrBrowser admits a machine credential or what requireBrowserAuth admits.
func (s *Server) requireMachineOrBrowser(next http.HandlerFunc) http.Handler {
	browser := s.requireBrowserAuth(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, isMachine := auth.ParseMachineCredential(auth.BearerToken(r)); isMachine {
			s.requireMachine(next).ServeHTTP(w, r)
			return
		}
		browser.ServeHTTP(w, r)
	})
}

// blobDigest reads the {digest} path value; false (answered) when it is not one.
func (s *Server) blobDigest(w http.ResponseWriter, r *http.Request) (blob.Store, blob.Digest, bool) {
	dg, err := blob.ParseDigest(r.PathValue("digest"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return nil, "", false
	}
	st := s.hub.BlobStore()
	if st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "this hub has no blob store"})
		return nil, "", false
	}
	return st, dg, true
}

func (s *Server) handlePutBlob(w http.ResponseWriter, r *http.Request) {
	st, dg, ok := s.blobDigest(w, r)
	if !ok {
		return
	}
	if max := s.hub.blobMax(); max > 0 && r.ContentLength > max {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the blob is larger than this hub accepts (" + humanBytes(max) + ")"})
		return
	}
	status := http.StatusCreated
	if _, err := st.Stat(r.Context(), dg); err == nil {
		status = http.StatusOK
	}
	info, err := st.Put(r.Context(), dg, r.ContentLength, r.Body)
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, blob.ErrDigestMismatch):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	case errors.Is(err, blob.ErrTooLarge) || errors.As(err, &mbe):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the blob is larger than this hub accepts"})
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.noteBlob(dg)
	writeJSON(w, status, info)
}

func (s *Server) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	st, dg, ok := s.blobDigest(w, r)
	if !ok {
		return
	}
	rc, info, err := st.Get(r.Context(), dg)
	if errors.Is(err, blob.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no blob " + string(dg)})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rc.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("ETag", `"`+string(dg)+`"`)
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("Docker-Content-Digest", string(dg))
	if name := downloadName(r.URL.Query().Get("name")); name != "" {
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	http.ServeContent(w, r, "", info.ModTime, rc)
}

// downloadName is a usable file name for a download ("" when n is not one).
func downloadName(n string) string {
	n = strings.TrimSpace(n)
	if n == "" || len(n) > 255 || strings.ContainsAny(n, "/\\\x00\r\n\"") || n == "." || n == ".." {
		return ""
	}
	return n
}

// blobsDir is where the hub keeps blobs: [blobs] dir, else next to the database ("" for
// a hub without either, such as an in-memory test hub).
func blobsDir(cfg config.ControllerConfig) string {
	if d := strings.TrimSpace(cfg.Blobs.Dir); d != "" {
		return d
	}
	if cfg.DBPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.DBPath), "blobs")
}
