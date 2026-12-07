// Package registryhttp serves the hub's OCI registry (internal/registry) over the OCI
// Distribution Specification v1.1 at /v2/ on the hub's own listener
// (docs/design/registry.md): the version check, blobs (HEAD, GET with ranges, DELETE),
// monolithic and chunked uploads with cross-repository mounts, manifests by tag or
// digest (HEAD, GET, PUT, DELETE), tag lists and the catalog with n/last pagination, and
// the referrers API. Errors are the spec's JSON error bodies with its codes.
//
// Who the caller is comes from the hubapi.Authenticator the hub supplies (HTTP Basic,
// the password being a token the hub knows, or a bearer); a 401 carries a Basic
// challenge, so `docker login` and podman ask for a user name and password. There is no
// token service: Basic on every request is what Docker's clients send to a registry
// that asks for it.
package registryhttp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/registry"
)

// Prefix is where the registry is on the hub.
const Prefix = "/v2/"

// Handler is the Distribution API handler.
type Handler struct {
	svc    *registry.Service
	auth   hubapi.Authenticator
	logger *slog.Logger
}

// New returns the handler of svc's repositories.
func New(svc *registry.Service, auth hubapi.Authenticator, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{svc: svc, auth: auth, logger: logger}
}

// route is a request's place in the API.
type route struct {
	kind routeKind
	name string // the repository
	ref  string // a digest, a tag or an upload id
}

// routeKind is which endpoint a path names.
type routeKind int

const (
	routeBase routeKind = iota
	routeCatalog
	routeBlob
	routeUploads // …/blobs/uploads/
	routeUpload  // …/blobs/uploads/<id>
	routeManifest
	routeTags
	routeReferrers
	routeUnknown
)

// parseRoute reads a path below /v2/. A repository name may have any number of
// components, so the endpoint is found from the end.
func parseRoute(p string) route {
	rest, ok := strings.CutPrefix(p, Prefix)
	if !ok {
		return route{kind: routeUnknown}
	}
	switch rest {
	case "":
		return route{kind: routeBase}
	case "_catalog":
		return route{kind: routeCatalog}
	}
	segs := strings.Split(rest, "/")
	n := len(segs)
	name := func(k int) string { return strings.Join(segs[:n-k], "/") }
	switch {
	case n >= 4 && segs[n-3] == "blobs" && segs[n-2] == "uploads":
		if segs[n-1] == "" {
			return route{kind: routeUploads, name: name(3)}
		}
		return route{kind: routeUpload, name: name(3), ref: segs[n-1]}
	case n >= 3 && segs[n-2] == "tags" && segs[n-1] == "list":
		return route{kind: routeTags, name: name(2)}
	case n >= 3 && segs[n-2] == "manifests":
		return route{kind: routeManifest, name: name(2), ref: segs[n-1]}
	case n >= 3 && segs[n-2] == "blobs":
		return route{kind: routeBlob, name: name(2), ref: segs[n-1]}
	case n >= 3 && segs[n-2] == "referrers":
		return route{kind: routeReferrers, name: name(2), ref: segs[n-1]}
	}
	return route{kind: routeUnknown}
}

// action is what a request does.
func action(method string) registry.Action {
	switch method {
	case http.MethodGet, http.MethodHead:
		return registry.Pull
	case http.MethodDelete:
		return registry.Delete
	}
	return registry.Push
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	rt := parseRoute(r.URL.EscapedPath())
	if rt.kind == routeUnknown {
		h.fail(w, r, &registry.Error{Code: registry.CodeNameInvalid, Message: "not an endpoint of the OCI Distribution API: " + r.URL.Path})
		return
	}
	if crossSite(r) {
		// No registry client sends a browser's Origin: a page on another site must not
		// push or delete with credentials a browser remembers for the hub.
		h.fail(w, r, fmt.Errorf("%w: a cross-site browser request", registry.ErrForbidden))
		return
	}
	p, err := h.auth.Principal(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	act := action(r.Method)
	if rt.kind == routeUpload && r.Method == http.MethodDelete {
		act = registry.Push // cancelling one's own upload
	}
	if err := registry.Authorize(p, act); err != nil {
		h.fail(w, r, err)
		return
	}
	switch rt.kind {
	case routeBase:
		h.only(w, r, []string{http.MethodGet, http.MethodHead}, func() {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, "{}") // the client hung up
			}
		})
	case routeCatalog:
		h.only(w, r, []string{http.MethodGet}, func() { h.catalog(w, r) })
	case routeBlob:
		h.blob(w, r, rt)
	case routeUploads:
		h.only(w, r, []string{http.MethodPost}, func() { h.startUpload(w, r, rt) })
	case routeUpload:
		h.upload(w, r, rt)
	case routeManifest:
		h.manifest(w, r, rt)
	case routeTags:
		h.only(w, r, []string{http.MethodGet}, func() { h.tags(w, r, rt) })
	case routeReferrers:
		h.only(w, r, []string{http.MethodGet}, func() { h.referrers(w, r, rt) })
	case routeUnknown:
	}
}

