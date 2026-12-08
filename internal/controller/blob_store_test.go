package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/blob/objecttest"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/sigv4"
)

// A hub whose [blobs] backend is an S3 bucket keeps its blobs there: a REST put lands
// as <prefix>/sha256/<hex> in the bucket, a ranged get reads it back, Settings → Storage
// names the bucket, and the secret access key came sealed from hub.toml.
func TestBlobStoreInABucket(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	t.Setenv(secrets.KeyEnv, base64.StdEncoding.EncodeToString(key))
	box, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	cred := sigv4.Credentials{AccessKeyID: "AKIDHUB", SecretAccessKey: "hub-secret-key"}
	bucket := objecttest.NewS3("hub-blobs", "us-east-1", cred)
	defer bucket.Close()
	sealed, err := box.Seal(secrets.BlobStore("secret_access_key"), cred.SecretAccessKey)
	if err != nil {
		t.Fatal(err)
	}
	srv, ts, _ := newMachineAuthServerWith(t, func(c *config.ControllerConfig) {
		c.Blobs = config.BlobsConfig{Backend: config.BlobBackendS3, Dir: filepath.Join(t.TempDir(), "blobs"), Bucket: "hub-blobs", Prefix: "hub-a",
			Endpoint: bucket.URL, AccessKeyID: cred.AccessKeyID, SecretAccessKey: sealed}
	})
	machine := testMachineCredential(t, srv, wA)
	data := bytes.Repeat([]byte("release binary "), 1000)
	dg := blob.DigestOf(data)
	r := doReq(t, http.MethodPut, ts.URL+"/api/blobs/"+string(dg), bytes.NewReader(data), map[string]string{
		"Authorization": "Bearer " + machine, "Content-Type": "application/octet-stream"})
	if r.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("put: %d %s", r.StatusCode, b)
	}
	if got := bucket.Keys(); len(got) != 1 || got[0] != "hub-a/sha256/"+dg.Hex() {
		t.Fatalf("bucket keys %v", got)
	}
	r = doReq(t, http.MethodGet, ts.URL+"/api/blobs/"+string(dg), nil, map[string]string{"Authorization": "Bearer " + machine, "Range": "bytes=15-29"})
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != http.StatusPartialContent || string(b) != "release binary " {
		t.Fatalf("ranged get: %d %q", r.StatusCode, b)
	}
	st := srv.hub.mods.blobs.Stats(context.Background())
	if st.Backend != "s3" || st.Location != "s3://hub-blobs/hub-a/" || st.Blobs != 1 || st.Bytes != int64(len(data)) {
		t.Fatalf("stats %+v", st)
	}
}

// openBlobStore refuses a credential written in plain text, takes the environment's
// when hub.toml has none, and says what is missing.
func TestOpenBlobStoreCredentials(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "blobs")
	key := make([]byte, 32)
	box, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	s3 := config.BlobsConfig{Backend: config.BlobBackendS3, Bucket: "hub-blobs", AccessKeyID: "AKID", SecretAccessKey: "plain"}
	if _, err := openBlobStore(s3, dir, box, getenv); err == nil || !strings.Contains(err.Error(), "syre blobs seal secret_access_key") {
		t.Fatalf("a plain secret: %v", err)
	}
	// Sealed for another key: refused.
	other, _ := box.Seal(secrets.BlobStore("session_token"), "x")
	s3.SecretAccessKey = other
	if _, err := openBlobStore(s3, dir, box, getenv); err == nil {
		t.Fatal("a value sealed for another key opened")
	}
	s3.AccessKeyID, s3.SecretAccessKey = "", ""
	if _, err := openBlobStore(s3, dir, box, getenv); err == nil || !strings.Contains(err.Error(), "AWS_ACCESS_KEY_ID") {
		t.Fatalf("no credential: %v", err)
	}
	env["AWS_ACCESS_KEY_ID"], env["AWS_SECRET_ACCESS_KEY"] = "AKID", "secret"
	st, err := openBlobStore(s3, dir, box, getenv)
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := st.(*blob.Object); !ok || o.Location() != "s3://hub-blobs/" {
		t.Fatalf("store %T", st)
	}
	gcs := config.BlobsConfig{Backend: config.BlobBackendGCS, Bucket: "hub-blobs"}
	if _, err := openBlobStore(gcs, dir, box, getenv); err == nil || !strings.Contains(err.Error(), "GOOGLE_APPLICATION_CREDENTIALS") {
		t.Fatalf("gcs without a key: %v", err)
	}
	if st, err := openBlobStore(config.BlobsConfig{}, dir, box, getenv); err != nil {
		t.Fatal(err)
	} else if _, ok := st.(*blob.Disk); !ok {
		t.Fatalf("default store %T", st)
	}
}
