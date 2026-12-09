package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// The Store contract every backend runs (disk, S3, GCS): what a put guarantees, what
// get, stat, walk and delete answer, and that refused or interrupted puts leave nothing.

// storeUnderTest is a Store the contract runs against.
type storeUnderTest struct {
	Store
	// stored lists what holds blobs (files, object keys); leftovers what does not but
	// was left (temporary files, unfinished multipart uploads).
	stored    func() []string
	leftovers func() []string
}

// openStore opens an empty store taking blobs of at most max bytes (0: no limit).
type openStore func(t *testing.T, max int64) storeUnderTest

// largeBlob is bigger than a few of the object stores' test parts (contract_object_test
// sets a 64 KiB part), so a put of it is a multipart upload there.
var largeBlob = bytes.Repeat([]byte("artifact "), 30<<10) // 270 KiB

func runStoreContract(t *testing.T, open openStore) {
	t.Run("RoundTrip", func(t *testing.T) { contractRoundTrip(t, open(t, 0)) })
	t.Run("RefusesBadBytes", func(t *testing.T) { contractRefusesBadBytes(t, open(t, 16)) })
	t.Run("RefusesBadLargeBytes", func(t *testing.T) { contractRefusesBadLargeBytes(t, open(t, int64(len(largeBlob)))) })
	t.Run("ConcurrentPuts", func(t *testing.T) { contractConcurrentPuts(t, open(t, 0)) })
	t.Run("Seek", func(t *testing.T) { contractSeek(t, open(t, 0)) })
	t.Run("PutFile", func(t *testing.T) { contractPutFile(t, open(t, int64(len(largeBlob)))) })
}

// PutFile stores a file under the digest it finds, small or large, and removes it; a
// file that is not the digest wanted, or too large, stores nothing and stays.
func contractPutFile(t *testing.T, s storeUnderTest) {
	ctx := context.Background()
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name string
		body []byte
		want Digest
		err  error
	}{
		{"wrong digest", []byte("some bytes"), DigestOf([]byte("other bytes")), ErrDigestMismatch},
		{"too large", append(bytes.Clone(largeBlob), 'x'), "", ErrTooLarge},
	} {
		p := write(tc.name, tc.body)
		if _, err := s.PutFile(ctx, p, tc.want); !errors.Is(err, tc.err) {
			t.Fatalf("%s: PutFile = %v, want %v", tc.name, err, tc.err)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s: the refused file is gone: %v", tc.name, err)
		}
		noneLeft(t, s, tc.name)
	}
	for _, tc := range []struct {
		name string
		body []byte
		want Digest
	}{
		{"small", []byte("bundle bytes"), ""},
		{"large", largeBlob, DigestOf(largeBlob)},
		{"already stored", []byte("bundle bytes"), DigestOf([]byte("bundle bytes"))},
	} {
		p := write(tc.name, tc.body)
		info, err := s.PutFile(ctx, p, tc.want)
		if err != nil {
			t.Fatalf("%s: PutFile: %v", tc.name, err)
		}
		if info.Digest != DigestOf(tc.body) || info.Size != int64(len(tc.body)) {
			t.Fatalf("%s: PutFile = %+v", tc.name, info)
		}
		if b, _ := readAll(t, s, info.Digest); !bytes.Equal(b, tc.body) {
			t.Fatalf("%s: stored bytes differ", tc.name)
		}
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: the file stayed: %v", tc.name, err)
		}
	}
	if got := s.leftovers(); len(got) != 0 {
		t.Fatalf("PutFile left %v", got)
	}
}

func noneLeft(t *testing.T, s storeUnderTest, what string) {
	t.Helper()
	if got := s.leftovers(); len(got) != 0 {
		t.Fatalf("%s left %v", what, got)
	}
	if got := s.stored(); len(got) != 0 {
		t.Fatalf("%s stored %v", what, got)
	}
}

