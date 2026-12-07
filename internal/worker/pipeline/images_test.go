package pipeline

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/protocol"
)

// imageRepo is a git repo with a pipeline that builds dist/app and an image of it, a
// Containerfile, and a deploy file with a compose service and its compose file.
func imageRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		".syre/pipeline.toml": `[[step]]
name = "build"
run = "mkdir -p dist && printf app > dist/app"
release = true

[[image]]
name = "web"
containerfile = "deploy/Containerfile"
args = { VERSION = "1.2" }
`,
		"deploy/Containerfile": "FROM scratch\nCOPY dist/app /app\n",
		"deploy/compose.yaml":  "services:\n  web:\n    image: web\n",
		".syre/deploy.toml":    "[service.shop]\nkind = \"compose\"\ncompose = \"deploy/compose.yaml\"\nimages = { web = \"web\" }\n",
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "T")
	git("add", "-A")
	git("commit", "-q", "-m", "image")
	return dir, git("rev-parse", "HEAD")
}

// fakeImageArchive writes an oci-archive of a small image (what `podman save --format
// oci-archive` writes) and returns it with its root.
func fakeImageArchive(t *testing.T) (string, oci.Descriptor) {
	t.Helper()
	ctx := context.Background()
	l, err := oci.CreateLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(b []byte, mediaType string) oci.Descriptor {
		d := oci.Descriptor{MediaType: mediaType, Digest: oci.DigestOf(b), Size: int64(len(b))}
		if err := l.Write(ctx, d, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	cfg := put([]byte(fmt.Sprintf(`{"architecture":%q,"os":"linux"}`, runtime.GOARCH)), oci.MediaTypeImageConfig)
	layer := put(bytes.Repeat([]byte("layer "), 1000), oci.MediaTypeImageLayer)
	m, err := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: cfg, Layers: []oci.Descriptor{layer}})
	if err != nil {
		t.Fatal(err)
	}
	root := put(m, oci.MediaTypeImageManifest)
	path := filepath.Join(t.TempDir(), "saved.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := oci.WriteArchive(ctx, f, l, root, "localhost/syre-build/web:x"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path, root
}

// fakePodman is a podman for the build step: build checks what it is given (the
// Containerfile, the context with what the steps built, the build argument) and fails
// when the fail file exists; save writes the prepared archive; rmi is a no-op. Every call
// is logged.
func fakePodman(t *testing.T, archive, failFile, logFile string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "podman")
	script := `#!/bin/sh
echo "$@" >> '` + logFile + `'
case "$1" in
build)
  echo "STEP 1/2: FROM scratch"
  [ -f deploy/Containerfile ] && [ -f dist/app ] || { echo "Error: no Containerfile or context"; exit 2; }
  case "$*" in *"--build-arg VERSION=1.2"*) ;; *) echo "Error: no build arg"; exit 2;; esac
  [ -e '` + failFile + `' ] && { echo "Error: building at STEP \"COPY dist/app /app\": no such file"; exit 125; }
  echo "COMMIT"; exit 0;;
save)
  while [ $# -gt 0 ]; do [ "$1" = -o ] && out=$2; shift; done
  cp '` + archive + `' "$out";;
rmi) exit 0;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// A run with an [[image]] builds it with the machine's runtime once every step passed, as
// a step of its own; every blob of the image is uploaded like an artifact and the passed
// result lists it. The compose file the deploy file names comes with the result. A build
// that fails fails its step and the run, with a digest; a machine with no runtime
// refuses the run.
func TestRunAtCommitBuildsAndUploadsImages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh pipeline steps and a sh runtime")
	}
	repo, sha := imageRepo(t)
	archive, root := fakeImageArchive(t)
	failFile := filepath.Join(t.TempDir(), "fail")
	logFile := filepath.Join(t.TempDir(), "podman.log")
	podman := fakePodman(t, archive, failFile, logFile)
	var mu sync.Mutex
	uploaded := map[string][]byte{}
	run := func(runID string, m Machine) (protocol.PipelineResult, []protocol.PipelineStepReport) {
		var reports []protocol.PipelineStepReport
		res := RunAtCommit(context.Background(), CommitRun{
			Run:      protocol.PipelineRun{RunID: runID, RunSID: "pl" + runID, RepoName: "shop", Ref: "main", SHA: sha},
			RepoRoot: repo, Workdir: filepath.Join(t.TempDir(), "pl"+runID), Machine: m,
			Upload: func(_ context.Context, arts []Artifact) error {
				mu.Lock()
				defer mu.Unlock()
				for _, a := range arts {
					b, err := os.ReadFile(a.File)
					if err != nil {
						return err
					}
					if string(oci.DigestOf(b)) != string(a.Digest) || int64(len(b)) != a.Size {
						return fmt.Errorf("%s is not its digest", a.Name)
					}
					uploaded[string(a.Digest)] = b
				}
				return nil
			},
		}, func(r protocol.PipelineStepReport) { reports = append(reports, r) })
		return res, reports
	}
	m := Machine{OS: runtime.GOOS, Arch: runtime.GOARCH, Container: &protocol.ContainerRuntime{Name: "podman", Path: podman, Rootless: true}}

	res, reports := run("a", m)
	if res.State != protocol.PipelinePassed || len(res.Steps) != 2 || res.Steps[1].Name != "image:web" || res.Steps[1].State != protocol.StepPassed ||
		!res.Steps[1].Release || res.Requires == nil || !res.Requires.Container {
		t.Fatalf("result %+v", res)
	}
	if !slices.ContainsFunc(reports, func(r protocol.PipelineStepReport) bool {
		return r.Name == "image:web" && r.State == protocol.StepPending
	}) {
		t.Fatalf("the image step was not planned: %+v", reports)
	}
	if len(res.Images) != 1 {
		t.Fatalf("images %+v", res.Images)
	}
	im := res.Images[0]
	if im.Name != "web" || im.Digest != string(root.Digest) || im.MediaType != oci.MediaTypeImageManifest || im.Size != root.Size ||
		im.Platform != "linux/"+runtime.GOARCH {
		t.Fatalf("image %+v, want root %+v", im, root)
	}
	// The manifest, the config and the layer reached the hub.
	if len(uploaded) != 3 || uploaded[string(root.Digest)] == nil {
		t.Fatalf("uploaded %d blobs", len(uploaded))
	}
	if strings.TrimSpace(res.ComposeFiles["deploy/compose.yaml"]) != "services:\n  web:\n    image: web" {
		t.Fatalf("compose files %+v", res.ComposeFiles)
	}
	log, _ := os.ReadFile(logFile)
	if !strings.Contains(string(log), "build -f deploy/Containerfile -t localhost/syre-build/web:pla --build-arg VERSION=1.2 .") ||
		!strings.Contains(string(log), "save --format oci-archive -o ") || !strings.Contains(string(log), "rmi localhost/syre-build/web:pla") {
		t.Fatalf("runtime calls:\n%s", log)
	}

	// A failing build fails its step and the run, with a digest; nothing is uploaded.
	if err := os.WriteFile(failFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	clear(uploaded)
	res, _ = run("b", m)
	if res.State != protocol.PipelineFailed || res.Steps[1].State != protocol.StepFailed || res.Steps[1].Exit != 125 ||
		!strings.Contains(res.Steps[1].Tail, "no such file") || len(res.Images) != 0 || len(uploaded) != 0 {
		t.Fatalf("failed build %+v", res)
	}
	if d := res.Digest; d == nil || d.Verify == nil || d.Verify.Step != "image:web" {
		t.Fatalf("digest %+v", res.Digest)
	}

	// No container runtime: refused, nothing run.
	m.Container = nil
	if res, _ := run("c", m); res.State != protocol.PipelineRefused || !strings.Contains(res.Error, "container runtime") {
		t.Fatalf("no runtime: %+v", res)
	}
}
