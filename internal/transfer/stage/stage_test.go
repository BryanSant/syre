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
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/transferkey"
)

func grant(kind protocol.TransferKind, enc protocol.TransferEncoding, max int64) protocol.TransferGrant {
	now := time.Now().UTC()
	return protocol.TransferGrant{TransferID: "01890a5d-ac96-774b-bcce-b302099a8000", Kind: kind, Encoding: enc,
		Dest: string(kind) + "-01890a5d-ac96-774b-bcce-b302099a8000", MaxBytes: max, IssuedAt: now, NotAfter: now.Add(time.Minute)}
}

func encode(t *testing.T, enc protocol.TransferEncoding, data []byte) []byte {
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

// filesTar is a files transfer's tarball, sent as it is (encoding none).
func filesTar(t *testing.T) []byte {
	t.Helper()
	return tarOf(t, map[string]string{"bin/tool": "a binary", "logs/run.log": "hello\n"})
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

func TestReceiveFilesAndCommit(t *testing.T) {
	state := t.TempDir()
	b := filesTar(t)
	g := grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, int64(len(b)))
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
		t.Fatal("committed tarball differs")
	}
}

func TestReceiveFilesZstd(t *testing.T) {
	state := t.TempDir()
	tb := tarOf(t, map[string]string{"src/main.go": "package main\n", "README.md": "hi\n"})
	enc := encode(t, protocol.TransferEncodingZstd, tb)
	g := grant(protocol.TransferKindFiles, protocol.TransferEncodingZstd, int64(len(tb)))
	rec, err := Receive(context.Background(), state, g, protocol.TransferPathRelay, bytes.NewReader(enc))
	if err != nil {
		t.Fatal(err)
	}
	if rec.EncodedBytes != int64(len(enc)) || rec.DecodedBytes != int64(len(tb)) || rec.SHA256 != sum(tb) || rec.Encoding != protocol.TransferEncodingZstd {
		t.Fatalf("receipt %+v", rec)
	}
}

// Failures leave nothing staged.
func TestReceiveRefusals(t *testing.T) {
	b := filesTar(t)
	tb := tarOf(t, map[string]string{"a": "aaaa"})
	cases := []struct {
		name string
		g    protocol.TransferGrant
		data []byte
		want error
	}{
		{"over the cap", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, int64(len(b))-1), b, encoding.ErrTooLarge},
		{"zstd grant, plain stream", grant(protocol.TransferKindFiles, protocol.TransferEncodingZstd, 1<<20), tb, encoding.ErrCorrupt},
		{"none grant, zstd stream", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<20), encode(t, protocol.TransferEncodingZstd, tb), ErrBadTar},
		{"not a tarball", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<20), []byte("# v2 git bundle\nnonsense"), ErrBadTar},
		{"unknown kind", grant("bundle", protocol.TransferEncodingNone, 1<<20), tb, transferkey.ErrMalformed},
		{"path traversal", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<20), tarOf(t, map[string]string{"../evil": "x"}), ErrBadTar},
		{"absolute path", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<20), tarOf(t, map[string]string{"/etc/evil": "x"}), ErrBadTar},
		{"escaping symlink", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<20),
			tarOf(t, nil, &tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}), ErrBadTar},
		{"entry under a symlink", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<20),
			tarOf(t, nil,
				// Each link stays inside on paper; through x/y/a (really z) the second leaves.
				&tar.Header{Name: "x/y/a", Typeflag: tar.TypeSymlink, Linkname: "../../z"},
				&tar.Header{Name: "x/y/a/b", Typeflag: tar.TypeSymlink, Linkname: "../../../etc"}), ErrBadTar},
		{"device", grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<20),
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
	_, err := Receive(context.Background(), state, grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, 1<<30), protocol.TransferPathDirect, bytes.NewReader(nil))
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("err %v", err)
	}
}

func TestReceiveRefusesAStagedName(t *testing.T) {
	state := t.TempDir()
	b := filesTar(t)
	g := grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, int64(len(b)))
	if _, err := Receive(context.Background(), state, g, "direct", bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	if _, err := Receive(context.Background(), state, g, "direct", bytes.NewReader(b)); !errors.Is(err, transferkey.ErrUsed) {
		t.Fatalf("second receive: %v", err)
	}
}

func TestCommitMismatchDiscards(t *testing.T) {
	state := t.TempDir()
	b := filesTar(t)
	g := grant(protocol.TransferKindFiles, protocol.TransferEncodingNone, int64(len(b)))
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
