package blob

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob/objecttest"
	"github.com/BryanSant/syre/internal/gcpauth"
	"github.com/BryanSant/syre/internal/sigv4"
)

var testKey = sigv4.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}

// testPart is the part size the object stores use in tests: largeBlob is several parts.
const testPart = 64 << 10

// objectUnderTest wraps an Object over a fake bucket for the contract.
func objectUnderTest(t *testing.T, o *Object, srv *objecttest.Server) storeUnderTest {
	t.Helper()
	o.partSize = testPart
	return storeUnderTest{Store: o, stored: srv.Keys, leftovers: srv.Uploads}
}

func newS3(t *testing.T, max int64, pathStyle bool, prefix string) (*Object, *objecttest.Server) {
	t.Helper()
	srv := objecttest.NewS3("syre-blobs", "eu-west-1", testKey)
	t.Cleanup(srv.Close)
	hc := srv.Client()
	if !pathStyle {
		// The bucket goes in the host name; every host dials the fake.
		addr := srv.Listener.Addr().String()
		hc = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}}}
	}
	o, err := NewS3(S3Config{Bucket: "syre-blobs", Prefix: prefix, Endpoint: srv.URL, Region: "eu-west-1", PathStyle: pathStyle,
		Credentials: testKey, MaxSize: max, HTTP: hc})
	if err != nil {
		t.Fatal(err)
	}
	return o, srv
}

func serviceAccountKey(t *testing.T, tokenURI string) gcpauth.ServiceAccount {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return gcpauth.ServiceAccount{Type: "service_account", ClientEmail: "blobs@acme.iam.gserviceaccount.com",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), TokenURI: tokenURI}
}