// crossSite reports a browser request from another site.
func crossSite(r *http.Request) bool {
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Site")) {
	case "cross-site", "same-site":
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	return err != nil || !strings.EqualFold(u.Host, r.Host)
}

// only runs fn for the allowed methods and answers 405 otherwise.
func (h *Handler) only(w http.ResponseWriter, r *http.Request, methods []string, fn func()) {
	for _, m := range methods {
		if r.Method == m {
			fn()
			return
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	h.fail(w, r, &registry.Error{Code: registry.CodeUnsupported, Message: r.Method + " is not supported here"})
}

// --- blobs ------------------------------------------------------------------------

func blobURL(name, digest string) string  { return Prefix + name + "/blobs/" + digest }
func uploadURL(name, id string) string    { return Prefix + name + "/blobs/uploads/" + id }
func manifestURL(name, ref string) string { return Prefix + name + "/manifests/" + ref }

func (h *Handler) blob(w http.ResponseWriter, r *http.Request, rt route) {
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		rc, info, err := h.svc.OpenBlob(r.Context(), rt.name, rt.ref)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", string(info.Digest))
		w.Header().Set("ETag", `"`+string(info.Digest)+`"`)
		w.Header().Set("Cache-Control", "max-age=31536000")
		http.ServeContent(w, r, "", info.ModTime, rc)
	case http.MethodDelete:
		if err := h.svc.DeleteBlob(r.Context(), rt.name, rt.ref); err != nil {
			h.fail(w, r, err)
			return
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusAccepted)
	default:
		h.only(w, r, []string{http.MethodGet, http.MethodHead, http.MethodDelete}, nil)
	}
}

// startUpload serves POST …/blobs/uploads/: a mount (?mount=&from=), a whole blob in
// one request (?digest=), or a new upload session.
func (h *Handler) startUpload(w http.ResponseWriter, r *http.Request, rt route) {
	q := r.URL.Query()
	if mount, from := q.Get("mount"), q.Get("from"); mount != "" && from != "" {
		ok, err := h.svc.Mount(r.Context(), rt.name, mount, from)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		if ok {
			created(w, blobURL(rt.name, mount), mount)
			return
		}
	}
	if digest := q.Get("digest"); digest != "" {
		if err := h.svc.PutBlob(r.Context(), rt.name, digest, r.ContentLength, r.Body); err != nil {
			h.fail(w, r, err)
			return
		}
		created(w, blobURL(rt.name, digest), digest)
		return
	}
	st, err := h.svc.StartUpload(r.Context(), rt.name)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	accepted(w, st)
}

// created answers 201 for a stored blob.
func created(w http.ResponseWriter, location, digest string) {
	w.Header().Set("Location", location)
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// uploadHeaders are where an upload is.
func uploadHeaders(w http.ResponseWriter, st registry.UploadState) {
	w.Header().Set("Location", uploadURL(st.Name, st.ID))
	w.Header().Set("Docker-Upload-UUID", st.ID)
	// "0-0" for nothing received, as registries say it (a Range cannot be empty).
	w.Header().Set("Range", fmt.Sprintf("0-%d", max(0, st.Offset-1)))
	w.Header().Set("Content-Length", "0")
}

func accepted(w http.ResponseWriter, st registry.UploadState) {
	uploadHeaders(w, st)
	w.WriteHeader(http.StatusAccepted)
}

// contentRange reads a chunk's Content-Range ("<start>-<end>", inclusive; -1 when the
// request has none) and checks it against Content-Length.
func contentRange(r *http.Request) (int64, error) {
	h := strings.TrimSpace(r.Header.Get("Content-Range"))
	if h == "" {
		return -1, nil
	}
	h = strings.TrimPrefix(strings.TrimPrefix(h, "bytes "), "bytes=")
	a, b, ok := strings.Cut(h, "-")
	start, err1 := strconv.ParseInt(a, 10, 64)
	end, err2 := strconv.ParseInt(b, 10, 64)
	if !ok || err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, fmt.Errorf("%w: %w", registry.ErrOutOfOrder, &registry.Error{Code: registry.CodeBlobUploadInvalid, Message: "bad Content-Range " + h})
	}
	if r.ContentLength >= 0 && r.ContentLength != end-start+1 {
		return 0, fmt.Errorf("%w: %w", registry.ErrOutOfOrder, &registry.Error{Code: registry.CodeBlobUploadInvalid,
			Message: fmt.Sprintf("Content-Range %s is not the %d bytes sent", h, r.ContentLength)})
	}
	return start, nil
}

// upload serves an upload session's URL.
func (h *Handler) upload(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		st, err := h.svc.UploadStatus(ctx, rt.name, rt.ref)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		uploadHeaders(w, st)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch:
		start, err := contentRange(r)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		st, err := h.svc.AppendUpload(ctx, rt.name, rt.ref, start, r.Body)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		accepted(w, st)
	case http.MethodPut:
		digest := r.URL.Query().Get("digest")
		if digest == "" {
			h.fail(w, r, &registry.Error{Code: registry.CodeDigestInvalid, Message: "closing an upload takes ?digest="})
			return
		}
		start, err := contentRange(r)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		body := io.Reader(r.Body)
		if start >= 0 {
			if _, err := h.svc.AppendUpload(ctx, rt.name, rt.ref, start, r.Body); err != nil {
				h.fail(w, r, err)
				return
			}
			body = http.NoBody
		}
		if err := h.svc.FinishUpload(ctx, rt.name, rt.ref, digest, body); err != nil {
			h.fail(w, r, err)
			return
		}
		created(w, blobURL(rt.name, digest), digest)
	case http.MethodDelete:
		if err := h.svc.CancelUpload(ctx, rt.name, rt.ref); err != nil {
			h.fail(w, r, err)
			return
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusNoContent)
	default:
		h.only(w, r, []string{http.MethodGet, http.MethodPatch, http.MethodPut, http.MethodDelete}, nil)
	}
}

