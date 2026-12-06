package controller

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/gzip"
)

func TestAcceptsGzip(t *testing.T) {
	t.Parallel()
	for h, want := range map[string]bool{
		"gzip, deflate, br": true, "br;q=1.0, gzip;q=0.8": true, "*": true, "GZIP": true,
		"": false, "br": false, "gzip;q=0": false, "identity": false,
	} {
		if got := acceptsGzip(h); got != want {
			t.Errorf("acceptsGzip(%q) = %v", h, got)
		}
	}
}

// Text assets go out gzip-compressed with Vary when the browser accepts it (SYR-3PQ3G);
// a range request, a browser without gzip and small or binary assets get the plain file.
func TestSPAServesCompressedAssets(t *testing.T) {
	t.Parallel()
	h := SPAHandler()
	get := func(path, enc string, hdr ...string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if enc != "" {
			req.Header.Set("Accept-Encoding", enc)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result()
	}
	// The largest embedded JS bundle (no `make web`: nothing to compress).
	asset, size := "", 0
	_ = fs.WalkDir(embeddedWebFS, "webdist", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && path.Ext(p) == ".js" {
			if info, err := d.Info(); err == nil && int(info.Size()) > size {
				asset, size = "/"+strings.TrimPrefix(p, "webdist/"), int(info.Size())
			}
		}
		return nil
	})
	if size < gzipMinSize {
		t.Skip("no embedded web UI (run `make web`)")
	}
	plain := get(asset, "")
	plainBody, _ := io.ReadAll(plain.Body)
	if plain.Header.Get("Content-Encoding") != "" || plain.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("plain: %v", plain.Header)
	}
	gz := get(asset, "gzip, br")
	if gz.Header.Get("Content-Encoding") != "gzip" || gz.Header.Get("Vary") != "Accept-Encoding" ||
		!strings.Contains(gz.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("gzip headers: %v", gz.Header)
	}
	t.Logf("%s: %d bytes, %d gzipped", asset, len(plainBody), gz.ContentLength)
	zr, err := gzip.NewReader(gz.Body)
	if err != nil {
		t.Fatal(err)
	}
	unzipped, _ := io.ReadAll(zr)
	if !bytes.Equal(unzipped, plainBody) {
		t.Fatal("the gzip body is not the asset")
	}
	// A client-side route still gets index.html.
	if r := get("/work/t7qk3m", "gzip"); r.StatusCode != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("SPA fallback: %d %v", r.StatusCode, r.Header)
	}
	if r := get(asset, "gzip", "Range", "bytes=0-10"); r.Header.Get("Content-Encoding") != "" {
		t.Fatalf("range request compressed: %v", r.Header)
	}
	if r := get(asset, "gzip;q=0"); r.Header.Get("Content-Encoding") != "" {
		t.Fatalf("q=0 compressed: %v", r.Header)
	}
}

func TestIsHashedAsset(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"main-AV5PXOIR.js":                      true,
		"styles-4PNTKCMK.css":                   true,
		"chunk-Ab12Cd34.mjs":                    true,
		"swimlanesDiagram-UCCPES4V-RBexpdf6.js": true,
		"index.html":                            false,
		"ngsw-worker.js":                        false,
		"ngsw.json":                             false,
		"favicon.ico":                           false,
		"logo.svg":                              false,
		"manifest.webmanifest":                  false,
		"agents/claude.svg":                     false,
		"monaco/vs/loader.js":                   false,
		"monaco/vs/editor-12345678.js":          false,
		"app-short.js":                          false,
		"main-1234567_.js":                      false,
	}
	for p, want := range cases {
		if got := isHashedAsset(p); got != want {
			t.Errorf("isHashedAsset(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestSPACacheHeaders(t *testing.T) {
	t.Parallel()
	h := SPAHandler()
	get := func(p string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result()
	}

	// index.html and SPA routes must never be stored in HTTP caches.
	for _, p := range []string{"/", "/index.html", "/work/t7qk3m"} {
		r := get(p)
		if got := r.Header.Get("Cache-Control"); got != "no-store, no-cache, must-revalidate" {
			t.Errorf("GET %s Cache-Control = %q, want no-store, no-cache, must-revalidate", p, got)
		}
		if got := r.Header.Get("Pragma"); got != "no-cache" {
			t.Errorf("GET %s Pragma = %q, want no-cache", p, got)
		}
	}

	// Verify embedded hashed vs unhashed assets if webdist is built.
	var hashed, unhashed string
	_ = fs.WalkDir(embeddedWebFS, "webdist", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // an unreadable entry is skipped
		}
		rel := strings.TrimPrefix(p, "webdist/")
		if rel == ".gitkeep" {
			return nil
		}
		if hashed == "" && isHashedAsset(rel) {
			hashed = "/" + rel
		}
		if unhashed == "" && !isHashedAsset(rel) && rel != "index.html" {
			unhashed = "/" + rel
		}
		return nil
	})
	if hashed != "" {
		if got := get(hashed).Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("GET %s Cache-Control = %q, want immutable", hashed, got)
		}
	}
	if unhashed != "" {
		if got := get(unhashed).Header.Get("Cache-Control"); got != "no-store, no-cache, must-revalidate" {
			t.Errorf("GET %s Cache-Control = %q, want no-store", unhashed, got)
		}
	}
}

// The browser socket takes permessage-deflate but with no context across messages
// (SYR-3PQ3G: BREACH), in both directions.
func TestBrowserSocketCompressesEachMessageAlone(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(cs.ts.URL, "http")+"/ws/client", &websocket.DialOptions{
		CompressionMode: websocket.CompressionContextTakeover, // what a browser offers
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ext := resp.Header.Get("Sec-WebSocket-Extensions")
	for _, want := range []string{"permessage-deflate", "server_no_context_takeover", "client_no_context_takeover"} {
		if !strings.Contains(ext, want) {
			t.Fatalf("Sec-WebSocket-Extensions %q lacks %s", ext, want)
		}
	}
}
