package controller

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/worker"
)

const (
	// maxJSONBodyBytes caps ordinary REST/MCP request bodies.
	maxJSONBodyBytes = 1 << 20
	// maxMCPBodyBytes caps Streamable HTTP MCP request bodies (prompts can be long).
	maxMCPBodyBytes = 4 << 20
	// maxAttachmentBodyBytes caps POST /api/attachments: a 12 MiB file either as
	// multipart or base64-in-JSON (4/3 expansion), plus envelope slack.
	maxAttachmentBodyBytes = worker.MaxAttachmentBytes*4/3 + 1<<20

	// csrfHeader may be sent by API clients that cannot set a JSON Content-Type.
	// Browsers cannot attach custom headers cross-origin without a CORS preflight,
	// which this server never approves.
	csrfHeader = "X-Syre-Request"
)

// buildOriginPatterns turns the configured public URL and extra allowed origins into
// coder/websocket-style origin patterns: a bare host pattern ("localhost:4200",
// "*.example.ts.net") is matched against the Origin host, and a pattern containing
// "://" is matched against "scheme://host".
func buildOriginPatterns(cfg config.ControllerConfig) []string {
	var out []string
	add := func(p string) {
		p = strings.TrimRight(strings.TrimSpace(p), "/")
		if p == "" {
			return
		}
		for _, existing := range out {
			if strings.EqualFold(existing, p) {
				return
			}
		}
		out = append(out, p)
	}
	if u, err := url.Parse(strings.TrimSpace(cfg.PublicURL)); err == nil && u.Host != "" {
		add(u.Host)
	}
	for _, o := range cfg.AllowedOrigins {
		o = strings.TrimSpace(o)
		if strings.Contains(o, "://") {
			if u, err := url.Parse(o); err == nil && u.Host != "" {
				add(u.Scheme + "://" + u.Host)
				continue
			}
		}
		add(o)
	}
	return out
}

// originMatchesPatterns reports whether origin (a full Origin header value) matches
// one of the explicitly configured patterns.
func originMatchesPatterns(u *url.URL, patterns []string) bool {
	for _, p := range patterns {
		target := u.Host
		if strings.Contains(p, "://") {
			target = u.Scheme + "://" + u.Host
		}
		if ok, err := path.Match(strings.ToLower(p), strings.ToLower(target)); err == nil && ok {
			return true
		}
	}
	return false
}

// checkOrigin mirrors coder/websocket's origin authentication for plain HTTP requests.
// It returns allowed=false for a cross-origin browser request, and explicit=true when
// the Origin matched a configured pattern (as opposed to the request's own Host).
// A request without an Origin header (CLI, workers, MCP clients) is allowed.
func checkOrigin(r *http.Request, patterns []string) (allowed, explicit bool) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true, false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		// Includes the opaque "null" origin sent by sandboxed frames and file: pages.
		return false, false
	}
	if originMatchesPatterns(u, patterns) {
		return true, true
	}
	return strings.EqualFold(r.Host, u.Host), false
}

// osHostname is this machine's host name, lowercased ("" if unknown).
func osHostname() string {
	h, _ := os.Hostname()
	return strings.ToLower(strings.TrimSpace(h))
}

// hostAllowed reports whether a loopback request's Host names this hub. It matters
// only when the hub trusts something other than a credential (--no-auth, or Tailscale
// headers from a loopback peer): there a DNS-rebinding page in a browser on this host,
// same-origin under its own name and a loopback peer to the hub, would otherwise be
// let in. (A --no-auth hub listening beyond loopback is open to that whole network
// anyway; prepare warns about it.) A rebinding
// attacker needs a name whose DNS they control, so IP literals, localhost, this
// machine's own name, the public URL, the configured origins and (with Tailscale
// headers trusted) MagicDNS names pass.
func (s *Server) hostAllowed(r *http.Request) bool {
	s.cfgMu.RLock()
	trustTS, public := s.cfg.TrustTailscaleHeaders, s.cfg.PublicURL
	s.cfgMu.RUnlock()
	if (!s.auth.NoAuth() && !trustTS) || !auth.IsLoopbackRemote(r) {
		return true
	}
	host := strings.ToLower(auth.HostOnly(r.Host))
	switch {
	case host == "", auth.IsLoopbackHost(host), strings.HasSuffix(host, ".localhost"), net.ParseIP(host) != nil:
		return true
	case s.hostname != "" && (host == s.hostname || host == s.hostname+".local" || host == strings.Split(s.hostname, ".")[0]):
		return true
	case trustTS && strings.HasSuffix(host, ".ts.net"):
		return true
	}
	if u, err := url.Parse(strings.TrimSpace(public)); err == nil && u.Host != "" && strings.EqualFold(auth.HostOnly(u.Host), host) {
		return true
	}
	return originMatchesPatterns(&url.URL{Scheme: auth.RequestScheme(r), Host: r.Host}, s.originPatterns)
}

func isSafeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// requestHasBody reports whether a request carries (or may carry) a body.
func requestHasBody(r *http.Request) bool {
	return r.ContentLength > 0 || (r.ContentLength < 0 && r.Body != nil && r.Body != http.NoBody)
}

// guard applies request-level protections in front of the mux:
//   - body size limits (413) on /api/* and /mcp;
//   - cross-site request rejection (403) for state-changing /api/* and /mcp requests,
//     using Origin and Sec-Fetch-Site;
//   - a JSON-only Content-Type rule (415) for state-changing /api/* requests with a
//     body (multipart is accepted only for POST /api/attachments), so that "simple"
//     cross-site form/text posts can never reach a handler.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header())
		if !s.hostAllowed(r) {
			s.logger.Warn("rejected request for a host that is not this hub", "host", r.Host, "path", r.URL.Path)
			writeJSON(w, http.StatusMisdirectedRequest, map[string]string{"error": "this hub does not answer to host " + r.Host})
			return
		}
		isAPI := strings.HasPrefix(r.URL.Path, "/api/")
		isMCP := r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/")
		if !isAPI && !isMCP {
			next.ServeHTTP(w, r)
			return
		}

		limit := int64(maxJSONBodyBytes)
		// A blob upload is raw bytes up to the blob store's limit, from a machine
		// credential (a bearer, never a browser session: no cross-site risk).
		isBlob := isAPI && strings.HasPrefix(r.URL.Path, "/api/blobs/")
		switch {
		case isMCP:
			limit = maxMCPBodyBytes
		case r.URL.Path == "/api/attachments":
			limit = maxAttachmentBodyBytes
		case isBlob:
			limit = 0
			if blobs := s.hub.mods.blobs; blobs != nil {
				limit = blobs.MaxSize()
			}
			if limit <= 0 {
				limit = math.MaxInt64
			}
		}
		if r.ContentLength > limit {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}

		if isSafeMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}

		allowed, explicit := checkOrigin(r, s.originPatterns)
		if !allowed {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request rejected"})
			return
		}
		if site := strings.ToLower(r.Header.Get("Sec-Fetch-Site")); (site == "cross-site" || site == "same-site") && !explicit {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-site request rejected"})
			return
		}

		if isAPI && !isBlob && requestHasBody(r) && r.Header.Get(csrfHeader) == "" {
			mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			ok := mt == "application/json" ||
				(mt == "multipart/form-data" && r.Method == http.MethodPost && r.URL.Path == "/api/attachments")
			if !ok {
				writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// setSecurityHeaders sets the headers every hub response carries:
//   - X-Content-Type-Options: nosniff, so a browser never runs a response as a type other
//     than the one it is served as (a JSON body or a file as script or HTML);
//   - Referrer-Policy: same-origin, so a link out of the app (a forge, a pull request, a
//     doc) never tells the other site which hub, session or file it came from. Not
//     no-referrer: that also sends "Origin: null" on the app's own POSTs, which guard
//     rejects as cross-origin.
func setSecurityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
}

// decodeJSON decodes the request body into v, writing 413 when the body exceeds the
// limit and 400 for malformed JSON. It reports whether decoding succeeded.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeJSONBody(w, r, v, false)
}

// decodeJSONBody is decodeJSON; with allowEmpty an empty (or all-whitespace) body
// succeeds and leaves v untouched. The whole body must be one JSON value: trailing
// data is rejected.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) bool {
	b, err := io.ReadAll(r.Body)
	if err == nil {
		if allowEmpty && len(bytes.TrimSpace(b)) == 0 {
			return true
		}
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		if isBodyTooLarge(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return false
	}
	return true
}

func isBodyTooLarge(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}
