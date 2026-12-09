package registry_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/registry"
	"github.com/BryanSant/syre/internal/registry/registryhttp"
	"github.com/BryanSant/syre/internal/registry/registrysql"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The registry over its own SQLite store and a disk blob store, served by its
// Distribution API handler on an httptest server and driven by Syre's own OCI client
// (internal/oci): no hub runs.

type fakeProjects []registry.Project

func (f fakeProjects) Projects(context.Context) ([]registry.Project, error) { return f, nil }

// tokens is the test's Authenticator: a Basic password (or bearer) names a principal.
type tokens map[string]hubapi.Principal

func (t tokens) Principal(r *http.Request) (hubapi.Principal, error) {
	tok := ""
	if _, pw, ok := r.BasicAuth(); ok {
		tok = pw
	} else if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		tok = b
	}
	if p, ok := t[tok]; ok && tok != "" {
		return p, nil
	}
	return hubapi.Principal{}, hubapi.ErrUnauthorized
}

const (
	personToken  = "sdv_person"
	machineToken = "smc_machine"
	mcpToken     = "sdv_mcp"
)

// clock is the registry's clock in a test.
type clock struct{ off atomic.Int64 }

func (c *clock) now() time.Time          { return time.Now().Add(time.Duration(c.off.Load())) }
func (c *clock) advance(d time.Duration) { c.off.Add(int64(d)) }

type world struct {
	t     *testing.T
	svc   *registry.Service
	st    *registrysql.Store
	blobs *blob.Service
	disk  *blob.Disk
	pins  *blob.Pins
	ts    *httptest.Server
	host  string // the registry's host:port
	clock *clock
	// requests counts requests by "METHOD kind" (kind: uploads, upload, blob, manifest).
	mu       sync.Mutex
	requests map[string]int
	// fail, when set, may fail a request before (true) it reaches the handler.
	fail func(r *http.Request) bool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	disk, err := blob.NewDisk(filepath.Join(dir, "blobs"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, disk: disk, pins: &blob.Pins{}, clock: &clock{}, requests: map[string]int{}}
	w.blobs = blob.New(blob.Deps{Store: disk, MaxSize: 64 << 20, Referrers: []blob.Referrer{w.pins}, Now: w.clock.now})
	projects := fakeProjects{
		{ID: "proj-1", SID: "p7qk3m", Name: "Factory"},
		{ID: "proj-2", SID: "p9x2c4", Name: "Other Things"},
		{ID: "proj-3", SID: "p3m4n5", Name: "other-things"},
	}
	w.st = registrysql.New(db.DB())
	w.svc, err = registry.New(registry.Deps{Store: w.st, Projects: projects, Blobs: disk, Keeper: w.blobs,
		MaxBlob: 64 << 20, UploadDir: filepath.Join(dir, "blobs", "uploads"), Now: w.clock.now})
	if err != nil {
		t.Fatal(err)
	}
	w.pins.Add("registry", w.svc)
	auth := tokens{
		personToken:  {Kind: hubapi.PrincipalPerson, Name: "laptop"},
		machineToken: {Kind: hubapi.PrincipalMachine, Name: "builder", MachineID: "m-1"},
		mcpToken:     {Kind: hubapi.PrincipalMCP, Name: "orchestrator"},
	}
	h := registryhttp.New(w.svc, auth, nil)
	w.ts = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.requests[r.Method+" "+kindOf(r.URL.Path)]++
		fail := w.fail
		w.mu.Unlock()
		if fail != nil && fail(r) {
			hj, ok := rw.(http.Hijacker)
			if ok {
				if c, _, err := hj.Hijack(); err == nil {
					_ = c.Close()
					return
				}
			}
		}
		h.ServeHTTP(rw, r)
	}))
	t.Cleanup(w.ts.Close)
	u, _ := url.Parse(w.ts.URL)
	w.host = u.Host
	return w
}

func kindOf(p string) string {
	switch {
	case strings.Contains(p, "/blobs/uploads/") && strings.HasSuffix(p, "/blobs/uploads/"):
		return "uploads"
	case strings.Contains(p, "/blobs/uploads/"):
		return "upload"
	case strings.Contains(p, "/blobs/"):
		return "blob"
	case strings.Contains(p, "/manifests/"):
		return "manifest"
	}
	return "other"
}

