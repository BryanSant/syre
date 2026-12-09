package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
)

// Default release sites, as the installers use them.
const (
	DefaultBase  = "https://syre.dev/releases"
	FallbackBase = "https://syre.web.app/releases"
)

// ErrNoRelease: the site serves no latest-release pointer yet (nothing was published).
var ErrNoRelease = errors.New("no Syre release has been published yet")

// maxSmall bounds the pointer and SHA256SUMS downloads.
const maxSmall = 1 << 20

// Client downloads releases. The zero value is not usable: use NewClient.
type Client struct {
	// Bases are tried in order; the first that answers is kept for later requests.
	Bases     []string
	HTTP      *http.Client
	UserAgent string
	// KeySPKI overrides the trusted release key when non-empty (only set from
	// SYRE_RELEASE_KEY_SPKI when all Bases are local loopback/file test servers).
	KeySPKI string

	mu   sync.Mutex
	base int
}

// NewClient returns a client for the configured site: SYRE_DOWNLOAD_URL (the releases
// directory itself) or SYRE_SITE (<site>/releases) when set, as the installers read
// them, else syre.dev with syre.web.app as the fallback. userAgent names the client
// generically (never the user or the machine).
func NewClient(userAgent string) *Client {
	var bases []string
	switch {
	case os.Getenv("SYRE_DOWNLOAD_URL") != "":
		bases = []string{strings.TrimRight(os.Getenv("SYRE_DOWNLOAD_URL"), "/")}
	case os.Getenv("SYRE_SITE") != "":
		bases = []string{strings.TrimRight(os.Getenv("SYRE_SITE"), "/") + "/releases"}
	default:
		bases = []string{DefaultBase, FallbackBase}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = dialer.DialContext
	tr.TLSHandshakeTimeout = 15 * time.Second
	tr.ResponseHeaderTimeout = 30 * time.Second
	c := &Client{
		Bases:     bases,
		HTTP:      &http.Client{Transport: tr},
		UserAgent: userAgent,
	}
	if spki := strings.TrimSpace(os.Getenv(ReleaseKeySPKIEnv)); spki != "" && allLocalBases(bases) {
		c.KeySPKI = spki
	}
	return c
}

func (c *Client) effectiveKey() string {
	if c.KeySPKI != "" {
		return c.KeySPKI
	}
	return keySPKI
}

func isLocalBase(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "file":
		return true
	case "http":
		h := u.Hostname()
		if h == "localhost" {
			return true
		}
		if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
			return true
		}
	}
	return false
}

func allLocalBases(bases []string) bool {
	if len(bases) == 0 {
		return false
	}
	for _, b := range bases {
		if !isLocalBase(b) {
			return false
		}
	}
	return true
}

// allowedBase reports whether a release base may be used: https, http only on
// loopback, file:/// for a mirror on disk (what the installers accept).
func allowedBase(base string) error {
	u, err := url.Parse(base)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "https", "file":
		return nil
	case "http":
		h := u.Hostname()
		if h == "localhost" {
			return nil
		}
		if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("the release URL must be https:// (http:// only on loopback, or file:///): %s", base)
}

// statusError is an HTTP error answer.
type statusError struct {
	URL    string
	Status int
}

func (e *statusError) Error() string { return fmt.Sprintf("%s: HTTP %d", e.URL, e.Status) }

// open fetches rel (a path under the base) and returns its body. A base that cannot be
// reached at all, or answers with a server error, moves the client to the next one.
func (c *Client) open(ctx context.Context, rel string) (io.ReadCloser, int64, error) {
	c.mu.Lock()
	start := c.base
	c.mu.Unlock()
	var lastErr error
	for i := start; i < len(c.Bases); i++ {
		base := c.Bases[i]
		if err := allowedBase(base); err != nil {
			return nil, 0, err
		}
		body, n, err := c.openAt(ctx, base, rel)
		if err == nil {
			c.mu.Lock()
			c.base = i
			c.mu.Unlock()
			return body, n, nil
		}
		var se *statusError
		if ctx.Err() != nil || errors.As(err, &se) && se.Status < http.StatusInternalServerError {
			return nil, 0, err // the site answered: no point trying the fallback
		}
		// Unreachable, or a server error (an outage, an overloaded CDN): try the next.
		lastErr = err
	}
	return nil, 0, lastErr
}

