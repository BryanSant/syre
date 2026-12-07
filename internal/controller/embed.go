package controller

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"
)

//go:embed all:webdist
var embeddedWebFS embed.FS

// SPAHandler serves the embedded Solid 2.0 / Vite PWA static assets with index.html SPA fallback.
// Text assets go out gzip-compressed to browsers that accept it (SYR-3PQ3G): the PWA is
// often used from a phone over cellular or Tailscale, and the JS bundles shrink 3-4x.
//
// Only extensionless paths are client routes and get index.html. A missing file (a path
// with an extension) is a 404: a lazy chunk of an older build then fails as a failed
// import, which the app turns into a reload, and an old service worker's manifest fetch
// (ngsw.json) fails so that worker unregisters itself instead of serving its cache.
func SPAHandler() http.Handler {
	sub, err := fs.Sub(embeddedWebFS, "webdist")
	if err != nil {
		return http.NotFoundHandler()
	}
	fileServer := http.FileServer(http.FS(sub))
	gz := &gzipCache{fsys: sub}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", appContentSecurityPolicy(r.Host))
		cleanPath := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if cleanPath == "" || cleanPath == "." {
			cleanPath = "index.html"
		}

		if f, err := sub.Open(cleanPath); err == nil {
			stat, statErr := f.Stat()
			_ = f.Close()
			if statErr == nil && !stat.IsDir() {
				setAssetCacheHeaders(w.Header(), cleanPath)
				if gz.serve(w, r, cleanPath) {
					return
				}
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		// A missing file is not a client route (the root is, built or not).
		if cleanPath != "index.html" && path.Ext(cleanPath) != "" {
			setAssetCacheHeaders(w.Header(), "index.html") // a 404 is never cached
			http.NotFound(w, r)
			return
		}

		// Fallback to index.html for client-side routes. It names the current
		// build's hashed bundles, so it is never stored in HTTP caches.
		setAssetCacheHeaders(w.Header(), "index.html")
		if gz.serve(w, r, "index.html") {
			return
		}
		indexBytes, err := fs.ReadFile(sub, "index.html")
		if err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Syre API is running. Build the web UI (`make web`) to serve the embedded PWA.\n"))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(indexBytes)
	})
}

// appContentSecurityPolicy is the Content-Security-Policy of the app shell (index.html,
// and the service worker it registers). Everything the app loads comes from the hub's
// own origin; what is wider than 'self', and why:
//   - style-src-attr 'unsafe-inline': Solid's templates, the views and mermaid's SVG carry
//     style="" attributes (sizes, colors, transforms). Style attributes cannot run script.
//   - style-src-elem 'unsafe-inline': solid-sonner (toasts) and xterm insert <style>
//     elements at run time, with content no hash can name in advance. Agent-written
//     Markdown never carries one: DOMPurify drops <style>.
//   - script-src 'wasm-unsafe-eval': Graphviz (@viz-js/viz) compiles WebAssembly. It
//     allows compiling wasm only, not eval() or new Function().
//   - img-src data: blob: https: the diagrams are data: SVG images, pasted images are blob:
//     previews, and a Markdown document may show its own https images (no referrer).
//   - connect-src ws:// and wss:// for the request's host: the live socket, named
//     explicitly for WebViews whose 'self' does not cover WebSocket URLs.
//
// No inline script is allowed: the theme bootstrap is a file (theme-init.js). The desktop
// app's host object (window.__syreHost) and its events are injected through the WebView's
// own script APIs, which a page's CSP does not apply to.
func appContentSecurityPolicy(host string) string {
	connect := "'self'"
	if safeCSPHost(host) {
		connect += " ws://" + host + " wss://" + host
	}
	return "default-src 'self'; " +
		"script-src 'self' 'wasm-unsafe-eval'; " +
		"style-src 'self'; " +
		"style-src-elem 'self' 'unsafe-inline'; " +
		"style-src-attr 'unsafe-inline'; " +
		"img-src 'self' data: blob: https:; " +
		"font-src 'self'; " +
		"connect-src " + connect + "; " +
		"worker-src 'self'; " +
		"manifest-src 'self'; " +
		"object-src 'none'; " +
		"base-uri 'self'; " +
		"form-action 'self'; " +
		"frame-ancestors 'none'"
}

