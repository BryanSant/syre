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
	if r := get("/command/t-1", "gzip"); r.StatusCode != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("SPA fallback: %d %v", r.StatusCode, r.Header)
	}
	if r := get(asset, "gzip", "Range", "bytes=0-10"); r.Header.Get("Content-Encoding") != "" {
		t.Fatalf("range request compressed: %v", r.Header)
	}
	if r := get(asset, "gzip;q=0"); r.Header.Get("Content-Encoding") != "" {
		t.Fatalf("q=0 compressed: %v", r.Header)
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
