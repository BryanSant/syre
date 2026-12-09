package oci

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/blob"
)

// Credential is how a client signs in to one registry: a user name and password (or
// token as the password, as the hub takes it), or a bearer token used as it is.
type Credential struct {
	Username string
	Password string
	// Token is a bearer token sent as it is (no token exchange).
	Token string
}

// String names the credential without its password or token (fmt, logs).
func (c Credential) String() string {
	switch {
	case c.Token != "":
		return "oci.Credential{token}"
	case c.Username != "" || c.Password != "":
		return "oci.Credential{user " + c.Username + "}"
	}
	return "oci.Credential{}"
}

// GoString is String (%#v).
func (c Credential) GoString() string { return c.String() }

// CredentialSource gives the credential for a registry host ("hub.example:8420",
// "ghcr.io"). ok is false for a registry to use anonymously. The hub's credential is
// one source; F8 adds one per external registry (GHCR, Docker Hub, ECR, GAR), which
// differ only in how they get a token.
type CredentialSource interface {
	Credential(ctx context.Context, registry string) (cred Credential, ok bool, err error)
}

// Credentials is a CredentialSource from a fixed map of registry host to credential.
type Credentials map[string]Credential

// Credential returns the map's entry for registry.
func (c Credentials) Credential(_ context.Context, registry string) (Credential, bool, error) {
	cr, ok := c[registry]
	return cr, ok, nil
}

// Client speaks the OCI Distribution API to any registry. Its zero value works
// (anonymous, http.DefaultClient, plain HTTP for loopback registries only). A Client is
// safe for concurrent use; it keeps each registry's tokens between calls.
type Client struct {
	// HTTP sends the requests (nil: http.DefaultClient).
	HTTP *http.Client
	// Credentials signs in (nil: anonymous).
	Credentials CredentialSource
	// PlainHTTP says a registry is spoken to over http:// (nil: localhost and loopback
	// addresses only). Inside the fleet syred uses the scheme of the hub's URL.
	PlainHTTP func(registry string) bool
	// ChunkSize is the largest upload request (0: DefaultChunkSize). A blob up to this
	// size goes in one PUT; a larger one in PATCH chunks of this size, each resumable.
	ChunkSize int64
	// Parallel is how many blobs a push or pull moves at once (0: DefaultParallel).
	Parallel int
	// UserAgent is sent with every request ("" : "syre-oci").
	UserAgent string

	mu   sync.Mutex
	auth map[string]*hostAuth // registry → how it signs in
}

const (
	// DefaultChunkSize is the upload chunk size: 8 MiB in memory per blob in flight.
	DefaultChunkSize = 8 << 20
	// DefaultParallel is how many blobs move at once.
	DefaultParallel = 4
	// attempts bounds the tries of one chunk or one download (each resumed where the
	// last stopped).
	attempts = 4
)

// hostAuth is what a registry's challenges taught the client.
type hostAuth struct {
	basic  bool              // the registry takes Basic
	tokens map[string]string // bearer tokens by scope
}

// Error is a registry's error answer: its status and the spec's error codes.
type Error struct {
	Method string
	URL    string
	Status int
	Errors []ErrorDetail
}

// ErrorDetail is one entry of a registry's {"errors": [...]} body.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Detail  any    `json:"detail,omitempty"`
}

func (e *Error) Error() string {
	s := fmt.Sprintf("%s %s: %d %s", e.Method, e.URL, e.Status, http.StatusText(e.Status))
	for _, d := range e.Errors {
		s += fmt.Sprintf("; %s: %s", d.Code, d.Message)
	}
	return s
}

// Is makes a 404 match ErrNotFound.
func (e *Error) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

// HasCode reports whether the registry answered with the spec error code.
func (e *Error) HasCode(code string) bool {
	return slices.ContainsFunc(e.Errors, func(d ErrorDetail) bool { return d.Code == code })
}

