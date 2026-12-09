package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	siteOnce sync.Once
	siteKey  *TestSite
)

// testSite returns a fresh site directory sharing one generated key (RSA-3072 is slow).
func testSite(t *testing.T) *TestSite {
	t.Helper()
	siteOnce.Do(func() {
		s, err := NewTestSite("")
		if err != nil {
			t.Fatal(err)
		}
		siteKey = s
	})
	s := *siteKey
	s.Dir = t.TempDir()
	t.Cleanup(SetKeyForTest(s.SPKI))
	return &s
}

func client(s *TestSite) *Client {
	c := NewClient("syre-test")
	c.Bases = []string{s.URL()}
	return c
}

var plats = []Platform{{"darwin", "arm64"}, {"linux", "amd64"}, {"windows", "amd64"}}

func TestLatestAndDownload(t *testing.T) {
	s := testSite(t)
	files := map[string][]byte{"syre": []byte("hub"), "syred": []byte("daemon")}
	if err := s.Publish("0.6.0", plats, files, true); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := client(s)
	p, err := c.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p.Version != "0.6.0" {
		t.Fatalf("version %q", p.Version)
	}
	signed, err := c.Sums(ctx, p.Version)
	if err != nil {
		t.Fatal(err)
	}
	for _, pl := range plats {
		name := ArchiveName("0.6.0", pl)
		dst := filepath.Join(t.TempDir(), name)
		if err := c.Download(ctx, "0.6.0", name, signed.Sums[name], dst, nil); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		if err := ExtractBinaries(dst, out, ExeName("syred", pl)); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(filepath.Join(out, ExeName("syred", pl)))
		if string(got) != "daemon" {
			t.Fatalf("%s: syred = %q", pl, got)
		}
	}
}

func TestNoRelease(t *testing.T) {
	s := testSite(t)
	if _, err := client(s).Latest(context.Background()); !errors.Is(err, ErrNoRelease) {
		t.Fatalf("err = %v, want ErrNoRelease", err)
	}
}

func TestTamperedPointer(t *testing.T) {
	s := testSite(t)
	if err := s.Publish("0.6.0", plats, map[string][]byte{"syre": nil, "syred": nil}, true); err != nil {
		t.Fatal(err)
	}
	ptr := filepath.Join(s.Dir, "latest", "LATEST")
	raw, _ := os.ReadFile(ptr)
	cases := map[string]string{
		"version changed": strings.Replace(string(raw), "0.6.0", "0.9.0", 1),
		"extra line":      string(raw) + "x\n",
		"no final LF":     strings.TrimSuffix(string(raw), "\n"),
		"two lines":       strings.Join(strings.SplitN(string(raw), "\n", 3)[:2], "\n") + "\n",
	}
	for name, body := range cases {
		if err := os.WriteFile(ptr, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := client(s).Latest(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTamperedSumsAndArchive(t *testing.T) {
	s := testSite(t)
	if err := s.Publish("0.6.0", plats, map[string][]byte{"syre": []byte("a"), "syred": []byte("b")}, true); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := client(s)
	signed, err := c.Sums(ctx, "0.6.0")
	if err != nil {
		t.Fatal(err)
	}
	name := ArchiveName("0.6.0", plats[1])
	if err := os.WriteFile(filepath.Join(s.Dir, "0.6.0", name), []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), name)
	if err := c.Download(ctx, "0.6.0", name, signed.Sums[name], dst, nil); err == nil {
		t.Fatal("tampered archive accepted")
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("tampered archive left on disk")
	}
	sums := filepath.Join(s.Dir, "0.6.0", "SHA256SUMS")
	raw, _ := os.ReadFile(sums)
	if err := os.WriteFile(sums, append(raw, []byte(strings.Repeat("0", 64)+"  extra\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Sums(ctx, "0.6.0"); err == nil {
		t.Fatal("tampered SHA256SUMS accepted")
	}
}

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.6.0", "0.5.9", 1},
		{"v0.6.0", "0.6.0", 0},
		{"0.6.0-rc1", "0.6.0", -1},
		{"0.6.0-rc.2", "0.6.0-rc.10", -1},
		{"0.10.0", "0.9.9", 1},
		{"1.0.0", "dev", 1},
		{"dev", "0.1.0", -1},
	}
	for _, c := range cases {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestUpdatable(t *testing.T) {
	t.Setenv("SYRE_UPDATE_ANY_BUILD", "")
	for v, want := range map[string]bool{
		"0.6.0":                  true,
		"v0.6.0":                 true,
		"0.6.0-rc1":              true,
		"dev":                    false,
		"":                       false,
		"v0.5.0-12-g288b88f":     false,
		"v0.5.0-dirty":           false,
		"0.5.1-SNAPSHOT-928fccf": false,
	} {
		if got := Updatable(v); got != want {
			t.Errorf("Updatable(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestExtractRejectsNested(t *testing.T) {
	s := testSite(t)
	files := map[string][]byte{"syre": []byte("a")}
	if err := s.Publish("0.6.0", plats[1:2], files, false); err != nil {
		t.Fatal(err)
	}
	arch := filepath.Join(s.Dir, "0.6.0", ArchiveName("0.6.0", plats[1]))
	if err := ExtractBinaries(arch, t.TempDir(), "syred"); err == nil {
		t.Fatal("missing member not reported")
	}
}

// A site answering with a server error (an outage) moves the client to the fallback.
func TestServerErrorTriesFallback(t *testing.T) {
	s := testSite(t)
	if err := s.Publish("0.6.0", plats, map[string][]byte{"syre": []byte("hub"), "syred": []byte("daemon")}, true); err != nil {
		t.Fatal(err)
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	c := client(s)
	c.Bases = []string{down.URL, s.URL()}
	p, err := c.Latest(context.Background())
	if err != nil || p.Version != "0.6.0" {
		t.Fatalf("Latest = %+v, %v; want 0.6.0 from the fallback", p, err)
	}
}

// A download writes a temp file of its own: another download of the same file (its
// ".part") is left alone, and never published in its place.
func TestWriteVerifiedOwnTempFile(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "syred.tar.gz")
	other := dst + ".part"
	if err := os.WriteFile(other, []byte("another download, half done"), 0o644); err != nil {
		t.Fatal(err)
	}
	data := []byte("the archive")
	sum := sha256.Sum256(data)
	if err := WriteVerified(bytes.NewReader(data), int64(len(data)), hex.EncodeToString(sum[:]), dst, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, data) {
		t.Fatalf("dst = %q", got)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "another download, half done" {
		t.Fatalf("the other download's file = %q, %v", got, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dst), ".*part*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}