func readAll(t *testing.T, s Store, d Digest) ([]byte, Info) {
	t.Helper()
	rc, info, err := s.Get(context.Background(), d)
	if err != nil {
		t.Fatalf("Get %s: %v", d, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s: %v", d, err)
	}
	return b, info
}

// Put, Stat, Get, Walk and Delete round-trip blobs, small and large.
func contractRoundTrip(t *testing.T, s storeUnderTest) {
	ctx := context.Background()
	data := []byte("the api binary")
	dg := DigestOf(data)
	info, err := s.Put(ctx, dg, int64(len(data)), bytes.NewReader(data))
	if err != nil || info.Digest != dg || info.Size != int64(len(data)) || info.ModTime.IsZero() {
		t.Fatalf("Put = %+v %v", info, err)
	}
	if got := s.stored(); len(got) != 1 {
		t.Fatalf("stored %v", got)
	}
	if st, err := s.Stat(ctx, dg); err != nil || st.Size != info.Size || st.ModTime.IsZero() {
		t.Fatalf("Stat = %+v %v", st, err)
	}
	if got, gi := readAll(t, s, dg); !bytes.Equal(got, data) || gi.Size != int64(len(data)) {
		t.Fatalf("Get = %q %+v", got, gi)
	}
	// A second put of a stored digest does not read its reader.
	if _, err := s.Put(ctx, dg, -1, iotestErrReader{}); err != nil {
		t.Fatalf("put of a stored blob read its body: %v", err)
	}
	// A large blob of unknown size.
	big := DigestOf(largeBlob)
	if info, err := s.Put(ctx, big, -1, bytes.NewReader(largeBlob)); err != nil || info.Size != int64(len(largeBlob)) {
		t.Fatalf("Put large = %+v %v", info, err)
	}
	if got, _ := readAll(t, s, big); !bytes.Equal(got, largeBlob) {
		t.Fatalf("Get large: %d bytes back", len(got))
	}
	empty := DigestOf(nil)
	if _, err := s.Put(ctx, empty, 0, bytes.NewReader(nil)); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if got, gi := readAll(t, s, empty); len(got) != 0 || gi.Size != 0 {
		t.Fatalf("Get empty = %q %+v", got, gi)
	}
	seen := map[Digest]int64{}
	if err := s.Walk(ctx, func(i Info) error {
		if i.ModTime.IsZero() {
			t.Errorf("Walk: %s has no time", i.Digest)
		}
		seen[i.Digest] = i.Size
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 || seen[dg] != int64(len(data)) || seen[big] != int64(len(largeBlob)) || seen[empty] != 0 {
		t.Fatalf("Walk saw %v", seen)
	}
	stop := errors.New("stop")
	if err := s.Walk(ctx, func(Info) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("Walk did not return fn's error: %v", err)
	}
	for _, d := range []Digest{dg, big, empty} {
		if err := s.Delete(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Stat(ctx, dg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after Delete = %v", err)
	}
	if _, _, err := s.Get(ctx, dg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete = %v", err)
	}
	if err := s.Delete(ctx, dg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete = %v", err)
	}
	if _, err := s.Stat(ctx, "sha256:nope"); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("Stat of a bad digest = %v", err)
	}
	if _, err := s.Put(ctx, "sha256:nope", -1, bytes.NewReader(data)); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("Put of a bad digest = %v", err)
	}
	noneLeft(t, s, "the round trip")
}

type iotestErrReader struct{}

func (iotestErrReader) Read([]byte) (int, error) { return 0, errors.New("read") }

// Bytes that do not match the digest, or the announced size, or are too large, leave
// nothing behind; so do a failing reader and a canceled context.
func contractRefusesBadBytes(t *testing.T, s storeUnderTest) {
	ctx := context.Background()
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
		if _, err := s.Put(ctx, dg, tc.size, bytes.NewReader(tc.body)); !errors.Is(err, tc.want) {
			t.Errorf("%s: Put = %v, want %v", tc.name, err, tc.want)
		}
		noneLeft(t, s, tc.name)
	}
	if _, err := s.Put(ctx, dg, -1, io.MultiReader(bytes.NewReader(data[:3]), iotestErrReader{})); err == nil {
		t.Fatal("a failing reader stored a blob")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Put(cctx, dg, -1, bytes.NewReader(data)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Put = %v", err)
	}
	noneLeft(t, s, "a failing reader or a canceled put")
	if _, err := s.Put(ctx, dg, int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatalf("the right bytes: %v", err)
	}
}

// A large blob refused at its end (the last byte differs, one byte more than the limit,
// the reader fails late) leaves nothing either: no blob, no unfinished upload.
func contractRefusesBadLargeBytes(t *testing.T, s storeUnderTest) {
	ctx := context.Background()
	dg := DigestOf(largeBlob)
	tampered := bytes.Clone(largeBlob)
	tampered[len(tampered)-1] ^= 1
	if _, err := s.Put(ctx, dg, -1, bytes.NewReader(tampered)); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("tampered large Put = %v", err)
	}
	noneLeft(t, s, "a tampered large blob")
	longer := append(bytes.Clone(largeBlob), 'x')
	if _, err := s.Put(ctx, DigestOf(longer), -1, bytes.NewReader(longer)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too large Put = %v", err)
	}
	noneLeft(t, s, "a too large blob")
	late := io.MultiReader(bytes.NewReader(largeBlob[:len(largeBlob)-10]), iotestErrReader{})
	if _, err := s.Put(ctx, dg, -1, late); err == nil {
		t.Fatal("a reader failing late stored a blob")
	}
	noneLeft(t, s, "a reader failing late")
	if _, err := s.Put(ctx, dg, int64(len(largeBlob)), bytes.NewReader(largeBlob)); err != nil {
		t.Fatalf("the right large bytes: %v", err)
	}
}

// Many puts of one digest at once all succeed and leave exactly the blob; a reader racing
// them sees no blob or the whole blob, never part of one.
func contractConcurrentPuts(t *testing.T, s storeUnderTest) {
	ctx := context.Background()
	dg := DigestOf(largeBlob)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 8 {
		wg.Go(func() {
			_, err := s.Put(ctx, dg, int64(len(largeBlob)), bytes.NewReader(largeBlob))
			errs <- err
		})
	}
	wg.Go(func() {
		for range 50 {
			if rc, info, err := s.Get(ctx, dg); err == nil {
				b, _ := io.ReadAll(rc)
				_ = rc.Close()
				if int64(len(b)) != info.Size || !bytes.Equal(b, largeBlob) {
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
	if got := s.stored(); len(got) != 1 {
		t.Fatalf("stored %v", got)
	}
	if got := s.leftovers(); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
}

// Get's reader seeks: from the end (its size), back to the start, into the middle, as
// http.ServeContent does for a range request.
func contractSeek(t *testing.T, s storeUnderTest) {
	ctx := context.Background()
	dg := DigestOf(largeBlob)
	if _, err := s.Put(ctx, dg, -1, bytes.NewReader(largeBlob)); err != nil {
		t.Fatal(err)
	}
	rc, info, err := s.Get(ctx, dg)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if end, err := rc.Seek(0, io.SeekEnd); err != nil || end != info.Size {
		t.Fatalf("Seek end = %d %v", end, err)
	}
	if _, err := rc.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 10)
	if _, err := io.ReadFull(rc, head); err != nil || !bytes.Equal(head, largeBlob[:10]) {
		t.Fatalf("head %q %v", head, err)
	}
	mid := int64(len(largeBlob) / 2)
	if _, err := rc.Seek(mid, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(rest, largeBlob[mid:]) {
		t.Fatalf("from the middle: %d bytes, %v", len(rest), err)
	}
	if _, err := rc.Seek(-5, io.SeekCurrent); err != nil {
		t.Fatal(err)
	}
	tail, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(tail, largeBlob[len(largeBlob)-5:]) {
		t.Fatalf("tail %q %v", tail, err)
	}
}