// ErrUnauthorized: the registry wants a credential the client has not got, or refused
// the one it has.
var ErrUnauthorized = errors.New("the registry refused the credential (or none was given)")

func (c *Client) http() *http.Client { return cmp.Or(c.HTTP, defaultHTTP) }

// defaultHTTP talks to registries when the Client has no HTTP client: no overall timeout
// (a layer may take long to move), but a registry that stops answering does not hold a
// pull or push forever.
var defaultHTTP = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 2 * time.Minute
	return &http.Client{Transport: tr}
}()

func (c *Client) chunkSize() int64 { return cmp.Or(c.ChunkSize, DefaultChunkSize) }

func (c *Client) parallel() int { return max(1, cmp.Or(c.Parallel, DefaultParallel)) }

// base is the registry's URL ("https://host:port").
func (c *Client) base(registry string) string {
	plain := isLoopback(registry)
	if c.PlainHTTP != nil {
		plain = c.PlainHTTP(registry)
	}
	if plain {
		return "http://" + registry
	}
	return "https://" + APIHost(registry)
}

// DockerHub is Docker Hub's registry name in references ("docker.io/library/postgres");
// its API is at registry-1.docker.io. Credentials are looked up by the name.
const DockerHub = "docker.io"

// APIHost is the host a registry's API answers on: Docker Hub's names (docker.io,
// index.docker.io) are registry-1.docker.io; every other registry is its own name.
func APIHost(registry string) string {
	switch registry {
	case DockerHub, "index.docker.io":
		return "registry-1.docker.io"
	}
	return registry
}

func isLoopback(registry string) bool {
	host := registry
	if h, _, err := net.SplitHostPort(registry); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func (c *Client) hostAuth(registry string) *hostAuth {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.auth == nil {
		c.auth = map[string]*hostAuth{}
	}
	a, ok := c.auth[registry]
	if !ok {
		a = &hostAuth{tokens: map[string]string{}}
		c.auth[registry] = a
	}
	return a
}

// request is one call: its body is in memory so it can be sent again after a challenge.
type request struct {
	method string
	url    string
	header http.Header
	body   []byte
	// scope is the token scope the call needs ("repository:x:pull,push").
	scope string
}

// do sends r to registry, signing in as its challenge asks (once), and returns the
// response, whatever its status.
func (c *Client) do(ctx context.Context, registry string, r request) (*http.Response, error) {
	a := c.hostAuth(registry)
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, r.method, r.url, bytes.NewReader(r.body))
		if err != nil {
			return nil, err
		}
		if r.body == nil {
			req.Body, req.ContentLength = http.NoBody, 0
		}
		maps(req.Header, r.header)
		req.Header.Set("User-Agent", cmp.Or(c.UserAgent, "syre-oci"))
		if err := c.sign(ctx, registry, a, r.scope, req); err != nil {
			return nil, err
		}
		resp, err := c.http().Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized || try > 0 {
			return resp, nil
		}
		challenge := resp.Header.Values("WWW-Authenticate")
		drain(resp)
		if err := c.answer(ctx, registry, a, r.scope, challenge, req.Header.Get("Authorization") != ""); err != nil {
			return nil, err
		}
	}
}

func maps(dst, src http.Header) {
	for k, v := range src {
		dst[k] = slices.Clone(v)
	}
}

// drain reads what is left of a response so its connection is reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // best effort: only for reuse
	_ = resp.Body.Close()                                         // the body was read or is abandoned
}

// sign sets the Authorization header from what the registry taught the client.
func (c *Client) sign(ctx context.Context, registry string, a *hostAuth, scope string, req *http.Request) error {
	c.mu.Lock()
	basic, token := a.basic, a.tokens[scope]
	c.mu.Unlock()
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
	if !basic {
		return nil
	}
	cred, ok, err := c.credential(ctx, registry)
	if err != nil || !ok {
		return err
	}
	if cred.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cred.Token)
		return nil
	}
	req.SetBasicAuth(cred.Username, cred.Password)
	return nil
}

