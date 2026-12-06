package payload

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFilesTransferPayload(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "sub", "b.txt"), []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "ignored.txt"), []byte("skip"), 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "files.tar")
	prep, err := Files(t.Context(), base, []string{"a.txt", "sub"}, out)
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if prep.Files != 2 || prep.Bytes == 0 || prep.SHA256 == "" {
		t.Fatalf("unexpected prepared: %+v", prep)
	}

	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	var got []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, h.Name)
	}
	if !slices.Equal(got, []string{"a.txt", "sub/b.txt"}) {
		t.Fatalf("tar entries = %v, want [a.txt sub/b.txt]", got)
	}

	// Path traversal and absolute paths must be rejected.
	for _, bad := range []string{"../escape.txt", "/etc/passwd", ""} {
		badOut := filepath.Join(t.TempDir(), "bad.tar")
		if _, err := Files(t.Context(), base, []string{bad}, badOut); err == nil {
			t.Errorf("expected error for bad path %q", bad)
		}
	}
}
