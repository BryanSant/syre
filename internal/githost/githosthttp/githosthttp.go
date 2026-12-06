// Package githosthttp serves the hub's hosted repos over git's smart HTTP protocol
// (docs/design/githost.md): GET <repo>/info/refs?service=git-upload-pack|git-receive-pack
// and POST <repo>/git-upload-pack|git-receive-pack, under /git/<project>/<repo>.git, on
// the hub's own listener. It drives the installed git with --stateless-rpc, streaming
// both ways, takes gzip request bodies, and passes the client's Git-Protocol header on
// (protocol v2). Who the caller is comes from an Authenticator the hub supplies, from
// HTTP Basic (git's credential helpers: the password is the token) or a bearer token;
// a browser session never authenticates a git request.
package githosthttp

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/githost"
)

// Prefix is where the hosted repos are on the hub.
const Prefix = "/git/"

// Authenticator says who a git request is from. It returns an error wrapping
// githost.ErrUnauthorized for a request without a credential, or with one the hub does
// not know.
type Authenticator interface {
	Principal(r *http.Request) (githost.Principal, error)
}

// Handler is the smart HTTP handler.
type Handler struct {
	svc    *githost.Service
	auth   Authenticator
	logger *slog.Logger
	mux    *http.ServeMux
}

// New returns the handler of svc's repos.
func New(svc *githost.Service, auth Authenticator, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{svc: svc, auth: auth, logger: logger, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /git/{project}/{repo}/info/refs", h.infoRefs)
	h.mux.HandleFunc("POST /git/{project}/{repo}/{service}", h.rpc)
	return h
}

// Patterns are the patterns the hub mounts the handler at.
func (h *Handler) Patterns() []string { return []string{Prefix} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	h.mux.ServeHTTP(w, r)
}

// noCache keeps proxies and clients from caching git's answers.
func noCache(w http.ResponseWriter) {
	w.Header().Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

// session authenticates the request and finds its repo; false when it answered.
func (h *Handler) session(w http.ResponseWriter, r *http.Request, svc githost.GitService) (githost.Session, bool) {
	p, err := h.auth.Principal(r)
	if err != nil {
		h.fail(w, r, err)
		return githost.Session{}, false
	}
	if err := githost.Authorize(p, svc); err != nil {
		h.fail(w, r, err)
		return githost.Session{}, false
	}
	repo, err := h.svc.Resolve(r.Context(), r.PathValue("project"), r.PathValue("repo"))
	if err != nil {
		h.fail(w, r, err)
		return githost.Session{}, false
	}
	return githost.Session{Principal: p, Repo: repo, Service: svc, Stateless: true, Protocol: r.Header.Get("Git-Protocol")}, true
}

// infoRefs serves GET info/refs?service=…: the refs advertisement.
func (h *Handler) infoRefs(w http.ResponseWriter, r *http.Request) {
	svc, err := githost.ParseGitService(r.URL.Query().Get("service"))
	if err != nil {
		// The dumb protocol: not served.
		http.Error(w, "only git's smart HTTP protocol is served", http.StatusForbidden)
		return
	}
	sess, ok := h.session(w, r, svc)
	if !ok {
		return
	}
	sess.Advertise = true
	w.Header().Set("Content-Type", "application/x-"+string(svc)+"-advertisement")
	// Protocol v2 answers with capabilities only; v0/v1 clients expect the service line.
	if !strings.Contains(sess.Protocol, "version=2") {
		w.WriteHeader(http.StatusOK)
		if _, err := io.WriteString(w, pktLine("# service="+string(svc)+"\n")+"0000"); err != nil {
			return
		}
	}
	sess.Stdin, sess.Stdout = http.NoBody, flushWriter{w}
	if err := h.svc.Serve(r.Context(), sess); err != nil {
		h.logger.Warn("git advertisement failed", "service", svc, "repo_id", sess.Repo.RepoID, "err", err)
	}
}

// rpc serves POST git-upload-pack / git-receive-pack.
func (h *Handler) rpc(w http.ResponseWriter, r *http.Request) {
	svc, err := githost.ParseGitService(r.PathValue("service"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/x-"+string(svc)+"-request" {
		http.Error(w, "unexpected Content-Type "+ct, http.StatusUnsupportedMediaType)
		return
	}
	sess, ok := h.session(w, r, svc)
	if !ok {
		return
	}
	body := io.Reader(r.Body)
	if max := h.svc.Config().MaxRequestBytes; max > 0 {
		body = http.MaxBytesReader(w, r.Body, max)
	}
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(body)
		if err != nil {
			http.Error(w, "bad gzip body", http.StatusBadRequest)
			return
		}
		defer zr.Close()
		body = zr
		if max := h.svc.Config().MaxRequestBytes; max > 0 {
			// The limit is on what git reads, whatever the compression.
			body = &limitedReader{r: zr, left: max}
		}
	}
	w.Header().Set("Content-Type", "application/x-"+string(svc)+"-result")
	w.WriteHeader(http.StatusOK)
	sess.Stdin, sess.Stdout = body, flushWriter{w}
	if err := h.svc.Serve(r.Context(), sess); err != nil {
		h.logger.Warn("git request failed", "service", svc, "repo_id", sess.Repo.RepoID, "by", sess.Principal.Name, "err", err)
	}
}

// fail answers an error: 401 asks git for a credential, 403 refuses, 404 hides.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, githost.ErrUnauthorized):
		w.Header().Set("WWW-Authenticate", `Basic realm="Syre", charset="UTF-8"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
	case errors.Is(err, githost.ErrForbidden):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, githost.ErrNotFound), errors.Is(err, githost.ErrInvalid):
		http.Error(w, fmt.Sprintf("no hosted repo %s/%s", r.PathValue("project"), r.PathValue("repo")), http.StatusNotFound)
	default:
		h.logger.Warn("git request failed", "path", r.URL.Path, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// pktLine frames s as one git pkt-line.
func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// flushWriter flushes after every write, so git's progress and packs stream.
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// limitedReader fails once more than left bytes were read.
type limitedReader struct {
	r    io.Reader
	left int64
}

// errTooLarge: a request body over [git] max_request_mb.
var errTooLarge = errors.New("the request is larger than the hub accepts ([git] max_request_mb)")

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		var b [1]byte
		if n, err := l.r.Read(b[:]); n == 0 {
			return 0, err
		}
		return 0, errTooLarge
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}