func (c *Client) credential(ctx context.Context, registry string) (Credential, bool, error) {
	if c.Credentials == nil {
		return Credential{}, false, nil
	}
	return c.Credentials.Credential(ctx, registry)
}

// answer learns from a 401's challenge: Basic (sign every request), or Bearer (get a
// token for the scope from the realm, with the credential when there is one). signed
// says the refused request carried a credential already.
func (c *Client) answer(ctx context.Context, registry string, a *hostAuth, scope string, challenges []string, signed bool) error {
	for _, ch := range challenges {
		scheme, params := parseChallenge(ch)
		switch strings.ToLower(scheme) {
		case "basic":
			if _, ok, err := c.credential(ctx, registry); err != nil || !ok {
				return cmp.Or(err, fmt.Errorf("%w: %s asks for a user name and password", ErrUnauthorized, registry))
			}
			c.mu.Lock()
			a.basic = true
			c.mu.Unlock()
			if signed {
				return fmt.Errorf("%w: %s refused the credential", ErrUnauthorized, registry)
			}
			return nil
		case "bearer":
			tok, _, err := c.fetchToken(ctx, registry, params, scope)
			if err != nil {
				return err
			}
			c.mu.Lock()
			a.tokens[scope] = tok
			c.mu.Unlock()
			return nil
		}
	}
	return fmt.Errorf("%w: %s answered 401 with no challenge Syre can answer (%q)", ErrUnauthorized, registry, challenges)
}

// fetchToken gets a bearer token from a challenge's realm (the Docker token protocol),
// and how long it lives (0: the token service did not say).
func (c *Client) fetchToken(ctx context.Context, registry string, params map[string]string, scope string) (string, time.Duration, error) {
	realm := params["realm"]
	if realm == "" {
		return "", 0, fmt.Errorf("%w: %s's bearer challenge has no realm", ErrUnauthorized, registry)
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", 0, fmt.Errorf("%w: realm %q: %w", ErrUnauthorized, realm, err)
	}
	q := u.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	for _, s := range strings.Fields(cmp.Or(params["scope"], scope)) {
		q.Add("scope", s)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", 0, err
	}
	cred, ok, err := c.credential(ctx, registry)
	if err != nil {
		return "", 0, err
	}
	if ok {
		if cred.Token != "" {
			return cred.Token, 0, nil
		}
		req.SetBasicAuth(cred.Username, cred.Password)
	}
	req.Header.Set("User-Agent", cmp.Or(c.UserAgent, "syre-oci"))
	resp, err := c.http().Do(req)
	if err != nil {
		return "", 0, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("%w: the token service %s answered %d", ErrUnauthorized, u.Host, resp.StatusCode)
	}
	var out struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	b, err := readAllMax(resp.Body, 1<<20)
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	if err != nil {
		return "", 0, fmt.Errorf("the token service %s: %w", u.Host, err)
	}
	if tok := cmp.Or(out.Token, out.AccessToken); tok != "" {
		return tok, time.Duration(max(0, out.ExpiresIn)) * time.Second, nil
	}
	return "", 0, fmt.Errorf("%w: the token service %s sent no token", ErrUnauthorized, u.Host)
}

// DefaultTokenLife is how long a bearer token lives when its token service does not say
// (the Docker token protocol's default).
const DefaultTokenLife = 60 * time.Second

