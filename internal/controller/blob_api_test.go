package controller

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/config"
)

// PUT /api/blobs/{digest} takes a machine credential only and stores the body when it
// matches the digest; GET (and HEAD) serve it to a machine or a person. A mismatch is a
// 400 and leaves nothing.
func TestBlobAPI(t *testing.T) {
	t.Parallel()
	blobDir := filepath.Join(t.TempDir(), "blobs")
	srv, ts, _ := newMachineAuthServerWith(t, func(c *config.ControllerConfig) {
		c.Blobs.Dir = blobDir
		c.Blobs.MaxSizeMB = 1
	})
	cred := testMachineCredential(t, srv, wA)
	data := bytes.Repeat([]byte("release binary "), 1000)
	dg := blob.DigestOf(data)
	put := func(bearer string, body []byte, digest string) *http.Response {
		h := map[string]string{"Content-Type": "application/octet-stream"}
		if bearer != "" {
			h["Authorization"] = "Bearer " + bearer
		}
		return doReq(t, http.MethodPut, ts.URL+"/api/blobs/"+digest, bytes.NewReader(body), h)
	}

	// No credential, or a person's (the recovery key): refused.
	if r := put("", data, string(dg)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous put: %d", r.StatusCode)
	}
	if r := put(machineAdminTok, data, string(dg)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a person's put: %d", r.StatusCode)
	}
	// Bytes that are not the digest's: 400, nothing kept.
	if r := put(cred, []byte("tampered"), string(dg)); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatched put: %d", r.StatusCode)
	}
	if _, err := srv.hub.mods.blobs.Store().Stat(context.Background(), dg); err == nil {
		t.Fatal("a mismatched upload was kept")
	}
	if r := put(cred, data, "sha256:nothex"); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad digest: %d", r.StatusCode)
	}
	big := bytes.Repeat([]byte("x"), 1<<20+1)
	if r := put(cred, big, string(blob.DigestOf(big))); r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize put: %d", r.StatusCode)
	}
	// Stored once (201), then found (200).
	if r := put(cred, data, string(dg)); r.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("put: %d %s", r.StatusCode, b)
	}
	if r := put(cred, data, string(dg)); r.StatusCode != http.StatusOK {
		t.Fatalf("second put: %d", r.StatusCode)
	}

	get := func(method, bearer, query string) (*http.Response, []byte) {
		h := map[string]string{}
		if bearer != "" {
			h["Authorization"] = "Bearer " + bearer
		}
		r := doReq(t, method, ts.URL+"/api/blobs/"+string(dg)+query, nil, h)
		b, _ := io.ReadAll(r.Body)
		return r, b
	}
	if r, _ := get(http.MethodGet, "", ""); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous get: %d", r.StatusCode)
	}
	for _, bearer := range []string{cred, machineAdminTok} {
		r, b := get(http.MethodGet, bearer, "?name=api-linux-amd64")
		if r.StatusCode != http.StatusOK || !bytes.Equal(b, data) || r.Header.Get("Content-Type") != "application/octet-stream" ||
			r.Header.Get("Content-Disposition") != "attachment; filename=api-linux-amd64" || r.Header.Get("ETag") != `"`+string(dg)+`"` {
			t.Fatalf("get as %s: %d %v (%d bytes)", bearer[:4], r.StatusCode, r.Header, len(b))
		}
	}
	r, b := get(http.MethodHead, cred, "")
	if r.StatusCode != http.StatusOK || len(b) != 0 || r.Header.Get("Content-Length") != strconv.Itoa(len(data)) {
		t.Fatalf("head: %d %v", r.StatusCode, r.Header)
	}
	// A name that is a path is not used for the download.
	if r, _ := get(http.MethodGet, cred, "?name=../x"); r.Header.Get("Content-Disposition") != "" {
		t.Fatalf("path name used: %q", r.Header.Get("Content-Disposition"))
	}
	other := blob.DigestOf([]byte("absent"))
	if r := doReq(t, http.MethodGet, ts.URL+"/api/blobs/"+string(other), nil, map[string]string{"Authorization": "Bearer " + cred}); r.StatusCode != http.StatusNotFound {
		t.Fatalf("missing blob: %d", r.StatusCode)
	}
}