func newGCS(t *testing.T, max int64) (*Object, *objecttest.Server) {
	t.Helper()
	srv := objecttest.NewGCS("syre-blobs", "ya29.blob-token")
	t.Cleanup(srv.Close)
	o, err := NewGCS(GCSConfig{Bucket: "syre-blobs", Prefix: "hub", Endpoint: srv.URL, ServiceAccount: serviceAccountKey(t, srv.TokenURL()),
		MaxSize: max, HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return o, srv
}

func TestS3Contract(t *testing.T) {
	runStoreContract(t, func(t *testing.T, max int64) storeUnderTest {
		o, srv := newS3(t, max, true, "hub-a/")
		return objectUnderTest(t, o, srv)
	})
}

func TestS3VirtualHostContract(t *testing.T) {
	runStoreContract(t, func(t *testing.T, max int64) storeUnderTest {
		o, srv := newS3(t, max, false, "")
		return objectUnderTest(t, o, srv)
	})
}

func TestGCSContract(t *testing.T) {
	runStoreContract(t, func(t *testing.T, max int64) storeUnderTest {
		o, srv := newGCS(t, max)
		return objectUnderTest(t, o, srv)
	})
}

// Keys are <prefix>sha256/<hex>; a large blob is a multipart upload whose parts all went
// up; a small one is one PUT; a stored blob is not uploaded again.
func TestObjectKeysAndUploads(t *testing.T) {
	ctx := context.Background()
	o, srv := newS3(t, 0, true, "/hub-a")
	o.partSize = testPart
	small := []byte("small")
	if _, err := o.Put(ctx, DigestOf(small), -1, bytes.NewReader(small)); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Put(ctx, DigestOf(largeBlob), int64(len(largeBlob)), bytes.NewReader(largeBlob)); err != nil {
		t.Fatal(err)
	}
	want := []string{"hub-a/sha256/" + DigestOf(largeBlob).Hex(), "hub-a/sha256/" + DigestOf(small).Hex()}
	if got := srv.Keys(); strings.Join(got, ",") != strings.Join(want, ",") && strings.Join(got, ",") != want[1]+","+want[0] {
		t.Fatalf("keys %v", got)
	}
	parts := (len(largeBlob) + testPart - 1) / testPart
	if srv.Requests("PUT") != 1 || srv.Requests("PUT part") != parts || srv.Requests("POST complete") != 1 {
		t.Fatalf("PUT %d, parts %d (want %d), complete %d", srv.Requests("PUT"), srv.Requests("PUT part"), parts, srv.Requests("POST complete"))
	}
	if _, err := o.Put(ctx, DigestOf(largeBlob), -1, iotestErrReader{}); err != nil {
		t.Fatalf("a stored blob was read again: %v", err)
	}
	if o.Location() != "s3://syre-blobs/hub-a/" {
		t.Fatalf("Location %q", o.Location())
	}
}

// A part the store refuses aborts the upload: nothing appears and nothing is left.
func TestObjectFailedPartAborts(t *testing.T) {
	o, srv := newS3(t, 0, true, "")
	o.partSize = testPart
	srv.FailPart = 2
	if _, err := o.Put(context.Background(), DigestOf(largeBlob), -1, bytes.NewReader(largeBlob)); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("Put = %v", err)
	}
	if len(srv.Keys()) != 0 || len(srv.Uploads()) != 0 {
		t.Fatalf("left %v %v", srv.Keys(), srv.Uploads())
	}
}

// Wrong credentials are refused with the store's own words.
func TestObjectWrongCredentials(t *testing.T) {
	srv := objecttest.NewS3("syre-blobs", "eu-west-1", testKey)
	defer srv.Close()
	o, err := NewS3(S3Config{Bucket: "syre-blobs", Endpoint: srv.URL, Region: "eu-west-1", PathStyle: true,
		Credentials: sigv4.Credentials{AccessKeyID: testKey.AccessKeyID, SecretAccessKey: "wrong"}, HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	err = o.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SignatureDoesNotMatch") {
		t.Fatalf("Check = %v", err)
	}
	if _, err := NewS3(S3Config{Bucket: "syre-blobs"}); err == nil {
		t.Fatal("no credentials were accepted")
	}
	if _, err := NewS3(S3Config{Bucket: "Bad Bucket", Credentials: testKey}); err == nil {
		t.Fatal("a bad bucket name was accepted")
	}
	if _, err := NewS3(S3Config{Bucket: "ok-bucket", Prefix: "../x", Credentials: testKey}); err == nil {
		t.Fatal("a bad prefix was accepted")
	}
}

// Walk reads every page of a bucket's listing, and only the store's prefix.
func TestObjectWalkPages(t *testing.T) {
	ctx := context.Background()
	o, srv := newS3(t, 0, true, "hub-a")
	srv.MaxKeys = 2
	want := map[Digest]bool{}
	for i := range 5 {
		b := []byte{byte(i), 'x'}
		want[DigestOf(b)] = true
		if _, err := o.Put(ctx, DigestOf(b), -1, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	// An object outside the prefix, and one under it that is not a blob.
	o2, err := NewS3(S3Config{Bucket: "syre-blobs", Prefix: "elsewhere", Endpoint: srv.URL, Region: "eu-west-1", PathStyle: true, Credentials: testKey, HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o2.Put(ctx, DigestOf([]byte("z")), -1, strings.NewReader("z")); err != nil {
		t.Fatal(err)
	}
	seen := map[Digest]bool{}
	if err := o.Walk(ctx, func(i Info) error { seen[i.Digest] = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 5 {
		t.Fatalf("Walk saw %d blobs, want 5", len(seen))
	}
	for d := range want {
		if !seen[d] {
			t.Fatalf("Walk missed %s", d)
		}
	}
	if srv.Requests("GET list") < 3 {
		t.Fatalf("%d list pages", srv.Requests("GET list"))
	}
}

// Sweep aborts unfinished multipart uploads begun more than an hour ago, not fresh ones
// or another prefix's.
func TestObjectSweepsStaleUploads(t *testing.T) {
	o, srv := newS3(t, 0, true, "hub-a")
	now := time.Now().UTC()
	srv.StartUpload("hub-a/sha256/"+DigestOf([]byte("old")).Hex(), now.Add(-2*time.Hour))
	srv.StartUpload("hub-a/sha256/"+DigestOf([]byte("new")).Hex(), now.Add(-time.Minute))
	srv.StartUpload("hub-b/sha256/"+DigestOf([]byte("old")).Hex(), now.Add(-2*time.Hour))
	n, err := o.Sweep(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Sweep = %d %v", n, err)
	}
	if got := srv.Uploads(); len(got) != 2 || !strings.HasPrefix(got[0], "hub-a/") || !strings.HasPrefix(got[1], "hub-b/") {
		t.Fatalf("uploads left %v", got)
	}
}

// The collector works over an object store: it sweeps what nothing names once its
// object's modification time is older than the grace, and keeps the rest.
func TestCollectOverAnObjectStore(t *testing.T) {
	ctx := context.Background()
	o, srv := newS3(t, 0, true, "")
	old, kept, fresh := []byte("old"), []byte("kept"), []byte("fresh")
	for _, b := range [][]byte{old, kept, fresh} {
		if _, err := o.Put(ctx, DigestOf(b), -1, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	srv.SetModTime("sha256/"+DigestOf(old).Hex(), now.Add(-48*time.Hour))
	srv.SetModTime("sha256/"+DigestOf(kept).Hex(), now.Add(-48*time.Hour))
	s := New(Deps{Store: o, Referrers: []Referrer{staticRefs{DigestOf(kept)}}})
	c, err := s.Collect(ctx, now)
	if err != nil || c.Swept != 1 || c.FreedBytes != int64(len(old)) {
		t.Fatalf("Collect = %+v %v", c, err)
	}
	if _, err := o.Stat(ctx, DigestOf(old)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old blob kept: %v", err)
	}
	for _, b := range [][]byte{kept, fresh} {
		if _, err := o.Stat(ctx, DigestOf(b)); err != nil {
			t.Fatalf("%s swept: %v", b, err)
		}
	}
	if st := s.Stats(ctx); !st.Available || st.Blobs != 2 || st.Location != "s3://syre-blobs/" || st.Backend != "s3" {
		t.Fatalf("Stats = %+v", st)
	}
}

type staticRefs []Digest

func (r staticRefs) ReferencedDigests(context.Context) ([]Digest, error) { return r, nil }

// GCS mints one token and reuses it until shortly before it expires.
func TestGCSReusesItsToken(t *testing.T) {
	ctx := context.Background()
	o, srv := newGCS(t, 0)
	for i := range 3 {
		b := []byte{byte(i)}
		if _, err := o.Put(ctx, DigestOf(b), -1, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	if n := srv.Requests("token"); n != 1 {
		t.Fatalf("%d tokens minted for 6 requests, want 1", n)
	}
	if got := srv.Keys(); len(got) != 3 || !strings.HasPrefix(got[0], "hub/sha256/") {
		t.Fatalf("keys %v", got)
	}
	if o.Location() != "gs://syre-blobs/hub/" {
		t.Fatalf("Location %q", o.Location())
	}
}

// A real S3-compatible store (MinIO, R2, B2, S3) runs the contract when
// SYRE_TEST_S3_ENDPOINT, SYRE_TEST_S3_BUCKET, SYRE_TEST_S3_ACCESS_KEY and
// SYRE_TEST_S3_SECRET_KEY are set (SYRE_TEST_S3_REGION, SYRE_TEST_S3_PATH_STYLE=1). Each
// run uses its own prefix and deletes what it stored.
func TestRealS3Contract(t *testing.T) {
	endpoint := os.Getenv("SYRE_TEST_S3_ENDPOINT")
	if endpoint == "" || testing.Short() {
		t.Skip("SYRE_TEST_S3_ENDPOINT is not set")
	}
	cred := sigv4.Credentials{AccessKeyID: os.Getenv("SYRE_TEST_S3_ACCESS_KEY"), SecretAccessKey: os.Getenv("SYRE_TEST_S3_SECRET_KEY")}
	runStoreContract(t, func(t *testing.T, max int64) storeUnderTest {
		prefix := "syre-test/" + strings.ReplaceAll(t.Name(), "/", "-") + "-" + time.Now().UTC().Format("20060102T150405.000000000")
		o, err := NewS3(S3Config{Bucket: os.Getenv("SYRE_TEST_S3_BUCKET"), Prefix: prefix, Endpoint: endpoint,
			Region: os.Getenv("SYRE_TEST_S3_REGION"), PathStyle: os.Getenv("SYRE_TEST_S3_PATH_STYLE") == "1", Credentials: cred, MaxSize: max})
		if err != nil {
			t.Fatal(err)
		}
		o.partSize = minPartSize
		list := func() []string {
			var out []string
			if err := o.Walk(context.Background(), func(i Info) error { out = append(out, string(i.Digest)); return nil }); err != nil {
				t.Fatal(err)
			}
			return out
		}
		t.Cleanup(func() {
			_ = o.Walk(context.Background(), func(i Info) error { return o.Delete(context.Background(), i.Digest) })
		})
		uploads := func() []string {
			ups, err := o.pending(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, u := range ups {
				out = append(out, u.Key)
			}
			return out
		}
		return storeUnderTest{Store: o, stored: list, leftovers: uploads}
	})
	// A blob of three real parts (S3's smallest is 5 MiB).
	t.Run("Multipart", func(t *testing.T) {
		ctx := context.Background()
		o, err := NewS3(S3Config{Bucket: os.Getenv("SYRE_TEST_S3_BUCKET"), Prefix: "syre-test/multipart-" + time.Now().UTC().Format("20060102T150405.000000000"),
			Endpoint: endpoint, Region: os.Getenv("SYRE_TEST_S3_REGION"), PathStyle: os.Getenv("SYRE_TEST_S3_PATH_STYLE") == "1", Credentials: cred})
		if err != nil {
			t.Fatal(err)
		}
		o.partSize = minPartSize
		big := bytes.Repeat([]byte("0123456789abcdef"), (2*minPartSize+minPartSize/2)/16)
		d := DigestOf(big)
		defer func() { _ = o.Delete(ctx, d) }()
		if _, err := o.Put(ctx, d, int64(len(big)), bytes.NewReader(big)); err != nil {
			t.Fatal(err)
		}
		if got, _ := readAll(t, o, d); !bytes.Equal(got, big) {
			t.Fatalf("read back %d of %d bytes", len(got), len(big))
		}
	})
}
