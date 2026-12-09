package oci_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/oci/ocitest"
)

// The hub hands a deploy target the narrowest credential that pulls one image: a token
// for that repository's pull scope, minted with the hub's own credential. The target's
// client, holding only that token, pulls; it cannot push.
func TestPullCredentialIsAPullToken(t *testing.T) {
	ctx := context.Background()
	reg := ocitest.New(t, ocitest.Options{Username: "bryan", Password: "pat", TokenLife: 5 * time.Minute})
	cfg := reg.Put([]byte(`{"architecture":"amd64","os":"linux"}`))
	layer := reg.Put([]byte("layer"))
	body := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"%s","size":37},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"%s","size":5}]}`,
		oci.MediaTypeImageManifest, cfg, layer)
	d := reg.PutManifest("org/db", "16", oci.MediaTypeImageManifest, []byte(body))
	ref, err := oci.ParseReference(reg.Host() + "/org/db@" + d)
	if err != nil {
		t.Fatal(err)
	}

	hub := &oci.Client{Credentials: oci.Credentials{reg.Host(): {Username: "bryan", Password: "pat"}}}
	cred, expires, ok, err := hub.PullCredential(ctx, ref)
	if err != nil || !ok || cred.Token == "" || cred.Password != "" {
		t.Fatalf("pull credential %v ok=%v err=%v", cred, ok, err)
	}
	if until := time.Until(expires); until < 4*time.Minute || until > 6*time.Minute {
		t.Fatalf("expires in %s", until)
	}
	if got := reg.Scopes[len(reg.Scopes)-1]; got != "repository:org/db:pull" {
		t.Fatalf("scope asked %q", got)
	}
	if strings.Contains(fmt.Sprint(cred), cred.Token) || strings.Contains(fmt.Sprintf("%#v", oci.Credential{Password: "pat"}), "pat") {
		t.Fatal("a credential prints its secret")
	}

	target := &oci.Client{Credentials: oci.Credentials{reg.Host(): cred}}
	l, err := oci.CreateLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := target.Pull(ctx, ref, l, oci.PullOptions{})
	if err != nil || got.Digest != blob.Digest(d) {
		t.Fatalf("pull with the token: %v %v", got, err)
	}
	// The token pulls; it does not push.
	dst := ref
	dst.Digest, dst.Tag = "", "17"
	if _, err := target.Push(ctx, l, got, dst, oci.PushOptions{}); !errors.Is(err, oci.ErrUnauthorized) {
		t.Fatalf("push with a pull token: %v", err)
	}
	// A wrong hub credential mints nothing.
	bad := &oci.Client{Credentials: oci.Credentials{reg.Host(): {Username: "bryan", Password: "nope"}}}
	if _, _, _, err := bad.PullCredential(ctx, ref); !errors.Is(err, oci.ErrUnauthorized) {
		t.Fatalf("refused credential: %v", err)
	}

	// A registry that takes Basic (ECR) gets the hub's own credential back.
	basic := ocitest.New(t, ocitest.Options{Username: "AWS", Password: "ecr-token", Basic: true})
	bref, _ := oci.ParseReference(basic.Host() + "/app:1")
	bc := &oci.Client{Credentials: oci.Credentials{basic.Host(): {Username: "AWS", Password: "ecr-token"}}}
	if cred, _, ok, err := bc.PullCredential(ctx, bref); err != nil || !ok || cred.Password != "ecr-token" {
		t.Fatalf("basic registry: %v %v %v", cred, ok, err)
	}
}

func TestDockerHubAPIHost(t *testing.T) {
	for in, want := range map[string]string{"docker.io": "registry-1.docker.io", "index.docker.io": "registry-1.docker.io", "ghcr.io": "ghcr.io"} {
		if got := oci.APIHost(in); got != want {
			t.Fatalf("APIHost(%s) = %s", in, got)
		}
	}
}