// PullCredential is the narrowest credential that pulls ref, for handing to another
// client (a deploy target) instead of the credential this client signs in with: for a
// registry that asks for a bearer token, a token for ref's repository with pull access
// only, minted now with the client's credential, and when it expires; for a registry
// that takes Basic, the client's own credential (expires zero: the source decides).
// ok is false when the registry serves ref with no credential. Nothing is cached.
func (c *Client) PullCredential(ctx context.Context, ref Reference) (Credential, time.Time, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.repoURL(ref, "manifests/"+ref.Ref()), nil)
	if err != nil {
		return Credential{}, time.Time{}, false, err
	}
	req.Header.Set("Accept", acceptManifests)
	req.Header.Set("User-Agent", cmp.Or(c.UserAgent, "syre-oci"))
	resp, err := c.http().Do(req)
	if err != nil {
		return Credential{}, time.Time{}, false, err
	}
	drain(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		return Credential{}, time.Time{}, false, nil
	case http.StatusUnauthorized:
	default:
		return Credential{}, time.Time{}, false, failure(resp)
	}
	challenges := resp.Header.Values("WWW-Authenticate")
	for _, ch := range challenges {
		scheme, params := parseChallenge(ch)
		switch strings.ToLower(scheme) {
		case "bearer":
			// The repository's pull scope, whatever scope the challenge names.
			delete(params, "scope")
			tok, life, err := c.fetchToken(ctx, ref.Registry, params, pullScope(ref.Repository))
			if err != nil {
				return Credential{}, time.Time{}, false, err
			}
			return Credential{Token: tok}, time.Now().Add(cmp.Or(life, DefaultTokenLife)), true, nil
		case "basic":
			cred, ok, err := c.credential(ctx, ref.Registry)
			if err != nil {
				return Credential{}, time.Time{}, false, err
			}
			if !ok {
				return Credential{}, time.Time{}, false, fmt.Errorf("%w: %s asks for a user name and password", ErrUnauthorized, ref.Registry)
			}
			return cred, time.Time{}, true, nil
		}
	}
	return Credential{}, time.Time{}, false, fmt.Errorf("%w: %s answered 401 with no challenge Syre can answer (%q)", ErrUnauthorized, ref.Registry, challenges)
}

// parseChallenge reads `Bearer realm="…",service="…",scope="…"`.
func parseChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	params := map[string]string{}
	for rest = strings.TrimSpace(rest); rest != ""; {
		key, after, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		key = strings.ToLower(strings.TrimSpace(key))
		after = strings.TrimSpace(after)
		var val string
		if strings.HasPrefix(after, `"`) {
			end := 1
			for end < len(after) && after[end] != '"' {
				if after[end] == '\\' {
					end++
				}
				end++
			}
			val = strings.ReplaceAll(after[1:min(end, len(after))], `\"`, `"`)
			rest = after[min(end+1, len(after)):]
		} else {
			val, rest, _ = strings.Cut(after, ",")
		}
		params[key] = val
		rest = strings.TrimLeft(strings.TrimSpace(rest), ",")
		rest = strings.TrimSpace(rest)
	}
	return scheme, params
}

// failure reads an unsuccessful response into an *Error (closing it).
func failure(resp *http.Response) error {
	defer drain(resp)
	e := &Error{Method: resp.Request.Method, URL: resp.Request.URL.Redacted(), Status: resp.StatusCode}
	if b, err := readAllMax(resp.Body, 64<<10); err == nil && len(b) > 0 {
		var body struct {
			Errors []ErrorDetail `json:"errors"`
		}
		if json.Unmarshal(b, &body) == nil {
			e.Errors = body.Errors
		}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: %w", ErrUnauthorized, e)
	}
	return e
}

func pullScope(repo string) string { return "repository:" + repo + ":pull" }
func pushScope(repo string) string { return "repository:" + repo + ":pull,push" }

func (c *Client) repoURL(r Reference, rest string) string {
	return c.base(r.Registry) + "/v2/" + r.Repository + "/" + rest
}

// Ping checks the registry speaks the Distribution API (GET /v2/), signing in.
func (c *Client) Ping(ctx context.Context, registry string) error {
	resp, err := c.do(ctx, registry, request{method: http.MethodGet, url: c.base(registry) + "/v2/"})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return failure(resp)
	}
	drain(resp)
	return nil
}

// acceptManifests is the Accept header of a manifest request.
var acceptManifests = strings.Join(ManifestMediaTypes, ", ")

