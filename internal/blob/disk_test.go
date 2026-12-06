package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newDisk(t *testing.T, max int64) *Disk {
	t.Helper()
	d, err := NewDisk(filepath.Join(t.TempDir(), "blobs"), max)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// files lists every file under the store's directory (blobs and temporary files).
func files(t *testing.T, d *Disk) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(d.Dir(), func(p string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			rel, _ := filepath.Rel(d.Dir(), p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

func TestParseDigest(t *testing.T) {
	good := DigestOf([]byte("x"))
	if d, err := ParseDigest(string(good)); err != nil || d != good || len(d.Hex()) != 64 {
		t.Fatalf("ParseDigest(%s) = %v %v", good, d, err)
	}
	for _, bad := range []string{"", "sha256:", "sha256:abc", "md5:" + good.Hex(), "SHA256:" + good.Hex(),
		"sha256:" + strings.ToUpper(good.Hex()), "sha256:" + good.Hex() + "0", "sha256:../../" + good.Hex()[6:]} {
		if _, err := ParseDigest(bad); !errors.Is(err, ErrInvalidDigest) {
			t.Errorf("ParseDigest(%q) = %v, want ErrInvalidDigest", bad, err)
		}
	}
}

// Put, Stat, Get, Walk and Delete round-trip a blob at <dir>/sha256/<2>/<hex>.
func TestDiskRoundTrip(t *testing.T) {
	ctx := context.Background()
	d := newDisk(t, 0)
	data := []byte("the api binary")
	dg := DigestOf(data)
	info, err := d.Put(ctx, dg, int64(len(data)), bytes.NewReader(data))
	if err != nil || info.Digest != dg || info.Size != int64(len(data)) || info.ModTime.IsZero() {
		t.Fatalf("Put = %+v %v", info, err)
	}
	if got := files(t, d); len(got) != 1 || got[0] != "sha256/"+dg.Hex()[:2]+"/"+dg.Hex() {
		t.Fatalf("files %v", got)
	}
	if st, err := d.Stat(ctx, dg); err != nil || st.Size != info.Size {
		t.Fatalf("Stat = %+v %v", st, err)
	}
	rc, gi, err := d.Get(ctx, dg)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, data) || gi.Size != int64(len(data)) {
		t.Fatalf("Get = %q %+v", got, gi)
	}

	// A second put of a stored digest does not read its reader.
	if _, err := d.Put(ctx, dg, -1, iotestErrReader{}); err != nil {
		t.Fatalf("put of a stored blob read its body: %v", err)
	}

	other := []byte("another")
	if _, err := d.Put(ctx, DigestOf(other), -1, bytes.NewReader(other)); err != nil {
		t.Fatal(err)
	}
	seen := map[Digest]int64{}
	if err := d.Walk(ctx, func(i Info) error { seen[i.Digest] = i.Size; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[dg] != int64(len(data)) || seen[DigestOf(other)] != int64(len(other)) {
		t.Fatalf("Walk saw %v", seen)
	}

	if err := d.Delete(ctx, dg); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Stat(ctx, dg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after Delete = %v", err)
	}
	if _, _, err := d.Get(ctx, dg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete = %v", err)
	}
	if err := d.Delete(ctx, dg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete = %v", err)
	}
	if _, err := d.Stat(ctx, "sha256:nope"); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("Stat of a bad digest = %v", err)
	}
}

type iotestErrReader struct{}

func (iotestErrReader) Read([]byte) (int, error) { return 0, errors.New("read") }

// Bytes that do not match the digest, or the announced size, or are too large, leave
// nothing behind: no blob and no temporary file.
func TestDiskPutRefusesBadBytes(t *testing.T) {
	ctx := context.Background()
	d := newDisk(t, 16)
	data := []byte("expected bytes")
	dg := DigestOf(data)
	for _, tc := range []struct {
		name string
		size int64
		body []byte
		want error
	}{
		{"wrong bytes", -1, []byte("tampered bytes"), ErrDigestMismatch},
		{"short", int64(len(data)), data[:4], ErrDigestMismatch},
		{"size lies", int64(len(data)) + 1, data, ErrDigestMismatch},
		{"announced too large", 17, data, ErrTooLarge},
		{"streams too much", -1, bytes.Repeat([]byte("x"), 40), ErrTooLarge},
	} {
		if _, err := d.Put(ctx, dg, tc.size, bytes.NewReader(tc.body)); !errors.Is(err, tc.want) {
			t.Errorf("%s: Put = %v, want %v", tc.name, err, tc.want)
		}
		if got := files(t, d); len(got) != 0 {
			t.Fatalf("%s left %v", tc.name, got)
		}
	}
	// A reader that fails mid-way, and a canceled context, leave nothing either.
	if _, err := d.Put(ctx, dg, -1, io.MultiReader(bytes.NewReader(data[:3]), iotestErrReader{})); err == nil {
		t.Fatal("a failing reader stored a blob")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.Put(cctx, dg, -1, bytes.NewReader(data)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Put = %v", err)
	}
	if got := files(t, d); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
	if _, err := d.Put(ctx, dg, int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatalf("the right bytes: %v", err)
	}
}

// Many puts of one digest at once all succeed and leave exactly the blob.
func TestDiskConcurrentPuts(t *testing.T) {
	ctx := context.Background()
	d := newDisk(t, 0)
	data := bytes.Repeat([]byte("artifact "), 64<<10) // 576 KiB
	dg := DigestOf(data)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			_, err := d.Put(ctx, dg, int64(len(data)), bytes.NewReader(data))
			errs <- err
		})
	}
	// A reader racing the puts sees no blob or the whole blob, never part of one.
	wg.Go(func() {
		for range 200 {
			if rc, info, err := d.Get(ctx, dg); err == nil {
				b, _ := io.ReadAll(rc)
				_ = rc.Close()
				if int64(len(b)) != info.Size || !bytes.Equal(b, data) {
					errs <- errors.New("a reader saw a partial blob")
				}
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := files(t, d); len(got) != 1 {
		t.Fatalf("files %v", got)
	}
}

// Opening the store removes temporary files a crash left behind, not fresh ones.
func TestDiskSweepsStaleTemp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blobs")
	d, err := NewDisk(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	dg := DigestOf([]byte("x"))
	shard := filepath.Join(dir, "sha256", dg.Hex()[:2])
	_ = os.MkdirAll(shard, 0o700)
	stale := filepath.Join(shard, "."+dg.Hex()+".tmp-1")
	fresh := filepath.Join(shard, "."+dg.Hex()+".tmp-2")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("part"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(stale, old, old)
	if _, err := NewDisk(dir, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp kept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh temp removed: %v", err)
	}
	n := 0
	_ = d.Walk(context.Background(), func(Info) error { n++; return nil })
	if n != 0 {
		t.Fatalf("Walk listed %d temporary files", n)
	}
	if _, err := NewDisk("relative/blobs", 0); err == nil {
		t.Fatal("a relative directory was accepted")
	}
}
