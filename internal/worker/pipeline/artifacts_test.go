package pipeline

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/blob"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, data := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A step's declared paths and globs resolve to the files in the worktree, each named by
// its file name; a path that matches nothing, a directory, or a second artifact with a
// name already used is an error naming the problem.
func TestCollectArtifacts(t *testing.T) {
	wt := t.TempDir()
	writeFiles(t, wt, map[string]string{
		"dist/api-linux-amd64": "elf", "dist/api.tar.gz": "tgz", "dist/web.tar.gz": "tgz2",
		"docs/api.pdf": "pdf", "other/api-linux-amd64": "dup",
	})
	if err := os.MkdirAll(filepath.Join(wt, "dist", "sub.tar.gz"), 0o755); err != nil {
		t.Fatal(err)
	}
	set := &artifactSet{worktree: wt}
	if err := set.collect("build", []string{"dist/api-linux-amd64", "dist/*.tar.gz"}); err != nil {
		t.Fatal(err)
	}
	if err := set.collect("docs", []string{"./docs//api.pdf"}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range set.list {
		got = append(got, a.Step+":"+a.Name+"@"+a.Path)
	}
	want := "build:api-linux-amd64@dist/api-linux-amd64 build:api.tar.gz@dist/api.tar.gz build:web.tar.gz@dist/web.tar.gz docs:api.pdf@docs/api.pdf"
	if strings.Join(got, " ") != want {
		t.Fatalf("artifacts\n%s\nwant\n%s", strings.Join(got, " "), want)
	}

	for _, tc := range []struct {
		declared []string
		want     string
	}{
		{[]string{"dist/missing"}, "artifact dist/missing is missing"},
		{[]string{"dist/*.zip"}, "artifact dist/*.zip is missing"},
		{[]string{"dist"}, "artifact dist is not a file"},
		{[]string{"other/api-linux-amd64"}, `is named "api-linux-amd64" like dist/api-linux-amd64`},
	} {
		err := set.collect("ship", tc.declared)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("collect(%v) = %v, want %q", tc.declared, err, tc.want)
		}
	}

	a := set.list[0]
	if err := a.Hash(); err != nil || a.Digest != blob.DigestOf([]byte("elf")) || a.Size != 3 {
		t.Fatalf("hash %+v %v", a, err)
	}
	if p := a.Protocol(); p.Name != "api-linux-amd64" || p.Digest != string(a.Digest) || p.Size != 3 || p.Step != "build" || p.Path != "dist/api-linux-amd64" {
		t.Fatalf("protocol %+v", p)
	}
}

// A symlink that leads out of the worktree is not an artifact.
func TestCollectArtifactsRefusesEscapingSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	wt := t.TempDir()
	secret := filepath.Join(t.TempDir(), "id_ed25519")
	writeFiles(t, filepath.Dir(secret), map[string]string{"id_ed25519": "key"})
	if err := os.MkdirAll(filepath.Join(wt, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(wt, "dist", "app")); err != nil {
		t.Fatal(err)
	}
	set := &artifactSet{worktree: wt}
	if err := set.collect("build", []string{"dist/app"}); err == nil || !strings.Contains(err.Error(), "leaves the worktree") {
		t.Fatalf("escaping symlink: %v", err)
	}
}

// A step whose command exits 0 but whose Check fails is a failed step: the problem is
// its last output line and the run stops there.
func TestRunCheckFailsTheStep(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	res := Run(t.Context(), []Step{
		{Name: "build", Run: "echo built", Dir: dir, Check: func() error { return os.ErrNotExist }},
		{Name: "ship", Run: "touch shipped", Dir: dir},
	}, Options{})
	f := res.Failure()
	if f == nil || f.Name != "build" || f.Exit != 0 || f.Problem == "" || !strings.HasSuffix(string(f.Output), f.Problem+"\n") || len(res.Steps) != 1 {
		t.Fatalf("result %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "shipped")); err == nil {
		t.Fatal("the step after a failed check ran")
	}
}