// safeCSPHost reports whether a Host header can go into a CSP source expression as is:
// a host name or IP literal with an optional port, nothing that could end the directive.
func safeCSPHost(host string) bool {
	if host == "" || len(host) > 255 {
		return false
	}
	for i := range len(host) {
		c := host[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			c == '.' || c == '-' || c == ':' || c == '[' || c == ']') {
			return false
		}
	}
	return true
}

// setAssetCacheHeaders sets explicit HTTP caching rules so WebViews and browsers never
// keep stale HTML or unhashed assets across Syre upgrades. Content-hashed Vite build
// chunks under assets/ are immutable; everything else (index.html, sw.js, icons,
// manifest) is never stored in HTTP disk caches.
func setAssetCacheHeaders(h http.Header, cleanPath string) {
	if isHashedAsset(cleanPath) {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
		return
	}
	h.Set("Cache-Control", "no-store, no-cache, must-revalidate")
	h.Set("Pragma", "no-cache")
}

// isHashedAsset reports whether cleanPath is a content-hashed Vite build chunk
// directly under assets/ (e.g. "assets/index-DyPWoa1m.js", "assets/index-PCK0JL8O.css",
// "assets/typescript-bsJCZSQ-.js").
func isHashedAsset(cleanPath string) bool {
	name, ok := strings.CutPrefix(cleanPath, "assets/")
	if !ok || strings.Contains(name, "/") {
		return false
	}
	ext := path.Ext(name)
	switch ext {
	case ".js", ".mjs", ".css", ".woff2", ".woff", ".ttf":
	default:
		return false
	}
	stem := strings.TrimSuffix(name, ext)
	if len(stem) <= 9 || stem[len(stem)-9] != '-' {
		return false
	}
	hash := stem[len(stem)-8:]
	for i := range len(hash) {
		c := hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// gzipMinSize is the smallest asset worth compressing.
const gzipMinSize = 1024

// compressibleExt are the asset types that compress well (images and fonts don't).
var compressibleExt = map[string]bool{
	".js": true, ".mjs": true, ".css": true, ".html": true, ".json": true, ".webmanifest": true,
	".svg": true, ".txt": true, ".map": true, ".xml": true,
}

// gzipCache compresses each embedded text asset once, on first request, and keeps the
// result: the embedded files never change while the hub runs.
type gzipCache struct {
	fsys fs.FS
	mu   sync.Mutex
	m    map[string][]byte // name -> gzip bytes (nil: not worth compressing)
}

// serve writes the gzip variant of name when the request accepts it; false means the
// caller serves the plain file (a range request, no gzip in Accept-Encoding, an asset
// that isn't text or is too small).
func (c *gzipCache) serve(w http.ResponseWriter, r *http.Request, name string) bool {
	ext := path.Ext(name)
	if !compressibleExt[ext] {
		return false
	}
	// Whatever is served, a cache must key it by Accept-Encoding.
	w.Header().Add("Vary", "Accept-Encoding")
	if r.Header.Get("Range") != "" || !acceptsGzip(r.Header.Get("Accept-Encoding")) {
		return false
	}
	body := c.get(name)
	if body == nil {
		return false
	}
	ctype := mime.TypeByExtension(ext)
	if ext == ".webmanifest" {
		ctype = "application/manifest+json"
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Encoding", "gzip")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
	return true
}

func (c *gzipCache) get(name string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if body, ok := c.m[name]; ok {
		return body
	}
	if c.m == nil {
		c.m = map[string][]byte{}
	}
	raw, err := fs.ReadFile(c.fsys, name)
	if err != nil || len(raw) < gzipMinSize {
		c.m[name] = nil
		return nil
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	if buf.Len() >= len(raw) {
		c.m[name] = nil
		return nil
	}
	c.m[name] = buf.Bytes()
	return c.m[name]
}

// acceptsGzip reports whether an Accept-Encoding header allows gzip (q=0 refuses it).
func acceptsGzip(h string) bool {
	for _, part := range strings.Split(h, ",") {
		enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		enc = strings.ToLower(strings.TrimSpace(enc))
		if enc != "gzip" && enc != "*" {
			continue
		}
		q := strings.TrimSpace(params)
		if v, ok := strings.CutPrefix(q, "q="); ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f == 0 {
				return false
			}
		}
		return true
	}
	return false
}