func (w *world) count(key string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.requests[key]
}

func (w *world) resetCounts() {
	w.mu.Lock()
	w.requests = map[string]int{}
	w.mu.Unlock()
}

// client is an OCI client signing in with token ("" anonymous).
func (w *world) client(token string) *oci.Client {
	c := &oci.Client{ChunkSize: 64 << 10}
	if token != "" {
		c.Credentials = oci.Credentials{w.host: {Username: "syre", Password: token}}
	}
	return c
}

func (w *world) ref(s string) oci.Reference {
	r, err := oci.ParseReference(w.host + "/" + s)
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func random(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func put(t *testing.T, l *oci.Layout, mediaType string, b []byte) oci.Descriptor {
	t.Helper()
	d := oci.Descriptor{MediaType: mediaType, Digest: blob.DigestOf(b), Size: int64(len(b))}
	if err := l.Write(context.Background(), d, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	return d
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// image writes an image (config and layers) into l and returns its manifest.
func image(t *testing.T, l *oci.Layout, arch string, layers ...[]byte) oci.Descriptor {
	t.Helper()
	cfg := put(t, l, oci.MediaTypeImageConfig, fmt.Appendf(nil, `{"architecture":%q,"os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`, arch))
	m := oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: cfg, Layers: []oci.Descriptor{}}
	for _, b := range layers {
		m.Layers = append(m.Layers, put(t, l, oci.MediaTypeImageLayerGz, b))
	}
	d := put(t, l, oci.MediaTypeImageManifest, marshal(t, m))
	d.Platform = &oci.Platform{OS: "linux", Architecture: arch}
	return d
}

func newLayout(t *testing.T) *oci.Layout {
	t.Helper()
	l, err := oci.CreateLayout(filepath.Join(t.TempDir(), "layout"))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// sameBlobs fails unless every blob of root in a is in b with the same bytes.
func sameBlobs(t *testing.T, a, b *oci.Layout, root oci.Descriptor) int {
	t.Helper()
	n := 0
	err := oci.Walk(context.Background(), a, root, func(d oci.Descriptor, _ oci.WalkKind) error {
		want, err := os.ReadFile(filepath.Join(a.Dir(), "blobs", "sha256", d.Digest.Hex()))
		if err != nil {
			return err
		}
		got, err := os.ReadFile(filepath.Join(b.Dir(), "blobs", "sha256", d.Digest.Hex()))
		if err != nil {
			return err
		}
		if !bytes.Equal(want, got) {
			return fmt.Errorf("%s differs", d.Digest)
		}
		n++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPushPullRoundTrip(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	src := newLayout(t)
	big := random(t, 300<<10) // larger than the client's 64 KiB chunks: PATCHed
	amd := image(t, src, "amd64", big, random(t, 1000))
	arm := image(t, src, "arm64", random(t, 2000))
	index := put(t, src, oci.MediaTypeImageIndex, marshal(t, oci.Index{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex,
		Manifests: []oci.Descriptor{amd, arm}}))
	if err := src.Tag(ctx, index, "v1"); err != nil {
		t.Fatal(err)
	}
	c := w.client(machineToken)
	root, err := oci.Root(ctx, src, "")
	if err != nil {
		t.Fatal(err)
	}
	pushed, err := c.Push(ctx, src, root, w.ref("factory/api:v1"), oci.PushOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pushed.Digest != index.Digest {
		t.Fatalf("pushed %s, want %s", pushed.Digest, index.Digest)
	}
	if n := w.count("PATCH upload"); n < 4 {
		t.Fatalf("the 300 KiB layer went in %d PATCH chunks, want at least 4", n)
	}

	// A second push sends no blob: each is there.
	w.resetCounts()
	if _, err := c.Push(ctx, src, root, w.ref("factory/api:v1"), oci.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := w.count("POST uploads"); n != 0 {
		t.Fatalf("a repeated push started %d uploads", n)
	}

	// Pull the whole index, by tag, with another principal (a person) and anonymously.
	if _, err := w.client("").Pull(ctx, w.ref("factory/api:v1"), newLayout(t), oci.PullOptions{}); !errors.Is(err, oci.ErrUnauthorized) {
		t.Fatalf("anonymous pull: %v", err)
	}
	dst := newLayout(t)
	got, err := w.client(personToken).Pull(ctx, w.ref("factory/api:v1"), dst, oci.PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest != index.Digest {
		t.Fatalf("pulled %s", got.Digest)
	}
	if n := sameBlobs(t, src, dst, index); n != 8 { // 2 manifests + 2 configs + 3 layers + the index
		t.Fatalf("pulled %d blobs, want 8", n)
	}
	// One platform of it, by digest, with the MCP credential (it may pull).
	one := newLayout(t)
	got, err = w.client(mcpToken).Pull(ctx, w.ref("factory/api@"+string(index.Digest)), one, oci.PullOptions{Platform: &oci.Platform{OS: "linux", Architecture: "arm64"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest != arm.Digest {
		t.Fatalf("the arm64 pull gave %s, want %s", got.Digest, arm.Digest)
	}
	if n := sameBlobs(t, src, one, arm); n != 3 {
		t.Fatalf("pulled %d blobs of the arm64 image", n)
	}
	if ok, _ := one.Exists(ctx, amd); ok {
		t.Fatal("the platform pull fetched the other image too")
	}

	// An oci-archive of it (what podman load reads), read back and pushed to another
	// repository with mounts: no blob bytes are uploaded.
	arch := filepath.Join(t.TempDir(), "api.tar")
	f, err := os.Create(arch)
	if err != nil {
		t.Fatal(err)
	}
	if err := oci.WriteArchive(ctx, f, dst, index, "api:v1"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := oci.OpenArchive(arch)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	aroot, err := oci.Root(ctx, a, "api:v1")
	if err != nil {
		t.Fatal(err)
	}
	w.resetCounts()
	if _, err := c.Push(ctx, a, aroot, w.ref("factory/tools/api:copy"), oci.PushOptions{MountFrom: "factory/api"}); err != nil {
		t.Fatal(err)
	}
	if n := w.count("PATCH upload") + w.count("PUT upload"); n != 0 {
		t.Fatalf("a push with mounts uploaded bytes (%d requests)", n)
	}
	if n := w.count("POST uploads"); n != 5 {
		t.Fatalf("%d mount requests, want 5 (one per blob)", n)
	}
	// Copy within the registry (Copy mounts too).
	w.resetCounts()
	if _, err := c.Copy(ctx, w.ref("factory/api:v1"), w.ref("factory/released:v1")); err != nil {
		t.Fatal(err)
	}
	if n := w.count("PATCH upload") + w.count("PUT upload"); n != 0 {
		t.Fatalf("a copy uploaded bytes (%d requests)", n)
	}
	tags, err := c.Tags(ctx, w.ref("factory/released"))
	if err != nil || !slices.Equal(tags, []string{"v1"}) {
		t.Fatalf("tags of the copy: %v %v", tags, err)
	}
}

func TestChunkedUploadResumes(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	src := newLayout(t)
	m := image(t, src, "amd64", random(t, 500<<10))
	// The third PATCH never reaches the registry; the fifth reaches it but its answer
	// is lost. The client asks where the upload is and goes on from there.
	var patches atomic.Int32
	var lostAnswer atomic.Bool
	w.fail = func(r *http.Request) bool {
		if r.Method != http.MethodPatch {
			return false
		}
		switch patches.Add(1) {
		case 3:
			return true
		case 5:
			lostAnswer.Store(true)
		}
		return false
	}
	c := w.client(machineToken)
	c.HTTP = &http.Client{Transport: dropAnswer{base: http.DefaultTransport, drop: &lostAnswer}}
	if _, err := c.Push(ctx, src, m, w.ref("factory/api:big"), oci.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := w.count("GET upload"); n != 2 {
		t.Fatalf("%d upload status requests, want 2", n)
	}
	dst := newLayout(t)
	if _, err := w.client(machineToken).Pull(ctx, w.ref("factory/api:big"), dst, oci.PullOptions{}); err != nil {
		t.Fatal(err)
	}
	sameBlobs(t, src, dst, m)
}

// dropAnswer loses the answer to a request once drop is set (the request did reach the
// registry).
type dropAnswer struct {
	base http.RoundTripper
	drop *atomic.Bool
}

func (d dropAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.base.RoundTrip(r)
	if err == nil && r.Method == http.MethodPatch && d.drop.CompareAndSwap(true, false) {
		_ = resp.Body.Close()
		return nil, errors.New("connection reset (test)")
	}
	return resp, err
}

// do sends one raw request to the registry with token.
func (w *world) do(method, path, token string, body []byte, header map[string]string) *http.Response {
	w.t.Helper()
	req, err := http.NewRequest(method, w.ts.URL+path, bytes.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if token != "" {
		req.SetBasicAuth("syre", token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// code is the first spec error code of an answer.
func code(t *testing.T, resp *http.Response) string {
	t.Helper()
	var body struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &body); err != nil || len(body.Errors) == 0 {
		t.Fatalf("not a spec error body (%d): %s", resp.StatusCode, b)
	}
	return body.Errors[0].Code
}

func TestAuthAndNames(t *testing.T) {
	w := newWorld(t)
	// No credential: 401 with a Basic challenge (docker login asks).
	resp := w.do(http.MethodGet, "/v2/", "", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") ||
		code(t, resp) != "UNAUTHORIZED" {
		t.Fatalf("anonymous /v2/: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if r := w.do(http.MethodGet, "/v2/", "wrong", nil, nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong token: %d", r.StatusCode)
	}
	if r := w.do(http.MethodGet, "/v2/", mcpToken, nil, nil); r.StatusCode != http.StatusOK || r.Header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
		t.Fatalf("/v2/ with a token: %d", r.StatusCode)
	}
	// The MCP credential pulls, never pushes or deletes.
	if r := w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/", mcpToken, nil, nil); r.StatusCode != http.StatusForbidden || code(t, r) != "DENIED" {
		t.Fatalf("MCP upload: %d", r.StatusCode)
	}
	if r := w.do(http.MethodDelete, "/v2/factory/api/manifests/latest", mcpToken, nil, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("MCP delete: %d", r.StatusCode)
	}
	// A page of another site may not use credentials a browser remembers.
	if r := w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/", personToken, nil, map[string]string{"Origin": "https://evil.example"}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site upload: %d", r.StatusCode)
	}
	// Names: <project>/<path>; the project by its key or sid.
	for _, tc := range []struct{ path, code string }{
		{"/v2/nowhere/api/tags/list", "NAME_UNKNOWN"},
		{"/v2/factory/none/tags/list", "NAME_UNKNOWN"},
		{"/v2/factory/blobs/uploads/", ""}, // "factory/blobs" would be a name; this is an upload to "factory"
		{"/v2/Factory/api/tags/list", "NAME_INVALID"},
		{"/v2/api/tags/list", "NAME_INVALID"},
	} {
		method := http.MethodGet
		if strings.HasSuffix(tc.path, "/uploads/") {
			method = http.MethodPost
		}
		r := w.do(method, tc.path, personToken, nil, nil)
		if tc.code == "" {
			if r.StatusCode != http.StatusBadRequest || code(t, r) != "NAME_INVALID" {
				t.Fatalf("%s: %d", tc.path, r.StatusCode)
			}
			continue
		}
		if got := code(t, r); got != tc.code {
			t.Fatalf("%s: %s, want %s", tc.path, got, tc.code)
		}
	}
	// Two projects whose names slug alike are named by sid only; the sid always works.
	ctx := context.Background()
	src := newLayout(t)
	m := image(t, src, "amd64", random(t, 100))
	c := w.client(personToken)
	if _, err := c.Push(ctx, src, m, w.ref("other-things/x:1"), oci.PushOptions{}); err == nil {
		t.Fatal("pushed to an ambiguous project key")
	}
	if _, err := c.Push(ctx, src, m, w.ref("p9x2c4/x:1"), oci.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Push(ctx, src, m, w.ref("p7qk3m/x:1"), oci.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resolve(ctx, w.ref("factory/x:1")); err != nil {
		t.Fatalf("the sid and the key name one repository: %v", err)
	}
	r := w.do(http.MethodGet, "/v2/_catalog?n=1", personToken, nil, nil)
	if r.StatusCode != http.StatusOK || !strings.Contains(r.Header.Get("Link"), "last=factory%2Fx") {
		t.Fatalf("catalog page: %d %q", r.StatusCode, r.Header.Get("Link"))
	}
	r = w.do(http.MethodGet, "/v2/_catalog?n=10&last=factory%2Fx", personToken, nil, nil)
	b, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(b), `"p9x2c4/x"`) || strings.Contains(string(b), `"factory/x"`) {
		t.Fatalf("catalog after factory/x: %s", b)
	}
}

func TestUploadsAndMistakes(t *testing.T) {
	w := newWorld(t)
	data := []byte("some layer bytes")
	d := string(blob.DigestOf(data))
	// A monolithic upload whose bytes are not the digest's: DIGEST_INVALID, nothing kept.
	r := w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/?digest="+string(blob.DigestOf([]byte("other"))), machineToken, data, nil)
	if r.StatusCode != http.StatusBadRequest || code(t, r) != "DIGEST_INVALID" {
		t.Fatalf("mismatched upload: %d", r.StatusCode)
	}
	if r := w.do(http.MethodHead, "/v2/factory/api/blobs/"+string(blob.DigestOf([]byte("other"))), machineToken, nil, nil); r.StatusCode != http.StatusNotFound {
		t.Fatalf("a mismatched blob is there: %d", r.StatusCode)
	}
	// Chunks out of order: 416; a retried chunk: 416; status says where it is.
	r = w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/", machineToken, nil, nil)
	loc := r.Header.Get("Location")
	if r.StatusCode != http.StatusAccepted || loc == "" {
		t.Fatalf("start: %d", r.StatusCode)
	}
	if r := w.do(http.MethodPatch, loc, machineToken, data[5:], map[string]string{"Content-Range": fmt.Sprintf("5-%d", len(data)-1)}); r.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("out of order: %d", r.StatusCode)
	}
	if r := w.do(http.MethodPatch, loc, machineToken, data[:5], map[string]string{"Content-Range": "0-4"}); r.StatusCode != http.StatusAccepted || r.Header.Get("Range") != "0-4" {
		t.Fatalf("first chunk: %d %q", r.StatusCode, r.Header.Get("Range"))
	}
	if r := w.do(http.MethodPatch, loc, machineToken, data[:5], map[string]string{"Content-Range": "0-4"}); r.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("a retried chunk: %d", r.StatusCode)
	}
	if r := w.do(http.MethodGet, loc, machineToken, nil, nil); r.StatusCode != http.StatusNoContent || r.Header.Get("Range") != "0-4" {
		t.Fatalf("status: %d %q", r.StatusCode, r.Header.Get("Range"))
	}
	// The last bytes in the closing PUT, with a wrong digest: refused and the upload
	// dropped.
	if r := w.do(http.MethodPut, loc+"?digest="+string(blob.DigestOf([]byte("x"))), machineToken, data[5:], nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong digest at the end: %d", r.StatusCode)
	}
	if r := w.do(http.MethodGet, loc, machineToken, nil, nil); r.StatusCode != http.StatusNotFound || code(t, r) != "BLOB_UPLOAD_UNKNOWN" {
		t.Fatalf("a dropped upload: %d", r.StatusCode)
	}
	// A manifest naming a blob the repository does not hold: MANIFEST_BLOB_UNKNOWN.
	cfg := oci.Descriptor{MediaType: oci.MediaTypeImageConfig, Digest: blob.Digest(d), Size: int64(len(data))}
	body := marshal(t, oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: cfg, Layers: []oci.Descriptor{}})
	r = w.do(http.MethodPut, "/v2/factory/api/manifests/v1", machineToken, body, map[string]string{"Content-Type": oci.MediaTypeImageManifest})
	if r.StatusCode != http.StatusBadRequest || code(t, r) != "MANIFEST_BLOB_UNKNOWN" {
		t.Fatalf("a manifest of an unknown blob: %d", r.StatusCode)
	}
	if r := w.do(http.MethodPut, "/v2/factory/api/manifests/v1", machineToken, []byte("{nope"), map[string]string{"Content-Type": oci.MediaTypeImageManifest}); code(t, r) != "MANIFEST_INVALID" {
		t.Fatalf("garbage manifest: %d", r.StatusCode)
	}
	// Pushed whole, the manifest goes in; by a digest that is not its own it does not.
	if r := w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/?digest="+d, machineToken, data, nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("monolithic upload: %d", r.StatusCode)
	}
	if r := w.do(http.MethodPut, "/v2/factory/api/manifests/"+string(blob.DigestOf([]byte("x"))), machineToken, body, map[string]string{"Content-Type": oci.MediaTypeImageManifest}); code(t, r) != "DIGEST_INVALID" {
		t.Fatalf("manifest under another digest: %d", r.StatusCode)
	}
	r = w.do(http.MethodPut, "/v2/factory/api/manifests/v1", machineToken, body, map[string]string{"Content-Type": oci.MediaTypeImageManifest})
	if r.StatusCode != http.StatusCreated || r.Header.Get("Docker-Content-Digest") != string(blob.DigestOf(body)) {
		t.Fatalf("manifest: %d", r.StatusCode)
	}
	// Blob ranges.
	r = w.do(http.MethodGet, "/v2/factory/api/blobs/"+d, machineToken, nil, map[string]string{"Range": "bytes=5-9"})
	if b, _ := io.ReadAll(r.Body); r.StatusCode != http.StatusPartialContent || string(b) != string(data[5:10]) {
		t.Fatalf("range: %d %q", r.StatusCode, b)
	}
}

// tampering serves the registry but changes the bytes of one blob on the way.
func TestClientVerifiesDigests(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	src := newLayout(t)
	layer := random(t, 4000)
	m := image(t, src, "amd64", layer)
	c := w.client(machineToken)
	if _, err := c.Push(ctx, src, m, w.ref("factory/api:v1"), oci.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	evil := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequest(r.Method, w.ts.URL+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if strings.Contains(r.URL.Path, "/blobs/"+string(blob.DigestOf(layer))) && len(b) > 0 {
			b[0] ^= 0xff
		}
		for k, v := range resp.Header {
			rw.Header()[k] = v
		}
		rw.WriteHeader(resp.StatusCode)
		_, _ = rw.Write(b)
	}))
	defer evil.Close()
	u, _ := url.Parse(evil.URL)
	ec := &oci.Client{Credentials: oci.Credentials{u.Host: {Password: machineToken}}}
	ref, _ := oci.ParseReference(u.Host + "/factory/api:v1")
	dst := newLayout(t)
	if _, err := ec.Pull(ctx, ref, dst, oci.PullOptions{}); !errors.Is(err, blob.ErrDigestMismatch) {
		t.Fatalf("a tampered layer: %v", err)
	}
	if ok, _ := dst.Exists(ctx, oci.Descriptor{Digest: blob.DigestOf(layer), Size: int64(len(layer))}); ok {
		t.Fatal("the tampered layer was kept")
	}
}

func TestTagsDeleteAndReferrers(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	src := newLayout(t)
	m := image(t, src, "amd64", random(t, 100))
	c := w.client(personToken)
	for _, tag := range []string{"b", "a", "e", "c", "d"} {
		if _, err := c.Push(ctx, src, m, w.ref("factory/api:"+tag), oci.PushOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r := w.do(http.MethodGet, "/v2/factory/api/tags/list?n=2", personToken, nil, nil)
	b, _ := io.ReadAll(r.Body)
	if string(b) != `{"name":"factory/api","tags":["a","b"]}` || !strings.Contains(r.Header.Get("Link"), "last=b") {
		t.Fatalf("first page: %s %q", b, r.Header.Get("Link"))
	}
	r = w.do(http.MethodGet, "/v2/factory/api/tags/list?n=2&last=d", personToken, nil, nil)
	b, _ = io.ReadAll(r.Body)
	if string(b) != `{"name":"factory/api","tags":["e"]}` || r.Header.Get("Link") != "" {
		t.Fatalf("last page: %s %q", b, r.Header.Get("Link"))
	}
	tags, err := c.Tags(ctx, w.ref("factory/api"))
	if err != nil || !slices.Equal(tags, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("all tags: %v %v", tags, err)
	}

	// Referrers: two artifacts of m, one of another type; filtered by type.
	subject := m
	subject.Platform = nil
	refer := func(artifactType, note string) oci.Descriptor {
		empty := put(t, src, oci.MediaTypeEmptyJSON, []byte("{}"))
		body := marshal(t, oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, ArtifactType: artifactType,
			Config: empty, Layers: []oci.Descriptor{put(t, src, "text/plain", []byte(note))}, Subject: &subject,
			Annotations: map[string]string{"note": note}})
		d := put(t, src, oci.MediaTypeImageManifest, body)
		if _, err := c.Push(ctx, src, d, w.ref("factory/api@"+string(d.Digest)), oci.PushOptions{}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	sig := refer("application/vnd.example.signature", "signed")
	refer("application/vnd.example.sbom", "sbom")
	var idx, filtered oci.Index
	r = w.do(http.MethodGet, "/v2/factory/api/referrers/"+string(m.Digest), mcpToken, nil, nil)
	b, _ = io.ReadAll(r.Body)
	if err := json.Unmarshal(b, &idx); err != nil || r.Header.Get("Content-Type") != oci.MediaTypeImageIndex || len(idx.Manifests) != 2 {
		t.Fatalf("referrers: %s", b)
	}
	r = w.do(http.MethodGet, "/v2/factory/api/referrers/"+string(m.Digest)+"?artifactType=application/vnd.example.signature", mcpToken, nil, nil)
	b, _ = io.ReadAll(r.Body)
	if err := json.Unmarshal(b, &filtered); err != nil || len(filtered.Manifests) != 1 || filtered.Manifests[0].Digest != sig.Digest ||
		filtered.Manifests[0].Annotations["note"] != "signed" || r.Header.Get("OCI-Filters-Applied") != "artifactType" {
		t.Fatalf("filtered referrers: %s", b)
	}

	// Delete a tag: the manifest stays. Delete by digest: every tag goes.
	if err := c.Delete(ctx, w.ref("factory/api:a")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resolve(ctx, w.ref("factory/api:a")); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("a deleted tag: %v", err)
	}
	if _, err := c.Resolve(ctx, w.ref("factory/api:b")); err != nil {
		t.Fatalf("another tag of it: %v", err)
	}
	if err := c.Delete(ctx, w.ref("factory/api@"+string(m.Digest))); err != nil {
		t.Fatal(err)
	}
	if tags, err := c.Tags(ctx, w.ref("factory/api")); err != nil || len(tags) != 0 {
		t.Fatalf("tags after deleting the manifest: %v %v", tags, err)
	}
	// A blob of the repository, deleted, is not served there any more.
	layer := oci.Descriptor{Digest: blob.DigestOf(nil)}
	_ = oci.Walk(ctx, src, m, func(d oci.Descriptor, k oci.WalkKind) error {
		if k == oci.WalkBlob && d.MediaType == oci.MediaTypeImageLayerGz {
			layer = d
		}
		return nil
	})
	if r := w.do(http.MethodDelete, "/v2/factory/api/blobs/"+string(layer.Digest), personToken, nil, nil); r.StatusCode != http.StatusAccepted {
		t.Fatalf("delete blob: %d", r.StatusCode)
	}
	if r := w.do(http.MethodGet, "/v2/factory/api/blobs/"+string(layer.Digest), personToken, nil, nil); r.StatusCode != http.StatusNotFound || code(t, r) != "BLOB_UNKNOWN" {
		t.Fatalf("a deleted blob: %d", r.StatusCode)
	}
}