// --- manifests --------------------------------------------------------------------

func (h *Handler) manifest(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		m, rc, err := h.svc.GetManifest(ctx, rt.name, rt.ref)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", m.MediaType)
		w.Header().Set("Docker-Content-Digest", string(m.Digest))
		w.Header().Set("ETag", `"`+string(m.Digest)+`"`)
		w.Header().Set("Content-Length", strconv.FormatInt(m.Size, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			if _, err := io.Copy(w, rc); err != nil {
				h.logger.Debug("registry: sending a manifest failed", "digest", m.Digest, "err", err)
			}
		}
	case http.MethodPut:
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, oci.MaxManifestSize))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				h.fail(w, r, fmt.Errorf("%w: %w", registry.ErrTooLarge, &registry.Error{Code: registry.CodeSizeInvalid,
					Message: fmt.Sprintf("a manifest is at most %d bytes", oci.MaxManifestSize)}))
				return
			}
			h.fail(w, r, err)
			return
		}
		m, err := h.svc.PutManifest(ctx, rt.name, rt.ref, r.Header.Get("Content-Type"), body)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		w.Header().Set("Location", manifestURL(rt.name, string(m.Digest)))
		w.Header().Set("Docker-Content-Digest", string(m.Digest))
		if m.Subject != "" {
			w.Header().Set("OCI-Subject", string(m.Subject))
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusCreated)
	case http.MethodDelete:
		if err := h.svc.DeleteManifest(ctx, rt.name, rt.ref); err != nil {
			h.fail(w, r, err)
			return
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusAccepted)
	default:
		h.only(w, r, []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete}, nil)
	}
}

// --- listings ---------------------------------------------------------------------

// page reads ?n= (-1 when absent) and ?last=.
func page(r *http.Request) (int, string, error) {
	q := r.URL.Query()
	n := -1
	if s := q.Get("n"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			return 0, "", &registry.Error{Code: registry.CodeUnsupported, Message: "n is a count"}
		}
		n = v
	}
	return n, q.Get("last"), nil
}

