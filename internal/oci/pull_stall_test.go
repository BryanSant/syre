package oci_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/oci/ocitest"
)

// refusingTarget fails every Write at once, reading nothing, as a Write that sees its
// ctx cancelled (another blob of the pull failed) or a full disk does.
type refusingTarget struct{}

func (refusingTarget) Exists(context.Context, oci.Descriptor) (bool, error) { return false, nil }

func (refusingTarget) Write(context.Context, oci.Descriptor, io.Reader) error {
	return errors.New("disk full")
}

// TestPullEndsWhenTheTargetStopsReading: a blob is fetched into the target through a
// pipe, and a pipe write ignores ctx. A target that stops reading early must end the
// fetch, not leave the pull (and a deploy waiting on it) blocked forever.
func TestPullEndsWhenTheTargetStopsReading(t *testing.T) {
	reg := ocitest.New(t, ocitest.Options{})
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	layer := bytes.Repeat([]byte("layer "), 64<<10)
	cd, ld := reg.Put(config), reg.Put(layer)
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d}]}`,
		cd, len(config), ld, len(layer))
	reg.PutManifest("app/api", "v1", "application/vnd.oci.image.manifest.v1+json", []byte(manifest))
	ref, err := oci.ParseReference(reg.Host() + "/app/api:v1")
	if err != nil {
		t.Fatal(err)
	}
	c := &oci.Client{}
	done := make(chan error, 1)
	go func() {
		_, err := c.Pull(context.Background(), ref, refusingTarget{}, oci.PullOptions{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !bytes.Contains([]byte(err.Error()), []byte("disk full")) {
			t.Fatalf("pull into a refusing target: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the pull hung after the target stopped reading")
	}
}
