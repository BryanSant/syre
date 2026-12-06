// Package blobhttp is the blob domain's REST handler (docs/design/factory.md, "Blobs and
// artifacts"):
//
//	PUT  /api/blobs/{digest}   store the body as the blob (machine credential only); the
//	                           bytes are checked against the digest: a mismatch is 400
//	                           and nothing is kept. 201 when stored, 200 when it was there.
//	GET  /api/blobs/{digest}   the blob's bytes (machine credential, or a person's session
//	HEAD /api/blobs/{digest}   for the web app's downloads); ?name= names the download.
//
// syred itself uploads artifacts over its machine link (blob.Service), which every
// transport has; these endpoints serve the web app, tools and machines that reach the
// hub over HTTP. The hub mounts the routes behind the authentication each names.
package blobhttp

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/hubapi"
)

// Handler serves the blob routes.
type Handler struct {
	svc *blob.Service
	mux *http.ServeMux
}

var routes = []hubapi.Route{
	{Pattern: "PUT /api/blobs/{digest}", Access: hubapi.Machine},
	{Pattern: "GET /api/blobs/{digest}", Access: hubapi.MachineOrPerson},
}

// New returns the handler of svc's blobs.
func New(svc *blob.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	h.mux.HandleFunc(routes[0].Pattern, h.put)
	h.mux.HandleFunc(routes[1].Pattern, h.get)
	return h
}

// Routes lists the handler's routes and who may call them.
func (h *Handler) Routes() []hubapi.Route { return routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// digest reads the {digest} path value; false (answered) when it is not one.
func (h *Handler) digest(w http.ResponseWriter, r *http.Request) (blob.Store, blob.Digest, bool) {
	dg, err := blob.ParseDigest(r.PathValue("digest"))
	if err != nil {
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
		return nil, "", false
	}
	st := h.svc.Store()
	if st == nil {
		hubapi.WriteError(w, http.StatusServiceUnavailable, "this hub has no blob store")
		return nil, "", false
	}
	return st, dg, true
}

func (h *Handler) put(w http.ResponseWriter, r *http.Request) {
	st, dg, ok := h.digest(w, r)
	if !ok {
		return
	}
	if max := h.svc.MaxSize(); max > 0 && r.ContentLength > max {
		hubapi.WriteError(w, http.StatusRequestEntityTooLarge, "the blob is larger than this hub accepts ("+humanBytes(max)+")")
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
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, blob.ErrTooLarge) || errors.As(err, &mbe):
		hubapi.WriteError(w, http.StatusRequestEntityTooLarge, "the blob is larger than this hub accepts")
		return
	case err != nil:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.svc.Confirmed(dg)
	hubapi.WriteJSON(w, status, info)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	st, dg, ok := h.digest(w, r)
	if !ok {
		return
	}
	rc, info, err := st.Get(r.Context(), dg)
	if errors.Is(err, blob.ErrNotFound) {
		hubapi.WriteError(w, http.StatusNotFound, "no blob "+string(dg))
		return
	}
	if err != nil {
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rc.Close()
	hd := w.Header()
	hd.Set("Content-Type", "application/octet-stream")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("ETag", `"`+string(dg)+`"`)
	hd.Set("Cache-Control", "private, max-age=31536000, immutable")
	hd.Set("Docker-Content-Digest", string(dg))
	if name := downloadName(r.URL.Query().Get("name")); name != "" {
		hd.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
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

// humanBytes renders a size for a message ("2.0 GiB").
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