// nextLink sets the Link header of a page that has a next one.
func nextLink(w http.ResponseWriter, path string, n int, last string) {
	q := url.Values{"n": {strconv.Itoa(n)}, "last": {last}}
	w.Header().Set("Link", fmt.Sprintf(`<%s?%s>; rel="next"`, path, q.Encode()))
}

func (h *Handler) tags(w http.ResponseWriter, r *http.Request, rt route) {
	n, last, err := page(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	tags, more, err := h.svc.Tags(r.Context(), rt.name, last, n)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if more && len(tags) > 0 {
		nextLink(w, Prefix+rt.name+"/tags/list", n, tags[len(tags)-1])
	}
	writeJSON(w, "application/json", struct {
		Name string   `json:"name"`
		Tags []string `json:"tags"`
	}{rt.name, tags})
}

func (h *Handler) catalog(w http.ResponseWriter, r *http.Request) {
	n, last, err := page(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	names, more, err := h.svc.Catalog(r.Context(), last, n)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if names == nil {
		names = []string{}
	}
	if more && len(names) > 0 {
		nextLink(w, Prefix+"_catalog", n, names[len(names)-1])
	}
	writeJSON(w, "application/json", struct {
		Repositories []string `json:"repositories"`
	}{names})
}

func (h *Handler) referrers(w http.ResponseWriter, r *http.Request, rt route) {
	at := r.URL.Query().Get("artifactType")
	ds, err := h.svc.Referrers(r.Context(), rt.name, rt.ref, at)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if at != "" {
		w.Header().Set("OCI-Filters-Applied", "artifactType")
	}
	writeJSON(w, oci.MediaTypeImageIndex, oci.Index{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex, Manifests: ds})
}

func writeJSON(w http.ResponseWriter, contentType string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b) // the client hung up
}

// --- errors -----------------------------------------------------------------------

// status is the HTTP status of a spec error code.
func status(c registry.ErrorCode) int {
	switch c {
	case registry.CodeBlobUnknown, registry.CodeBlobUploadUnknown, registry.CodeManifestUnknown, registry.CodeNameUnknown:
		return http.StatusNotFound
	case registry.CodeBlobUploadInvalid, registry.CodeDigestInvalid, registry.CodeManifestBlobUnknown, registry.CodeManifestInvalid,
		registry.CodeNameInvalid, registry.CodeSizeInvalid:
		return http.StatusBadRequest
	case registry.CodeUnauthorized:
		return http.StatusUnauthorized
	case registry.CodeDenied:
		return http.StatusForbidden
	case registry.CodeUnsupported:
		return http.StatusMethodNotAllowed
	case registry.CodeTooManyRequests:
		return http.StatusTooManyRequests
	}
	return http.StatusInternalServerError
}

// fail answers err as the spec's error body.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var e *registry.Error
	code, st := registry.CodeUnsupported, http.StatusInternalServerError
	msg := "internal error"
	switch {
	case errors.Is(err, hubapi.ErrUnauthorized):
		w.Header().Set("WWW-Authenticate", `Basic realm="Syre", charset="UTF-8"`)
		code, st, msg = registry.CodeUnauthorized, http.StatusUnauthorized, "authentication required: a Syre token as the password"
	case errors.Is(err, registry.ErrForbidden):
		code, st, msg = registry.CodeDenied, http.StatusForbidden, err.Error()
	case errors.As(err, &e):
		code, st, msg = e.Code, status(e.Code), e.Message
		switch {
		case errors.Is(err, registry.ErrOutOfOrder):
			st = http.StatusRequestedRangeNotSatisfiable
		case errors.Is(err, registry.ErrTooLarge):
			st = http.StatusRequestEntityTooLarge
		}
	case errors.Is(err, context.Canceled):
		// The client went away.
	default:
		h.logger.Warn("registry request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	}
	type detail struct {
		Code    registry.ErrorCode `json:"code"`
		Message string             `json:"message"`
		Detail  any                `json:"detail"`
	}
	b, merr := json.Marshal(struct {
		Errors []detail `json:"errors"`
	}{[]detail{{Code: code, Message: msg}}})
	if merr != nil {
		http.Error(w, msg, st)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(st)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b) // the client hung up
	}
}
