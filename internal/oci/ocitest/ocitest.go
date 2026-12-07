// Package ocitest is an in-memory OCI registry for tests: enough of the Distribution API
// for Syre's client to push and pull (blobs in one PUT or PATCH chunks, manifests by tag
// or digest), signing in as the external registries do: the Docker token protocol
// (GHCR, Docker Hub, GAR: a 401 with a Bearer challenge, a token service that takes
// Basic and hands out tokens for a scope that expire) or plain Basic (ECR).
package ocitest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// Options say how the registry signs clients in.
type Options struct {
	// Username and Password are the one credential it takes (none: anonymous pulls and
	// pushes, still through the token service unless Basic).
	Username, Password string
	// Basic: the registry asks for Basic on every request (ECR) instead of a bearer token.
	Basic bool
	// TokenLife is how long a token lives (0: an hour); a request with an expired token
	// gets the challenge again.
	TokenLife time.Duration
}

// Registry is the running registry.
type Registry struct {
	Server *httptest.Server
	opts   Options

	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string]manifest // "<repo>@<digest>"
	tags      map[string]string   // "<repo>:<tag>" → digest
	uploads   map[string][]byte
	tokens    map[string]token
	// Issued counts the tokens handed out; Scopes the scopes asked for.
	Issued int
	Scopes []string
	n      int
}

type manifest struct {
	mediaType string
	body      []byte
}

type token struct {
	scope   string
	expires time.Time
}

// New starts a registry; it stops with the test.
func New(t testing.TB, opts Options) *Registry {
	r := &Registry{opts: opts, blobs: map[string][]byte{}, manifests: map[string]manifest{}, tags: map[string]string{},
		uploads: map[string][]byte{}, tokens: map[string]token{}}
	r.Server = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.Server.Close)
	return r
}

// Host is the registry's host:port (a loopback address: Syre's client speaks plain HTTP).
func (r *Registry) Host() string {
	u, _ := url.Parse(r.Server.URL) //nolint:errcheck // httptest's URL always parses
	return u.Host
}

// Has reports whether repo holds a manifest tagged tag, and its digest.
func (r *Registry) Has(repo, tag string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.tags[repo+":"+tag]
	return d, ok
}

// Put stores a blob (as a push would), returning its digest.
func (r *Registry) Put(b []byte) string {
	d := digest(b)
	r.mu.Lock()
	r.blobs[d] = b
	r.mu.Unlock()
	return d
}

// PutManifest stores a manifest in repo under tag ("" none), returning its digest.
func (r *Registry) PutManifest(repo, tag, mediaType string, body []byte) string {
	d := digest(body)
	r.mu.Lock()
	r.manifests[repo+"@"+d] = manifest{mediaType: mediaType, body: body}
	if tag != "" {
		r.tags[repo+":"+tag] = d
	}
	r.mu.Unlock()
	return d
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (r *Registry) serve(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/token" {
		r.token(w, req)
		return
	}
	if !strings.HasPrefix(req.URL.Path, "/v2/") {
		http.NotFound(w, req)
		return
	}
	rest := strings.TrimPrefix(req.URL.Path, "/v2/")
	repo, kind, ref := split(rest)
	action := "pull"
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		action = "push"
	}
	if !r.authorized(w, req, repo, action) {
		return
	}
	switch kind {
	case "":
		w.WriteHeader(http.StatusOK)
	case "blobs":
		r.blob(w, req, ref)
	case "uploads":
		r.upload(w, req, repo, ref)
	case "manifests":
		r.manifest(w, req, repo, ref)
	default:
		http.NotFound(w, req)
	}
}

// split reads "<repo>/blobs/<digest>", "<repo>/blobs/uploads/<id>", "<repo>/manifests/<ref>".
func split(rest string) (repo, kind, ref string) {
	if rest == "" {
		return "", "", ""
	}
	if i := strings.Index(rest, "/blobs/uploads/"); i >= 0 {
		return rest[:i], "uploads", rest[i+len("/blobs/uploads/"):]
	}
	for _, k := range []string{"blobs", "manifests"} {
		if i := strings.LastIndex(rest, "/"+k+"/"); i >= 0 {
			return rest[:i], k, rest[i+len(k)+2:]
		}
	}
	return rest, "?", ""
}

