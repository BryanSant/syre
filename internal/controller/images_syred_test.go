package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// podmanComposeOrSkip skips unless SYRE_TEST_PODMAN=1 and this machine has rootless
// Podman with a compose command, and runs user units (systemdUserOrSkip).
func podmanComposeOrSkip(t *testing.T) wdeploy.Containers {
	t.Helper()
	if os.Getenv("SYRE_TEST_PODMAN") != "1" {
		t.Skip("set SYRE_TEST_PODMAN=1 to build, push and run images with this machine's Podman")
	}
	systemdUserOrSkip(t)
	c, err := wdeploy.DetectContainers(context.Background())
	if err != nil {
		t.Skip(err)
	}
	if c.Runtime.Name != "podman" {
		t.Skipf("the runtime is %s, not podman", c.Runtime.Name)
	}
	return c
}

// M2's exit criterion with everything real but the agent (docs/design/factory.md,
// "Images", "Compose services"): a real syred runs a repo's pipeline at a commit and
// builds its [[image]] with Podman, pushes every blob to the hub over its link; the hub
// records it in its own registry (pullable over /v2/ with Syre's client); a release pins
// it by digest in its compose file; the same syred, as the staging target, pulls it by
// digest over its link, loads it into Podman, runs the compose project as a systemd user
// unit in the deploy slice and passes its health gate. The next commit's release fails
// its gate and the machine puts the first back by itself. No forge and no registry
// outside the hub: the repo is a local one, the image lives in the hub.
func TestContainerServiceWithRealSyred(t *testing.T) {
	t.Parallel()
	c := podmanComposeOrSkip(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The service: a static binary the image runs (built here; the pipeline only builds
	// the image around it).
	src := t.TempDir()
	for name, text := range map[string]string{"main.go": healthServerSource, "go.mod": "module healthsrv\n\ngo 1.22\n"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin := filepath.Join(t.TempDir(), "shop")
	if err := os.MkdirAll(filepath.Join(origin, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	gobuild := exec.Command("go", "build", "-o", filepath.Join(origin, "dist", "web"), ".")
	gobuild.Dir, gobuild.Env = src, append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := gobuild.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close() // the service listens there

	project := fmt.Sprintf("img%d", time.Now().UnixNano()%1_000_000_000)
	unit := wdeploy.UnitName(project, "staging", "shop")
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	unitDir := filepath.Join(me.HomeDir, ".config", "systemd", "user")
	// The runtime as the user's units see it: the tests' $HOME is a throwaway, the
	// applier's (and the units') is the passwd home.
	podman := func(args ...string) *exec.Cmd {
		cmd := exec.Command(c.Runtime.Path, args...)
		cmd.Env = append(os.Environ(), "HOME="+me.HomeDir)
		return cmd
	}
	t.Cleanup(func() {
		// Leave no unit, container or image behind, whatever happened.
		_ = exec.Command("systemctl", "--user", "disable", "--now", unit).Run()
		_ = os.Remove(filepath.Join(unitDir, unit))
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		out, _ := podman("ps", "-a", "--format", "{{.ID}}", "--filter", "label=com.docker.compose.project=syre-"+project+"-staging-shop").Output()
		for _, id := range strings.Fields(string(out)) {
			_ = podman("rm", "-f", id).Run()
		}
		_ = podman("pod", "rm", "-f", "pod_syre-"+project+"-staging-shop").Run()
		out, _ = podman("images", "--format", "{{.Repository}}:{{.Tag}}").Output()
		for _, ref := range strings.Fields(string(out)) {
			if strings.HasPrefix(ref, "localhost/"+project+"/") {
				_ = podman("rmi", "-f", ref).Run()
			}
		}
	})

	// The repo: the binary, a Containerfile around it, a pipeline that only builds the
	// image, and a compose service whose web runs it on the host's network.
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", origin}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(flags string) string {
		t.Helper()
		files := map[string]string{
			".syre/pipeline.toml": "[[image]]\nname = \"web\"\ncontainerfile = \"Containerfile\"\n",
			"Containerfile":       "FROM scratch\nCOPY dist/web /web\nENTRYPOINT [\"/web\"]\n",
			".syre/deploy.toml": fmt.Sprintf(`[service.shop]
kind = "compose"
compose = "compose.yaml"
images = { web = "web" }
secrets = "api"

[service.shop.health]
http = "http://127.0.0.1:%d/healthz"
interval = "1s"
timeout = "500ms"
start_grace = "2s"
`, port),
			"compose.yaml": fmt.Sprintf(`services:
  web:
    image: web
    network_mode: host
    command: ["-port", "%d"%s]
    environment:
      SYRE_RELEASE: ${SYRE_RELEASE}
      DB_PASSWORD: ${DB_PASSWORD}
`, port, flags),
		}
		for name, body := range files {
			p := filepath.Join(origin, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git("add", "-A")
		git("commit", "-q", "-m", "shop"+flags)
		return git("rev-parse", "HEAD")
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "T")
	sha1 := commit("")

	cs := newChatServer(t)
	if err := cs.st.CreateProject(ctx, store.Project{Name: project}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	var proj store.Project
	for _, p := range projs {
		if p.Name == project {
			proj = p
		}
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "shop", RemoteURL: origin, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)

	// One real syred builds and is the staging target (a dedicated machine runs both).
	const machineID = "worker-image-e2e"
	stateDir, root := t.TempDir(), t.TempDir()
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID, wCfg.Name, wCfg.HostGroup = machineID, "image-e2e", "image-e2e"
	wCfg.StateDir, wCfg.AllowedRoots = stateDir, []string{root}
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	// The machine's real runtime in its facts (the test daemon's are fixed): the hub
	// places a pipeline that builds images only on a machine that has one.
	daemon.Prober = worker.StaticProber(protocol.MachineFacts{OSName: runtime.GOOS, CPUCores: runtime.NumCPU(), RAMTotalMB: 16384,
		ContainerRuntimes: []protocol.ContainerRuntime{c.Runtime}})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, 10*time.Second, "syred to connect", func() bool { return cs.h.IsWorkerConnected(machineID) })

	envAPI := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging deploy.EnvironmentView
	if err := json.Unmarshal(envAPI(http.MethodPost, "/api/projects/"+proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging); err != nil {
		t.Fatal(err)
	}
	envAPI(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "image-e2e"}, http.StatusOK)
	envAPI(http.MethodPut, "/api/environments/"+staging.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": stagingSecret}}, http.StatusOK)

	runAt := func(sha string) pipeline.Run {
		t.Helper()
		run, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: proj.ID, RepoID: repos[0].ID, Ref: "main", SHA: sha, Trigger: pipeline.TriggerMerge})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, 3*time.Minute, "the run to end", func() bool {
			r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
			return protocol.PipelineFinal(r.State)
		})
		run, _ = cs.h.mods.pipelines.Get(ctx, run.ID)
		if run.State != protocol.PipelinePassed {
			t.Fatalf("run %s: %s (steps %+v)", run.State, run.Error, run.Steps)
		}
		return run
	}
	finalDeploy := func(after string) deploy.Deploy {
		t.Helper()
		var d deploy.Deploy
		waitFor(t, 2*time.Minute, "a deploy to end", func() bool {
			flushEvents(t, cs.testHub)
			ds, _ := cs.h.mods.deploys.Deploys(ctx, deploy.DeployFilter{EnvironmentID: staging.ID, Limit: 1})
			if len(ds) == 1 && ds[0].ID != after && ds[0].State.Final() {
				d, _ = cs.h.mods.deploys.Deploy(ctx, ds[0].ID)
				return true
			}
			return false
		})
		return d
	}
	healthz := func() (int, string) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	// The run builds the image with Podman and pushes it over the link.
	run1 := runAt(sha1)
	img, err := cs.h.mods.pipelines.FindImage(ctx, repos[0].ID, sha1, "web")
	if err != nil {
		t.Fatalf("image: %v (run %+v)", err, run1)
	}
	if img.Reference != project+"/web:"+sha1 || len(img.Blobs) < 2 || img.Platform != "linux/amd64" && img.Platform != "linux/arm64" {
		t.Fatalf("image %+v", img)
	}
	// The hub's registry serves it over /v2/ to Syre's client.
	u, _ := url.Parse(cs.ts.URL)
	ref, err := oci.ParseReference(u.Host + "/" + img.Reference)
	if err != nil {
		t.Fatal(err)
	}
	pulled, err := oci.CreateLayout(filepath.Join(t.TempDir(), "pulled"))
	if err != nil {
		t.Fatal(err)
	}
	if d, err := (&oci.Client{}).Pull(ctx, ref, pulled, oci.PullOptions{}); err != nil || string(d.Digest) != img.Digest {
		t.Fatalf("pull over /v2/: %+v %v", d, err)
	}

	// Its release reaches staging: the image is pulled by digest over the link, loaded
	// into Podman, and the compose project runs as a user unit behind the health gate.
	d1 := finalDeploy("")
	if d1.State != protocol.DeploySucceeded || d1.Targets[0].Health != protocol.HealthPassed {
		t.Fatalf("deploy 1 %s: %+v", d1.State, d1.Targets)
	}
	rel1, err := cs.h.mods.deploys.Release(ctx, d1.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := healthz(); code != http.StatusOK || body != rel1.SID {
		t.Fatalf("the service answers %d %q, want release %s", code, body, rel1.SID)
	}
	if out, _ := exec.Command("systemctl", "--user", "show", unit, "--property=Slice", "--value").Output(); strings.TrimSpace(string(out)) != guard.DeploySlice {
		t.Fatalf("%s runs in slice %q", unit, out)
	}
	if out, err := podman("image", "exists", "localhost/"+project+"/web@"+img.Digest).CombinedOutput(); err != nil {
		t.Fatalf("podman does not have the image by its digest: %v %s", err, out)
	}
	journal, _ := exec.Command("journalctl", "--user", "-u", unit, "--no-pager", "-o", "cat").Output()
	if !strings.Contains(string(journal), "starting release "+rel1.SID) {
		t.Fatalf("the container's output is not in the unit's journal:\n%s", journal)
	}

	// The next commit's release fails its gate: back on the first by itself.
	sha2 := commit(`, "-unhealthy"`)
	runAt(sha2)
	d2 := finalDeploy(d1.ID)
	if d2.State != protocol.DeployRolledBack {
		t.Fatalf("deploy 2 %s: %+v", d2.State, d2.Targets)
	}
	if tg := d2.Targets[0]; !tg.RolledBack || tg.Health != protocol.HealthFailed || !strings.Contains(tg.LogTail, "panic: dial db") ||
		strings.Contains(tg.LogTail, stagingSecret) || d2.PreviousReleaseID != rel1.ID {
		t.Fatalf("deploy 2 target %+v", tg)
	}
	waitFor(t, 30*time.Second, "release 1 to answer again", func() bool {
		code, body := healthz()
		return code == http.StatusOK && body == rel1.SID
	})
	if cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, staging.ID); cur != rel1.ID {
		t.Fatalf("staging runs %q", cur)
	}
}
