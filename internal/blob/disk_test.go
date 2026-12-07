package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// The disk store runs the Store contract: its blobs are the files
// <dir>/sha256/<2>/<hex>, its leftovers temporary files.
func TestDiskContract(t *testing.T) {
	runStoreContract(t, func(t *testing.T, max int64) storeUnderTest {
		d := newDisk(t, max)
		split := func(temp bool) func() []string {
			return func() []string {
				var out []string
				for _, f := range files(t, d) {
					if strings.Contains(f, ".tmp-") == temp {
						out = append(out, f)
					}
				}
				return out
			}
		}
		return storeUnderTest{Store: d, stored: split(false), leftovers: split(true)}
	})
}

// A blob is the file <dir>/sha256/<first two hex>/<hex>.
func TestDiskLayout(t *testing.T) {
	d := newDisk(t, 0)
	data := []byte("the api binary")
	dg := DigestOf(data)
	if _, err := d.Put(context.Background(), dg, int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if got := files(t, d); len(got) != 1 || got[0] != "sha256/"+dg.Hex()[:2]+"/"+dg.Hex() {
		t.Fatalf("files %v", got)
	}
	if d.Location() != d.Dir() {
		t.Fatalf("Location %q, Dir %q", d.Location(), d.Dir())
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