// GetManifest fetches the manifest ref names (its digest, else its tag) and checks it:
// against the reference's digest, and against the digest the registry says it has.
func (c *Client) GetManifest(ctx context.Context, ref Reference) (Descriptor, []byte, error) {
	resp, err := c.do(ctx, ref.Registry, request{method: http.MethodGet, url: c.repoURL(ref, "manifests/"+ref.Ref()),
		header: http.Header{"Accept": {acceptManifests}}, scope: pullScope(ref.Repository)})
	if err != nil {
		return Descriptor{}, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return Descriptor{}, nil, failure(resp)
	}
	defer drain(resp)
	body, err := readAllMax(resp.Body, MaxManifestSize)
	if err != nil {
		return Descriptor{}, nil, fmt.Errorf("manifest %s: %w", ref, err)
	}
	d := Descriptor{MediaType: mediaTypeOf(resp.Header.Get("Content-Type")), Digest: blob.DigestOf(body), Size: int64(len(body))}
	if ref.Digest != "" && d.Digest != ref.Digest {
		return Descriptor{}, nil, fmt.Errorf("%w: manifest %s is %s", blob.ErrDigestMismatch, ref, d.Digest)
	}
	if h := resp.Header.Get("Docker-Content-Digest"); h != "" && blob.Digest(h) != d.Digest {
		return Descriptor{}, nil, fmt.Errorf("%w: manifest %s: the registry says %s, the bytes are %s", blob.ErrDigestMismatch, ref, h, d.Digest)
	}
	if _, ok := KindOf(d.MediaType); !ok {
		// A registry that does not echo the type: the body's own field says it.
		p, err := ParseManifest("", body)
		if err != nil {
			return Descriptor{}, nil, fmt.Errorf("manifest %s: %w", ref, err)
		}
		d.MediaType = p.MediaType
	}
	return d, body, nil
}

func mediaTypeOf(contentType string) string {
	mt, _, _ := strings.Cut(contentType, ";")
	return strings.TrimSpace(mt)
}

// Resolve is the descriptor of the manifest ref names (HEAD, without its body).
func (c *Client) Resolve(ctx context.Context, ref Reference) (Descriptor, error) {
	resp, err := c.do(ctx, ref.Registry, request{method: http.MethodHead, url: c.repoURL(ref, "manifests/"+ref.Ref()),
		header: http.Header{"Accept": {acceptManifests}}, scope: pullScope(ref.Repository)})
	if err != nil {
		return Descriptor{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Descriptor{}, failure(resp)
	}
	drain(resp)
	d, err := blob.ParseDigest(resp.Header.Get("Docker-Content-Digest"))
	if err != nil || resp.ContentLength < 0 {
		// A registry that does not say: fetch it.
		desc, _, err := c.GetManifest(ctx, ref)
		return desc, err
	}
	return Descriptor{MediaType: mediaTypeOf(resp.Header.Get("Content-Type")), Digest: d, Size: resp.ContentLength}, nil
}

// PutManifest uploads a manifest under ref's tag (or its digest) and returns its
// descriptor.
func (c *Client) PutManifest(ctx context.Context, ref Reference, mediaType string, body []byte) (Descriptor, error) {
	d := Descriptor{MediaType: mediaType, Digest: blob.DigestOf(body), Size: int64(len(body))}
	if ref.Digest != "" && ref.Digest != d.Digest {
		return Descriptor{}, fmt.Errorf("%w: the manifest is %s, not %s", blob.ErrDigestMismatch, d.Digest, ref.Digest)
	}
	resp, err := c.do(ctx, ref.Registry, request{method: http.MethodPut, url: c.repoURL(ref, "manifests/"+ref.Ref()),
		header: http.Header{"Content-Type": {mediaType}}, body: body, scope: pushScope(ref.Repository)})
	if err != nil {
		return Descriptor{}, err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return Descriptor{}, failure(resp)
	}
	drain(resp)
	if h := resp.Header.Get("Docker-Content-Digest"); h != "" && blob.Digest(h) != d.Digest {
		return Descriptor{}, fmt.Errorf("%w: the registry stored %s as %s", blob.ErrDigestMismatch, d.Digest, h)
	}
	return d, nil
}

// Delete deletes ref: its tag (the manifest stays), or with a digest the manifest and
// every tag of it.
func (c *Client) Delete(ctx context.Context, ref Reference) error {
	resp, err := c.do(ctx, ref.Registry, request{method: http.MethodDelete, url: c.repoURL(ref, "manifests/"+ref.Ref()),
		scope: "repository:" + ref.Repository + ":delete"})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return failure(resp)
	}
	drain(resp)
	return nil
}

