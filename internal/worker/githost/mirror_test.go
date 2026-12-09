package githost_test

import (
	"bytes"
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	wgithost "github.com/BryanSant/syre/internal/worker/githost"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out.String())
	}
	return strings.TrimSpace(out.String())
}

func refsOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for line := range strings.SplitSeq(run(t, dir, "for-each-ref", "--format=%(objectname) %(refname)"), "\n") {
		if obj, name, ok := strings.Cut(line, " "); ok {
			m[name] = obj
		}
	}
	return m
}

// blobs is the test's hub blob store: a digest names a bundle file.
type blobs map[string]string

func (b blobs) download(_ context.Context, _, digest, dst string) (int64, error) {
	raw, err := os.ReadFile(b[digest])
	if err != nil {
		return 0, err
	}
	return int64(len(raw)), os.WriteFile(dst, raw, 0o600)
}

// A mirror is made from a full bundle, follows an incremental one (a new commit, a
// deleted tag), moves refs with no bundle at all, and says it lacks objects when an
// incremental bundle meets an empty mirror.
func TestMirrorFollowsTheHub(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	work := filepath.Join(t.TempDir(), "work")
	run(t, t.TempDir(), "init", "-q", work)
	write := func(name string) string {
		if err := os.WriteFile(filepath.Join(work, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, work, "add", name)
		run(t, work, "commit", "-q", "-m", name)
		return run(t, work, "rev-parse", "HEAD")
	}
	first := write("a")
	run(t, work, "tag", "v1")
	hub := filepath.Join(t.TempDir(), "hub.git")
	run(t, t.TempDir(), "clone", "-q", "--bare", work, hub)

	tmp := t.TempDir()
	store := blobs{}
	bundle := func(name string, args ...string) *protocol.GitMirrorBundle {
		file := filepath.Join(tmp, name)
		run(t, hub, append([]string{"bundle", "create", "-q", file, "--all"}, args...)...)
		store[name] = file
		return &protocol.GitMirrorBundle{Digest: name}
	}
	root := t.TempDir()
	sync := func(id, dir string, b *protocol.GitMirrorBundle) protocol.GitMirrorSynced {
		return wgithost.Mirror(ctx, root, protocol.GitMirror{SyncID: id, RepoID: "repo-1", Dir: dir, Bundle: b, Refs: refsOf(t, hub), Head: "main"}, store.download)
	}

	res := sync("s1", "p7qk3m/r8x2k1.git", bundle("full"))
	mirror := filepath.Join(root, "p7qk3m", "r8x2k1.git")
	if res.Error != "" || res.Path != mirror || !maps.Equal(res.Refs, refsOf(t, hub)) || !maps.Equal(refsOf(t, mirror), refsOf(t, hub)) {
		t.Fatalf("full: %+v", res)
	}
	if head := run(t, mirror, "symbolic-ref", "HEAD"); head != "refs/heads/main" {
		t.Fatalf("head %s", head)
	}

	second := write("b")
	run(t, work, "push", "-q", hub, "main", ":refs/tags/v1")
	res = sync("s2", "p7qk3m/r8x2k1.git", bundle("incr", "^"+first))
	if res.Error != "" || !maps.Equal(refsOf(t, mirror), map[string]string{"refs/heads/main": second}) {
		t.Fatalf("incremental: %+v %v", res, refsOf(t, mirror))
	}

	run(t, hub, "update-ref", "refs/heads/old", first)
	if res = sync("s3", "p7qk3m/r8x2k1.git", nil); res.Error != "" || refsOf(t, mirror)["refs/heads/old"] != first {
		t.Fatalf("refs only: %+v", res)
	}

	if res = sync("s4", "p7qk3m/other.git", bundle("incr2", "^"+first)); !res.Missing {
		t.Fatalf("an incremental bundle into an empty mirror: %+v", res)
	}
	if res = sync("s5", "p7qk3m/other2.git", nil); !res.Missing {
		t.Fatalf("refs without objects: %+v", res)
	}
	for _, dir := range []string{"../x.git", "a/b/c.git", "p7qk3m/r8x2k1", "/abs.git"} {
		if res := sync("s6", dir, nil); res.Error == "" {
			t.Errorf("dir %q accepted", dir)
		}
	}
}

// A sync id names the bundle's temp file: one that would leave the temp directory is
// refused before anything is downloaded or written.
func TestMirrorRefusesAPathSyncID(t *testing.T) {
	root := t.TempDir()
	downloaded := false
	res := wgithost.Mirror(context.Background(), root, protocol.GitMirror{SyncID: "../../x", RepoID: "repo-1", Dir: "p1/r1.git",
		Bundle: &protocol.GitMirrorBundle{Digest: "sha256:00"}},
		func(context.Context, string, string, string) (int64, error) { downloaded = true; return 0, nil })
	if res.Error == "" || downloaded {
		t.Fatalf("path sync id accepted: %+v (downloaded %v)", res, downloaded)
	}
}