// authorized checks the request's credential, or answers the challenge.
func (r *Registry) authorized(w http.ResponseWriter, req *http.Request, repo, action string) bool {
	if r.opts.Basic {
		if u, p, ok := req.BasicAuth(); ok && u == r.opts.Username && p == r.opts.Password {
			return true
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="ocitest"`)
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	auth := req.Header.Get("Authorization")
	if tok, ok := strings.CutPrefix(auth, "Bearer "); ok {
		r.mu.Lock()
		t, found := r.tokens[tok]
		r.mu.Unlock()
		if found && time.Now().Before(t.expires) && (repo == "" || covers(t.scope, repo, action)) {
			return true
		}
	}
	scope := ""
	if repo != "" {
		scope = fmt.Sprintf(`,scope="repository:%s:%s"`, repo, map[string]string{"pull": "pull", "push": "pull,push"}[action])
	}
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="ocitest"%s`, r.Server.URL, scope))
	w.WriteHeader(http.StatusUnauthorized)
	return false
}

// covers reports whether the scopes granted ("repository:a:pull repository:b:pull,push")
// allow action on repo.
func covers(granted, repo, action string) bool {
	for _, s := range strings.Fields(granted) {
		parts := strings.Split(s, ":")
		if len(parts) == 3 && parts[0] == "repository" && parts[1] == repo && strings.Contains(parts[2], action) {
			return true
		}
	}
	return false
}

func (r *Registry) token(w http.ResponseWriter, req *http.Request) {
	if r.opts.Username != "" {
		if u, p, ok := req.BasicAuth(); !ok || u != r.opts.Username || p != r.opts.Password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	life := r.opts.TokenLife
	if life <= 0 {
		life = time.Hour
	}
	scope := strings.Join(req.URL.Query()["scope"], " ")
	r.mu.Lock()
	r.n++
	r.Issued++
	r.Scopes = append(r.Scopes, scope)
	tok := fmt.Sprintf("tok-%d", r.n)
	r.tokens[tok] = token{scope: scope, expires: time.Now().Add(life)}
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_in": int(life.Seconds())}) //nolint:errcheck // a test server's answer
}

func (r *Registry) blob(w http.ResponseWriter, req *http.Request, d string) {
	r.mu.Lock()
	b, ok := r.blobs[d]
	r.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.Header().Set("Docker-Content-Digest", d)
	if req.Method == http.MethodGet {
		_, _ = w.Write(b) //nolint:errcheck // a test server's answer
	}
}

func (r *Registry) upload(w http.ResponseWriter, req *http.Request, repo, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch req.Method {
	case http.MethodPost:
		r.n++
		id = fmt.Sprintf("u%d", r.n)
		r.uploads[id] = nil
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
		w.Header().Set("Range", "0-0")
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPatch:
		b, _ := io.ReadAll(req.Body) //nolint:errcheck // a short body is the client's problem
		r.uploads[id] = append(r.uploads[id], b...)
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
		w.Header().Set("Range", fmt.Sprintf("0-%d", len(r.uploads[id])-1))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		b, _ := io.ReadAll(req.Body) //nolint:errcheck // a short body is the client's problem
		all := append(r.uploads[id], b...)
		d := req.URL.Query().Get("digest")
		if digest(all) != d {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		delete(r.uploads, id)
		r.blobs[d] = all
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (r *Registry) manifest(w http.ResponseWriter, req *http.Request, repo, ref string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.Method == http.MethodPut {
		b, _ := io.ReadAll(req.Body) //nolint:errcheck // a short body is the client's problem
		d := digest(b)
		r.manifests[repo+"@"+d] = manifest{mediaType: req.Header.Get("Content-Type"), body: b}
		if !strings.HasPrefix(ref, "sha256:") {
			r.tags[repo+":"+ref] = d
		}
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusCreated)
		return
	}
	d := ref
	if !strings.HasPrefix(ref, "sha256:") {
		d = r.tags[repo+":"+ref]
	}
	m, ok := r.manifests[repo+"@"+d]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", m.mediaType)
	w.Header().Set("Content-Length", fmt.Sprint(len(m.body)))
	w.Header().Set("Docker-Content-Digest", d)
	if req.Method == http.MethodGet {
		_, _ = w.Write(m.body) //nolint:errcheck // a test server's answer
	}
}