// BlobExists reports whether repo holds d (HEAD).
func (c *Client) BlobExists(ctx context.Context, repo Reference, d Descriptor) (bool, error) {
	resp, err := c.do(ctx, repo.Registry, request{method: http.MethodHead, url: c.repoURL(repo, "blobs/"+string(d.Digest)), scope: pullScope(repo.Repository)})
	if err != nil {
		return false, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		drain(resp)
		return resp.ContentLength < 0 || d.Size < 0 || resp.ContentLength == d.Size, nil
	case http.StatusNotFound:
		drain(resp)
		return false, nil
	}
	return false, failure(resp)
}

// FetchBlob writes d's content from repo to w, checked against d; a transfer that
// breaks resumes where it stopped (Range), a few times. Nothing written to w is taken
// back on a mismatch: write to a Target, which checks before keeping.
func (c *Client) FetchBlob(ctx context.Context, repo Reference, d Descriptor, w io.Writer) error {
	v := blob.NewHasher()
	out := io.MultiWriter(w, v)
	var last error
	for try := 0; try < attempts; try++ {
		h := http.Header{}
		if v.Size() > 0 {
			h.Set("Range", fmt.Sprintf("bytes=%d-", v.Size()))
		}
		resp, err := c.do(ctx, repo.Registry, request{method: http.MethodGet, url: c.repoURL(repo, "blobs/"+string(d.Digest)), header: h,
			scope: pullScope(repo.Repository)})
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			last = err
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK && v.Size() > 0:
			// The registry ignored the range: start again.
			v = blob.NewHasher()
			if s, ok := w.(io.Seeker); ok {
				if _, err := s.Seek(0, io.SeekStart); err != nil {
					drain(resp)
					return err
				}
			} else {
				drain(resp)
				return fmt.Errorf("blob %s: the registry cannot resume a transfer", d.Digest)
			}
			out = io.MultiWriter(w, v)
		case resp.StatusCode == http.StatusOK, resp.StatusCode == http.StatusPartialContent:
		default:
			return failure(resp)
		}
		_, err = io.Copy(out, io.LimitReader(resp.Body, max(0, d.Size-v.Size())+1))
		drain(resp)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			last = err
			continue
		}
		return v.Check(d.Digest, d.Size)
	}
	return fmt.Errorf("blob %s: %w", d.Digest, last)
}

// Tags lists repo's tags (every page).
func (c *Client) Tags(ctx context.Context, repo Reference) ([]string, error) {
	var out []string
	next := c.repoURL(repo, "tags/list")
	for next != "" {
		resp, err := c.do(ctx, repo.Registry, request{method: http.MethodGet, url: next, scope: pullScope(repo.Repository)})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, failure(resp)
		}
		var page struct {
			Tags []string `json:"tags"`
		}
		b, err := readAllMax(resp.Body, 16<<20)
		drain(resp)
		if err == nil {
			err = json.Unmarshal(b, &page)
		}
		if err != nil {
			return nil, fmt.Errorf("tags of %s: %w", repo.Repository, err)
		}
		out = append(out, page.Tags...)
		next = nextLink(resp)
	}
	return out, nil
}

