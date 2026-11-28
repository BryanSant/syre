package stage

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/transferkey"
)

func grant(kind, enc string, max int64) protocol.TransferGrant {
	now := time.Now().UTC()
	return protocol.TransferGrant{TransferID: "01890a5d-ac96-774b-bcce-b302099a8000", Kind: kind, Encoding: enc,
		Dest: kind + "-01890a5d-ac96-774b-bcce-b302099a8000", MaxBytes: max, IssuedAt: now, NotAfter: now.Add(time.Minute)}
}

func encode(t *testing.T, enc string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := encoding.NewWriter(&buf, enc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarOf(t *testing.T, entries map[string]string, extra ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	for _, h := range extra {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func bundleBytes(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "one")
	run("bundle", "create", "-q", "b.bundle", "main")
	b, err := os.ReadFile(filepath.Join(dir, "b.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func staged(t *testing.T, state string) []string {
	t.Helper()
	ents, _ := os.ReadDir(Dir(state))
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func TestReceiveBundleAndCommit(t *testing.T) {
	state := t.TempDir()
	b := bundleBytes(t)
	g := grant(protocol.TransferKindBundle, encoding.None, int64(len(b)))
	rec, err := Receive(context.Background(), state, g, protocol.TransferPathDirect, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if !rec.OK || rec.DecodedBytes != int64(len(b)) || rec.EncodedBytes != int64(len(b)) || rec.SHA256 != sum(b) {
		t.Fatalf("receipt %+v", rec)
	}
	if _, err := os.Stat(ReadyPath(state, g.Dest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staged data is in place before the commit")
	}
	path, err := Commit(state, g.Dest, sum(b))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, b) {
		t.Fatal("committed bundle differs")
	}
}

func TestReceiveWorktreeZstd(t *testing.T) {
	state := t.TempDir()
	tb := tarOf(t, map[string]string{"src/main.go": "package main\n", "README.md": "hi\n"})
	enc := encode(t, encoding.Zstd, tb)
	g := grant(protocol.TransferKindWorktree, encoding.Zstd, int64(len(tb)))
	rec, err := Receive(context.Background(), state, g, protocol.TransferPathRelay, bytes.NewReader(enc))
	if err != nil {
		t.Fatal(err)
	}
	if rec.EncodedBytes != int64(len(enc)) || rec.DecodedBytes != int64(len(tb)) || rec.SHA256 != sum(tb) || rec.Encoding != encoding.Zstd {
		t.Fatalf("receipt %+v", rec)
	}
}

// Failures leave nothing staged.
func TestReceiveRefusals(t *testing.T) {
	b := bundleBytes(t)
	tb := tarOf(t, map[string]string{"a": "aaaa"})
	corrupt := bytes.Clone(b)
	corrupt[len(corrupt)-30] ^= 0xff // inside the pack
	cases := []struct {
		name string
		g    protocol.TransferGrant
		data []byte
		want error
	}{
		{"over the cap", grant(protocol.TransferKindBundle, encoding.None, int64(len(b))-1), b, encoding.ErrTooLarge},
		{"zstd grant, plain stream", grant(protocol.TransferKindWorktree, encoding.Zstd, 1<<20), tb, encoding.ErrCorrupt},
		{"none grant, zstd stream", grant(protocol.TransferKindWorktree, encoding.None, 1<<20), encode(t, encoding.Zstd, tb), ErrBadTar},
		{"corrupt pack", grant(protocol.TransferKindBundle, encoding.None, 1<<20), corrupt, ErrBadBundle},
		{"not a bundle", grant(protocol.TransferKindBundle, encoding.None, 1<<20), []byte("# v2 git bundle\nnonsense"), ErrBadBundle},
		{"path traversal", grant(protocol.TransferKindWorktree, encoding.None, 1<<20), tarOf(t, map[string]string{"../evil": "x"}), ErrBadTar},
		{"absolute path", grant(protocol.TransferKindWorktree, encoding.None, 1<<20), tarOf(t, map[string]string{"/etc/evil": "x"}), ErrBadTar},
		{"escaping symlink", grant(protocol.TransferKindWorktree, encoding.None, 1<<20),
			tarOf(t, nil, &tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}), ErrBadTar},
		{"device", grant(protocol.TransferKindWorktree, encoding.None, 1<<20),
			tarOf(t, nil, &tar.Header{Name: "dev", Typeflag: tar.TypeChar}), ErrBadTar},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state := t.TempDir()
			_, err := Receive(context.Background(), state, c.g, protocol.TransferPathDirect, bytes.NewReader(c.data))
			if !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
			if s := staged(t, state); len(s) != 0 {
				t.Fatalf("left staged: %v", s)
			}
		})
	}
}

func TestReceiveChecksFreeSpace(t *testing.T) {
	old := freeBytesFn
	freeBytesFn = func(string) (uint64, error) { return 1 << 20, nil }
	t.Cleanup(func() { freeBytesFn = old })
	state := t.TempDir()
	_, err := Receive(context.Background(), state, grant(protocol.TransferKindBundle, encoding.None, 1<<30), protocol.TransferPathDirect, bytes.NewReader(nil))
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("err %v", err)
	}
}

func TestReceiveRefusesAStagedName(t *testing.T) {
	state := t.TempDir()
	b := bundleBytes(t)
	g := grant(protocol.TransferKindBundle, encoding.None, int64(len(b)))
	if _, err := Receive(context.Background(), state, g, "direct", bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	if _, err := Receive(context.Background(), state, g, "direct", bytes.NewReader(b)); !errors.Is(err, transferkey.ErrUsed) {
		t.Fatalf("second receive: %v", err)
	}
}

func TestCommitMismatchDiscards(t *testing.T) {
	state := t.TempDir()
	b := bundleBytes(t)
	g := grant(protocol.TransferKindBundle, encoding.None, int64(len(b)))
	if _, err := Receive(context.Background(), state, g, "relay", io.NopCloser(bytes.NewReader(b))); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(state, g.Dest, sum([]byte("other"))); !errors.Is(err, ErrMismatch) {
		t.Fatalf("commit: %v", err)
	}
	if s := staged(t, state); len(s) != 0 {
		t.Fatalf("left staged: %v", s)
	}
	if _, err := Commit(state, g.Dest, sum(b)); !errors.Is(err, ErrNotStaged) {
		t.Fatalf("commit after discard: %v", err)
	}
}
