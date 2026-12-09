package oci_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/oci"
)

func TestParseReference(t *testing.T) {
	d := "sha256:" + strings.Repeat("ab", 32)
	for _, tc := range []struct {
		in   string
		want oci.Reference
		bad  bool
	}{
		{in: "hub.example:8420/factory/api:v1", want: oci.Reference{Registry: "hub.example:8420", Repository: "factory/api", Tag: "v1"}},
		{in: "localhost/factory/api", want: oci.Reference{Registry: "localhost", Repository: "factory/api", Tag: "latest"}},
		{in: "ghcr.io/o/r@" + d, want: oci.Reference{Registry: "ghcr.io", Repository: "o/r", Digest: blob.Digest(d)}},
		{in: "127.0.0.1:5000/a/b:t@" + d, want: oci.Reference{Registry: "127.0.0.1:5000", Repository: "a/b", Tag: "t", Digest: blob.Digest(d)}},
		{in: "factory/api:v1", bad: true}, // no registry host
		{in: "hub.example/Factory/api", bad: true},
		{in: "hub.example/a/b:-bad", bad: true},
		{in: "hub.example/a@sha256:short", bad: true},
	} {
		got, err := oci.ParseReference(tc.in)
		if tc.bad {
			if !errors.Is(err, oci.ErrInvalidReference) {
				t.Errorf("%s: %v, want invalid", tc.in, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: %+v %v", tc.in, got, err)
		}
		if again, err := oci.ParseReference(got.String()); err != nil || again != got {
			t.Errorf("%s does not round-trip: %v", got, err)
		}
	}
}

func TestParseManifest(t *testing.T) {
	cfg := `{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` + strings.Repeat("1", 64) + `","size":2}`
	layer := `{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:` + strings.Repeat("2", 64) + `","size":3}`
	foreign := `{"mediaType":"application/vnd.docker.image.rootfs.foreign.diff.tar.gzip","digest":"sha256:` + strings.Repeat("3", 64) + `","size":4,"urls":["https://x"]}`
	m := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":` + cfg + `,"layers":[` + layer + `,` + foreign + `]}`
	p, err := oci.ParseManifest(oci.MediaTypeImageManifest, []byte(m))
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != oci.KindImage || len(p.Blobs) != 2 || p.ArtifactType != oci.MediaTypeImageConfig || p.Digest != blob.DigestOf([]byte(m)) {
		t.Fatalf("parsed %+v (a foreign layer is not the registry's to hold)", p)
	}
	// The body's type and the request's must agree; no type at all is invalid.
	if _, err := oci.ParseManifest(oci.MediaTypeImageIndex, []byte(m)); !errors.Is(err, oci.ErrInvalidManifest) {
		t.Fatalf("type mismatch: %v", err)
	}
	noType := strings.Replace(m, `"mediaType":"application/vnd.oci.image.manifest.v1+json",`, "", 1)
	if _, err := oci.ParseManifest("", []byte(noType)); !errors.Is(err, oci.ErrInvalidManifest) {
		t.Fatalf("no type: %v", err)
	}
	if p, err := oci.ParseManifest(oci.MediaTypeDockerManifest+"; charset=utf-8", []byte(noType)); err != nil || p.Kind != oci.KindImage {
		t.Fatalf("a Docker manifest without its own type field: %+v %v", p, err)
	}
	idx := `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.list.v2+json","manifests":[` + layer + `]}`
	if p, err := oci.ParseManifest("", []byte(idx)); err != nil || p.Kind != oci.KindIndex || len(p.Manifests) != 1 {
		t.Fatalf("manifest list: %+v %v", p, err)
	}
	bad := strings.Replace(m, strings.Repeat("2", 64), "zz", 1)
	if _, err := oci.ParseManifest("", []byte(bad)); !errors.Is(err, oci.ErrInvalidManifest) {
		t.Fatalf("a bad layer digest: %v", err)
	}
}

// tarFile is one file of a test tar (a symlink when link is set).
type tarFile struct {
	name, link string
	body       []byte
}

func writeTar(t *testing.T, files []tarFile) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "image.tar")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, tf := range files {
		h := &tar.Header{Name: tf.name, Mode: 0o644, Size: int64(len(tf.body)), Typeflag: tar.TypeReg}
		if tf.link != "" {
			h = &tar.Header{Name: tf.name, Linkname: tf.link, Mode: 0o777, Typeflag: tar.TypeSymlink}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if tf.link == "" {
			if _, err := tw.Write(tf.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

// A docker-archive as `docker save` wrote it before Docker 25: manifest.json, a config
// file, layer tars (a repeated layer as a symlink), read as OCI.
func TestDockerArchive(t *testing.T) {
	ctx := context.Background()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("compressed layer"))
	_ = zw.Close()
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	layer1 := bytes.Repeat([]byte("layer one "), 300)
	path := writeTar(t, []tarFile{
		{name: "abc.json", body: config},
		{name: "l1/layer.tar", body: layer1},
		{name: "l2/layer.tar", body: gz.Bytes()},
		{name: "l3/layer.tar", link: "../l1/layer.tar"},
		{name: "manifest.json", body: []byte(`[{"Config":"abc.json","RepoTags":["api:v1","api:latest"],"Layers":["l1/layer.tar","l2/layer.tar","l3/layer.tar"]}]`)},
	})
	a, err := oci.OpenArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := oci.Root(ctx, a, ""); err == nil {
		t.Fatal("two names, none asked for: no root")
	}
	root, err := oci.Root(ctx, a, "api:latest")
	if err != nil {
		t.Fatal(err)
	}
	var blobs []oci.Descriptor
	if err := oci.Walk(ctx, a, root, func(d oci.Descriptor, k oci.WalkKind) error {
		if k == oci.WalkBlob {
			blobs = append(blobs, d)
		}
		rc, err := a.Open(ctx, d)
		if err != nil {
			return err
		}
		defer rc.Close()
		v := blob.NewHasher()
		if _, err := io.Copy(v, rc); err != nil {
			return err
		}
		return v.Check(d.Digest, d.Size)
	}); err != nil {
		t.Fatal(err)
	}
	// The config and two distinct layers (the symlink is layer one again).
	if len(blobs) != 3 || blobs[0].Digest != blob.DigestOf(config) || blobs[1].Digest != blob.DigestOf(layer1) ||
		blobs[1].MediaType != oci.MediaTypeImageLayer || blobs[2].MediaType != oci.MediaTypeImageLayerGz {
		t.Fatalf("blobs %+v", blobs)
	}
	// Not an image archive at all.
	if _, err := oci.OpenArchive(writeTar(t, []tarFile{{name: "x", body: []byte("y")}})); err == nil {
		t.Fatal("opened a tar that holds no image")
	}
}

// Transfer copies an archive's image into a layout with no registry between them, then
// from that layout into another that already holds part of it (what it holds is not
// read again); the platform is read from the config.
func TestTransferBetweenLayouts(t *testing.T) {
	ctx := context.Background()
	config := []byte(`{"architecture":"arm64","os":"linux"}`)
	layer := bytes.Repeat([]byte("layer "), 500)
	path := writeTar(t, []tarFile{
		{name: "c.json", body: config},
		{name: "l/layer.tar", body: layer},
		{name: "manifest.json", body: []byte(`[{"Config":"c.json","RepoTags":["api:v1"],"Layers":["l/layer.tar"]}]`)},
	})
	a, err := oci.OpenArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	root, err := oci.Root(ctx, a, "")
	if err != nil {
		t.Fatal(err)
	}
	l1, err := oci.CreateLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := oci.Transfer(ctx, a, root, l1); err != nil {
		t.Fatal(err)
	}
	for _, d := range []blob.Digest{root.Digest, blob.DigestOf(config), blob.DigestOf(layer)} {
		if _, err := os.Stat(l1.BlobPath(d)); err != nil {
			t.Fatalf("%s not in the layout: %v", d, err)
		}
	}
	if p, err := oci.ImagePlatform(ctx, l1, root); err != nil || p.OS != "linux" || p.Architecture != "arm64" {
		t.Fatalf("platform %+v %v", p, err)
	}
	// A second layout already holding the config: only the rest is read from the source.
	l2, err := oci.CreateLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc := oci.Descriptor{MediaType: oci.MediaTypeImageConfig, Digest: blob.DigestOf(config), Size: int64(len(config))}
	if err := l2.Write(ctx, cfgDesc, bytes.NewReader(config)); err != nil {
		t.Fatal(err)
	}
	src := &countingSource{Source: l1}
	if err := oci.Transfer(ctx, src, root, l2); err != nil {
		t.Fatal(err)
	}
	if src.opened[cfgDesc.Digest] != 0 || src.opened[blob.DigestOf(layer)] != 1 {
		t.Fatalf("opened %v", src.opened)
	}
	// Content that does not match its digest is not written.
	bad, err := oci.CreateLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lie := root
	lie.Digest = blob.DigestOf([]byte("something else"))
	if err := oci.Transfer(ctx, l1, lie, bad); err == nil {
		t.Fatal("a manifest that is not its digest was transferred")
	}
}

type countingSource struct {
	oci.Source
	opened map[blob.Digest]int
}

func (c *countingSource) Open(ctx context.Context, d oci.Descriptor) (io.ReadCloser, error) {
	if c.opened == nil {
		c.opened = map[blob.Digest]int{}
	}
	c.opened[d.Digest]++
	return c.Source.Open(ctx, d)
}

// A registry that signs in with the Docker token protocol (GHCR, Docker Hub): the client
// gets a token for the scope from the challenge's realm, with its credential, once.
func TestBearerTokenFlow(t *testing.T) {
	var tokens atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if u, p, ok := r.BasicAuth(); !ok || u != "bryan" || p != "pat" || r.URL.Query().Get("scope") != "repository:o/r:pull" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			tokens.Add(1)
			_, _ = io.WriteString(w, `{"token":"t-1"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer t-1" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="test",scope="repository:o/r:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", oci.MediaTypeImageIndex)
		_, _ = io.WriteString(w, `{"schemaVersion":2,"mediaType":"`+oci.MediaTypeImageIndex+`","manifests":[]}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	ref, err := oci.ParseReference(u.Host + "/o/r:v1")
	if err != nil {
		t.Fatal(err)
	}
	c := &oci.Client{Credentials: oci.Credentials{u.Host: {Username: "bryan", Password: "pat"}}}
	for range 3 {
		if _, _, err := c.GetManifest(context.Background(), ref); err != nil {
			t.Fatal(err)
		}
	}
	if n := tokens.Load(); n != 1 {
		t.Fatalf("%d token requests, want 1", n)
	}
	// A wrong password: the token service refuses, and so does the client.
	bad := &oci.Client{Credentials: oci.Credentials{u.Host: {Username: "bryan", Password: "nope"}}}
	if _, _, err := bad.GetManifest(context.Background(), ref); !errors.Is(err, oci.ErrUnauthorized) {
		t.Fatalf("a refused credential: %v", err)
	}
}
