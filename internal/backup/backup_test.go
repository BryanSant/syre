package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeArchive writes a tar.gz of entries (name → content) with a manifest listing files.
func writeArchive(t *testing.T, entries map[string]string, files []File, format int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "b.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	add := func(name, body string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range entries {
		add(name, body)
	}
	raw, _ := json.Marshal(Manifest{Format: format, Files: files})
	add(manifestName, string(raw))
	_ = tw.Close()
	_ = zw.Close()
	_ = f.Close()
	return p
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// Extract refuses what would leave its directory, files that do not match the manifest,
// files the manifest does not list, and another format.
func TestExtractRefusals(t *testing.T) {
	ctx := context.Background()
	good := File{Path: "hub/syre.db", Role: RoleDatabase, Size: 2, SHA256: sum("db")}
	if _, err := Extract(ctx, writeArchive(t, map[string]string{"hub/syre.db": "db"}, []File{good}, Format), t.TempDir()); err != nil {
		t.Fatalf("a good archive: %v", err)
	}
	for name, c := range map[string]struct {
		entries map[string]string
		files   []File
		format  int
		want    string
	}{
		"traversal":  {map[string]string{"../evil": "x"}, nil, Format, "unexpected path"},
		"absolute":   {map[string]string{"/etc/evil": "x"}, nil, Format, "unexpected path"},
		"outside":    {map[string]string{"other/x": "x"}, nil, Format, "unexpected path"},
		"tampered":   {map[string]string{"hub/syre.db": "DB"}, []File{good}, Format, "checksum"},
		"missing":    {map[string]string{}, []File{good}, Format, "lacks"},
		"unlisted":   {map[string]string{"hub/syre.db": "db", "hub/extra": "x"}, []File{good}, Format, "does not list"},
		"new format": {map[string]string{"hub/syre.db": "db"}, []File{good}, Format + 1, "format"},
	} {
		_, err := Extract(ctx, writeArchive(t, c.entries, c.files, c.format), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := EmptyHome(filepath.Join(t.TempDir(), "none")); err != nil {
		t.Fatalf("a missing home: %v", err)
	}
	full := t.TempDir()
	_ = os.WriteFile(filepath.Join(full, "x"), nil, 0o600)
	if err := EmptyHome(full); err == nil {
		t.Fatal("a full home")
	}
}