// nextLink is the absolute URL of a response's Link rel="next" ("" when none).
func nextLink(resp *http.Response) string {
	for _, l := range resp.Header.Values("Link") {
		target, params, _ := strings.Cut(l, ";")
		if !strings.Contains(strings.ReplaceAll(params, " ", ""), `rel="next"`) {
			continue
		}
		u, err := resp.Request.URL.Parse(strings.Trim(strings.TrimSpace(target), "<>"))
		if err == nil {
			return u.String()
		}
	}
	return ""
}

// location resolves an upload's Location header against the request that got it.
func location(resp *http.Response) (string, error) {
	l := resp.Header.Get("Location")
	if l == "" {
		return "", fmt.Errorf("%s %s: no Location in the answer", resp.Request.Method, resp.Request.URL.Redacted())
	}
	u, err := resp.Request.URL.Parse(l)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// withDigest adds ?digest= to an upload URL, keeping its own query (a state token).
func withDigest(loc string, d blob.Digest) (string, error) {
	u, err := url.Parse(loc)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("digest", string(d))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Opener opens content from its start, for a push (and again to resume one).
type Opener func(ctx context.Context) (io.ReadCloser, error)

// PushBlob uploads d to repo unless it is there: mounted from mountFrom (a repository
// of the same registry, "" for none) when that registry holds it there, else in one
// PUT, or for a blob larger than ChunkSize in PATCH chunks that resume from the
// registry's offset when a request fails.
func (c *Client) PushBlob(ctx context.Context, repo Reference, d Descriptor, open Opener, mountFrom string) error {
	if ok, err := c.BlobExists(ctx, repo, d); err != nil || ok {
		return err
	}
	q := url.Values{}
	scope := pushScope(repo.Repository)
	if mountFrom != "" && mountFrom != repo.Repository {
		q.Set("mount", string(d.Digest))
		q.Set("from", mountFrom)
		scope += " " + pullScope(mountFrom)
	}
	start := c.repoURL(repo, "blobs/uploads/")
	if len(q) > 0 {
		start += "?" + q.Encode()
	}
	resp, err := c.do(ctx, repo.Registry, request{method: http.MethodPost, url: start, scope: scope})
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusCreated:
		drain(resp)
		return nil // mounted
	case http.StatusAccepted:
	default:
		return failure(resp)
	}
	loc, err := location(resp)
	chunk := c.chunkSize()
	if n, perr := strconv.ParseInt(resp.Header.Get("OCI-Chunk-Min-Length"), 10, 64); perr == nil && n > chunk {
		chunk = n
	}
	drain(resp)
	if err != nil {
		return err
	}
	if d.Size <= chunk {
		return c.putWhole(ctx, repo, d, open, loc)
	}
	return c.putChunked(ctx, repo, d, open, loc, chunk)
}

// putWhole uploads a small blob in one PUT.
func (c *Client) putWhole(ctx context.Context, repo Reference, d Descriptor, open Opener, loc string) error {
	rc, err := open(ctx)
	if err != nil {
		return err
	}
	body, err := readAllMax(rc, d.Size)
	_ = rc.Close() // read to its end or abandoned
	if err != nil {
		return fmt.Errorf("blob %s: %w", d.Digest, err)
	}
	if got := blob.DigestOf(body); got != d.Digest || int64(len(body)) != d.Size {
		return fmt.Errorf("%w: the source's %s reads as %s", blob.ErrDigestMismatch, d.Digest, got)
	}
	put, err := withDigest(loc, d.Digest)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, repo.Registry, request{method: http.MethodPut, url: put,
		header: http.Header{"Content-Type": {"application/octet-stream"}}, body: body, scope: pushScope(repo.Repository)})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated {
		return failure(resp)
	}
	drain(resp)
	return nil
}