func (c *Client) openAt(ctx context.Context, base, rel string) (io.ReadCloser, int64, error) {
	full := base + "/" + rel
	if strings.HasPrefix(base, "file://") {
		u, err := url.Parse(full)
		if err != nil {
			return nil, 0, err
		}
		p := u.Path
		if runtime.GOOS == "windows" && len(p) > 2 && p[0] == '/' && p[2] == ':' {
			p = p[1:] // file:///C:/...
		}
		f, err := os.Open(filepath.FromSlash(p))
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, &statusError{URL: full, Status: http.StatusNotFound}
		}
		if err != nil {
			return nil, 0, err
		}
		fi, _ := f.Stat()
		var n int64
		if fi != nil {
			n = fi.Size()
		}
		return f, n, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, 0, err
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, 0, &statusError{URL: full, Status: resp.StatusCode}
	}
	return resp.Body, resp.ContentLength, nil
}

func (c *Client) small(ctx context.Context, rel string) ([]byte, error) {
	body, _, err := c.open(ctx, rel)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, maxSmall+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSmall {
		return nil, fmt.Errorf("%s is too large", rel)
	}
	return raw, nil
}

// Latest reads and verifies the latest-release pointer. ErrNoRelease when the site has
// none (404 or 403, which a bucket answers for a missing object).
func (c *Client) Latest(ctx context.Context) (Pointer, error) {
	raw, err := c.small(ctx, "latest/LATEST")
	if err != nil {
		var se *statusError
		if errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusForbidden) {
			return Pointer{}, ErrNoRelease
		}
		return Pointer{}, fmt.Errorf("cannot read the latest-release pointer: %w", err)
	}
	return parsePointerWithKey(raw, c.effectiveKey())
}

// Signed is a release's SHA256SUMS as served, with its signature, and parsed.
type Signed struct {
	Raw []byte
	Sig string
	Sums
}

// Sums downloads and verifies a release's SHA256SUMS.
func (c *Client) Sums(ctx context.Context, version string) (Signed, error) {
	if !validVersionPath(version) {
		return Signed{}, fmt.Errorf("invalid release version %q", version)
	}
	raw, err := c.small(ctx, version+"/SHA256SUMS")
	if err != nil {
		return Signed{}, fmt.Errorf("cannot download SHA256SUMS of %s: %w", version, err)
	}
	sig, err := c.small(ctx, version+"/SHA256SUMS.sig")
	if err != nil {
		return Signed{}, fmt.Errorf("cannot download SHA256SUMS.sig of %s: %w", version, err)
	}
	sums, err := parseSumsWithKey(raw, string(sig), c.effectiveKey())
	if err != nil {
		return Signed{}, err
	}
	return Signed{Raw: raw, Sig: strings.TrimRight(string(sig), "\r\n"), Sums: sums}, nil
}

// VerifySums verifies a cached SHA256SUMS file and its signature against this client's
// trusted release key.
func (c *Client) VerifySums(raw []byte, sig string) (Sums, error) {
	return parseSumsWithKey(raw, sig, c.effectiveKey())
}

func validVersionPath(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// Progress reports bytes downloaded so far and the total (0 when unknown).
type Progress func(done, total int64)

// Download fetches <version>/<name> to dst, checking it against wantHash (hex SHA-256)
// on the way: dst appears only when the whole file matched.
func (c *Client) Download(ctx context.Context, version, name, wantHash, dst string, progress Progress) error {
	if !validVersionPath(version) || !sumsEntryRE.MatchString(name) {
		return fmt.Errorf("invalid release file %s/%s", version, name)
	}
	body, total, err := c.open(ctx, version+"/"+name)
	if err != nil {
		return fmt.Errorf("cannot download %s: %w", name, err)
	}
	defer body.Close()
	return WriteVerified(body, total, wantHash, dst, progress)
}

// WriteVerified copies r to dst through a temp file of its own, hashing on the way; dst
// appears only when the hash is wantHash. Concurrent downloads of one file each write
// their own temp file, so neither can publish the other's partial bytes.
func WriteVerified(r io.Reader, total int64, wantHash, dst string, progress Progress) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".part-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	h := sha256.New()
	var done int64
	buf := make([]byte, 256<<10)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				f.Close()
				os.Remove(tmp)
				return err
			}
			h.Write(buf[:n])
			done += int64(n)
			if progress != nil {
				progress(done, total)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			f.Close()
			os.Remove(tmp)
			return rerr
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, wantHash) {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s; the download is corrupt or was tampered with", filepath.Base(dst), wantHash, got)
	}
	err = f.Chmod(0o644)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = atomicfile.Replace(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// FileSHA256 is the hex SHA-256 of a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
