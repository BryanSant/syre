package registry_test

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/oci"
)

// The registry with a real container runtime, over plain HTTP (--tls-verify=false): an
// image podman pushes is pulled by Syre's client; archives podman saves (oci-archive and
// docker-archive) are pushed by Syre's client and pulled by podman. It needs podman and
// SYRE_TEST_PODMAN=1 (it uses the user's image store; CI runners' podman setups vary).
func TestPodmanPushAndPull(t *testing.T) {
	if os.Getenv("SYRE_TEST_PODMAN") != "1" {
		t.Skip("set SYRE_TEST_PODMAN=1 to run podman against the registry")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman is not installed")
	}
	ctx := context.Background()
	w := newWorld(t)
	podman := func(args ...string) string {
		t.Helper()
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		out, err := exec.CommandContext(cctx, "podman", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("podman %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	creds := "--creds=syre:" + machineToken

	// An image made with no registry at all: a one-file root file system imported.
	var rootfs bytes.Buffer
	tw := tar.NewWriter(&rootfs)
	hello := []byte("hello from syre\n")
	_ = tw.WriteHeader(&tar.Header{Name: "hello.txt", Mode: 0o644, Size: int64(len(hello)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(hello)
	_ = tw.Close()
	dir := t.TempDir()
	rootTar := filepath.Join(dir, "rootfs.tar")
	if err := os.WriteFile(rootTar, rootfs.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	local := fmt.Sprintf("localhost/syre-test/hello:%d", time.Now().UnixNano())
	podman("import", "--quiet", rootTar, local)
	t.Cleanup(func() { _ = exec.Command("podman", "rmi", "--force", local).Run() }) //nolint:errcheck // best-effort cleanup

	// podman pushes; Syre pulls.
	podman("push", "--quiet", "--tls-verify=false", creds, local, w.host+"/factory/hello:v1")
	pulled := newLayout(t)
	root, err := w.client(personToken).Pull(ctx, w.ref("factory/hello:v1"), pulled, oci.PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(digests(t, pulled, root)); n < 3 {
		t.Fatalf("pulled %d blobs of podman's image", n)
	}

	// Syre pushes what podman saves; podman pulls it.
	for _, format := range []string{"oci-archive", "docker-archive"} {
		archive := filepath.Join(dir, format+".tar")
		podman("save", "--quiet", "--format", format, "-o", archive, local)
		a, err := oci.OpenArchive(archive)
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		r, err := oci.Root(ctx, a, "")
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		dst := w.host + "/factory/hello:" + format
		if _, err := w.client(machineToken).Push(ctx, a, r, w.ref("factory/hello:"+format), oci.PushOptions{}); err != nil {
			t.Fatalf("push the %s: %v", format, err)
		}
		_ = a.Close() // read only
		podman("pull", "--quiet", "--tls-verify=false", creds, dst)
		t.Cleanup(func() { _ = exec.Command("podman", "rmi", "--force", dst).Run() }) //nolint:errcheck // best-effort cleanup
		// podman has the manifest Syre pushed.
		if got := podman("image", "inspect", "--format", "{{.Digest}}", dst); got != string(r.Digest) {
			t.Fatalf("%s: podman pulled %s, Syre pushed %s", format, got, r.Digest)
		}
	}
}