// putChunked uploads a blob in PATCH chunks of size chunk, then closes it with a PUT of
// its digest. A failed chunk asks the registry how much it has and goes on from there.
func (c *Client) putChunked(ctx context.Context, repo Reference, d Descriptor, open Opener, loc string, chunk int64) error {
	rc, err := open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }() // read to its end or abandoned
	v := blob.NewHasher()
	var sent int64
	buf := make([]byte, chunk)
	failures := 0
	for sent < d.Size {
		n, err := io.ReadFull(rc, buf[:min(chunk, d.Size-sent)])
		if err != nil {
			return fmt.Errorf("blob %s at %d: %w", d.Digest, sent, err)
		}
		resp, err := c.do(ctx, repo.Registry, request{method: http.MethodPatch, url: loc, scope: pushScope(repo.Repository),
			header: http.Header{"Content-Type": {"application/octet-stream"}, "Content-Range": {fmt.Sprintf("%d-%d", sent, sent+int64(n)-1)}},
			body:   buf[:n]})
		if err == nil && resp.StatusCode == http.StatusAccepted {
			next, lerr := location(resp)
			drain(resp)
			if lerr != nil {
				return lerr
			}
			loc = next
			_, _ = v.Write(buf[:n]) // a hash never fails
			sent += int64(n)
			continue
		}
		if err == nil {
			ferr := failure(resp)
			var e *Error
			if !errors.As(ferr, &e) || (e.Status < 500 && e.Status != http.StatusRequestedRangeNotSatisfiable) {
				return ferr
			}
			err = ferr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if failures++; failures >= attempts {
			return fmt.Errorf("blob %s: %w", d.Digest, err)
		}
		// Ask the registry where it is and start again from there.
		have, next, serr := c.uploadStatus(ctx, repo, loc)
		if serr != nil {
			return fmt.Errorf("blob %s: %w (and its upload status: %w)", d.Digest, err, serr)
		}
		loc = next
		_ = rc.Close() // reopened at the registry's offset
		if rc, v, err = c.reopenAt(ctx, open, have); err != nil {
			return err
		}
		sent = have
		time.Sleep(time.Duration(failures) * 200 * time.Millisecond)
	}
	if err := v.Check(d.Digest, d.Size); err != nil {
		return fmt.Errorf("the source's blob: %w", err)
	}
	put, err := withDigest(loc, d.Digest)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, repo.Registry, request{method: http.MethodPut, url: put, scope: pushScope(repo.Repository)})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated {
		return failure(resp)
	}
	drain(resp)
	return nil
}

// reopenAt opens the content again and skips to offset, hashing what it skips.
func (c *Client) reopenAt(ctx context.Context, open Opener, offset int64) (io.ReadCloser, *blob.Hasher, error) {
	rc, err := open(ctx)
	if err != nil {
		return nil, nil, err
	}
	v := blob.NewHasher()
	if _, err := io.CopyN(v, rc, offset); err != nil {
		_ = rc.Close() // the copy's error is the one to report
		return nil, nil, err
	}
	return rc, v, nil
}

// uploadStatus asks an upload how many bytes the registry has (GET its Location).
func (c *Client) uploadStatus(ctx context.Context, repo Reference, loc string) (int64, string, error) {
	resp, err := c.do(ctx, repo.Registry, request{method: http.MethodGet, url: loc, scope: pushScope(repo.Repository)})
	if err != nil {
		return 0, "", err
	}
	if resp.StatusCode != http.StatusNoContent {
		return 0, "", failure(resp)
	}
	defer drain(resp)
	next := loc
	if resp.Header.Get("Location") != "" {
		if next, err = location(resp); err != nil {
			return 0, "", err
		}
	}
	r := resp.Header.Get("Range")
	if r == "" {
		return 0, next, nil
	}
	_, end, ok := strings.Cut(strings.TrimPrefix(r, "bytes="), "-")
	n, err := strconv.ParseInt(end, 10, 64)
	if !ok || err != nil {
		return 0, "", fmt.Errorf("upload status: bad Range %q", r)
	}
	if strings.HasPrefix(strings.TrimPrefix(r, "bytes="), "0-") && n == 0 {
		// "0-0" is what registries say for nothing received, and for one byte: start
		// again from 0, which is right either way.
		return 0, next, nil
	}
	return n + 1, next, nil
}
