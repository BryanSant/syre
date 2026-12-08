package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// healthServerSource is the deployed service of TestDeployWithRealSyred: an HTTP server
// whose /healthz answers 200 with its release, or 500 with -unhealthy (after printing
// its secret, which must reach no report unredacted); with -panic-after it stays healthy
// but starts printing a failure (and its secret) after a while.
const healthServerSource = `package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	port := flag.Int("port", 0, "")
	unhealthy := flag.Bool("unhealthy", false, "")
	panicAfter := flag.Duration("panic-after", 0, "")
	flag.Parse()
	fmt.Println("starting release", os.Getenv("SYRE_RELEASE"))
	if *unhealthy {
		fmt.Println("panic: dial db: password", os.Getenv("DB_PASSWORD"), "rejected")
	}
	if *panicAfter > 0 {
		go func() {
			time.Sleep(*panicAfter)
			for {
				fmt.Println("panic: lost the db: password", os.Getenv("DB_PASSWORD"), "rejected")
				time.Sleep(300 * time.Millisecond)
			}
		}()
	}
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if *unhealthy {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, os.Getenv("SYRE_RELEASE"))
	})
	if err := http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", *port), nil); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
`

// systemdUserOrSkip skips unless this machine runs user units that outlive sessions:
// a systemd user manager and lingering on (the test never enables lingering itself).
func systemdUserOrSkip(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("deploy targets are Linux machines (systemd user units)")
	}
	if testing.Short() {
		t.Skip("runs a real service under systemd")
	}
	if err := exec.Command("systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skipf("no systemd user manager: %v", err)
	}
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	out, err := exec.Command("loginctl", "show-user", u.Username, "--property=Linger", "--value").Output()
	if err != nil || strings.TrimSpace(string(out)) != "yes" {
		t.Skipf("lingering is off for %s", u.Username)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain to build the deployed service")
	}
}

// The F3 exit criterion's target half with a real syred under systemd: a release reaches
// a serving machine, which fetches its binary over the link, runs it as a user unit in
// the deploy slice and passes its health gate; the next release fails its gate and the
// machine puts the first back by itself, with the failing service's log tail redacted.
// A third passes its gate but then logs a failure: syred's checks report it, the hub
// opens an incident in the deploy's watch window, rolls the deploy back (the machine runs
// the first release again), files a bug issue, and resolves the incident once the log
// stays quiet.
func TestDeployWithRealSyred(t *testing.T) {
	t.Parallel()
	systemdUserOrSkip(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The service's binary.
	src := t.TempDir()
	for name, text := range map[string]string{"main.go": healthServerSource, "go.mod": "module healthsrv\n\ngo 1.22\n"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	binPath := filepath.Join(t.TempDir(), "api-linux-amd64")
	build := exec.Command("go", "build", "-o", binPath, ".")
	build.Dir, build.Env = src, append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	binary, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close() // the service listens there
	deployFile := func(flags string) string {
		return fmt.Sprintf(`[service.api]
kind = "binary"
artifact = "api-linux-amd64"
run = "{bin} -port %d%s"
secrets = "api"

[service.api.health]
http = "http://127.0.0.1:%d/healthz"
interval = "1s"
timeout = "500ms"
start_grace = "500ms"

[[service.api.log]]
match = "panic:"
`, port, flags, port)
	}

	cs := newChatServer(t)
	project := fmt.Sprintf("e2e%d", time.Now().UnixNano()%1_000_000_000)
	unit := wdeploy.UnitName(project, "staging", "api")
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	unitDir := filepath.Join(me.HomeDir, ".config", "systemd", "user")
	t.Cleanup(func() {
		// Leave no unit behind, whatever happened.
		_ = exec.Command("systemctl", "--user", "disable", "--now", unit).Run()
		_ = os.Remove(filepath.Join(unitDir, unit))
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	})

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
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: pipelineTestRemote, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)

	// A fake builder and a real serving syred.
	builder := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	const targetID = "worker-deploy-e2e"
	stateDir := t.TempDir()
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID, wCfg.Name, wCfg.HostGroup = targetID, "deploy-e2e", "deploy-e2e"
	wCfg.StateDir = stateDir
	wCfg.AllowedRoots = []string{t.TempDir()}
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, 10*time.Second, "syred to connect", func() bool { return cs.h.IsWorkerConnected(targetID) })
	// A production-like target: it runs deploys only (no pipeline run lands on it).
	if err := cs.st.SetWorkerPolicy(ctx, targetID, `{"role":"serving"}`); err != nil {
		t.Fatal(err)
	}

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
	envAPI(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "deploy-e2e"}, http.StatusOK)
	envAPI(http.MethodPut, "/api/environments/"+staging.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": stagingSecret}}, http.StatusOK)

	// finalDeploy waits for the environment's latest deploy to end and returns it.
	finalDeploy := func(after string) deploy.Deploy {
		t.Helper()
		var d deploy.Deploy
		waitFor(t, 60*time.Second, "a deploy to end", func() bool {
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

	// Release 1 passes its gate and runs.
	const sha1 = "1111aaaa2222bbbb3333cccc4444dddd5555eeee"
	if _, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: proj.ID, RepoID: repos[0].ID, Ref: "main", SHA: sha1, Trigger: pipeline.TriggerMerge}); err != nil {
		t.Fatal(err)
	}
	passRunWith(t, cs, builder, sha1, binary, deployFile(""))
	d1 := finalDeploy("")
	if d1.State != protocol.DeploySucceeded {
		t.Fatalf("deploy 1 %s: %+v", d1.State, d1.Targets)
	}
	rel1, err := cs.h.mods.deploys.Release(ctx, d1.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if d1.Targets[0].Health != protocol.HealthPassed {
		t.Fatalf("deploy 1 %+v", d1.Targets)
	}
	if code, body := healthz(); code != http.StatusOK || body != rel1.SID {
		t.Fatalf("the service answers %d %q, want release %s", code, body, rel1.SID)
	}
	if out, _ := exec.Command("systemctl", "--user", "is-active", unit).Output(); strings.TrimSpace(string(out)) != "active" {
		t.Fatalf("%s is %s", unit, out)
	}
	if out, _ := exec.Command("systemctl", "--user", "show", unit, "--property=Slice", "--value").Output(); strings.TrimSpace(string(out)) != guard.DeploySlice {
		t.Fatalf("%s runs in slice %q", unit, out)
	}
	secrets := filepath.Join(stateDir, "deploys", project, "staging", "releases", rel1.SID, "api", "secrets.env")
	if fi, err := os.Stat(secrets); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file %v %v", fi, err)
	}

	// Release 2 fails its gate: the machine runs release 1 again by itself.
	const sha2 = "9999aaaa8888bbbb7777cccc6666dddd5555eeee"
	if _, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: proj.ID, RepoID: repos[0].ID, Ref: "main", SHA: sha2, Trigger: pipeline.TriggerMerge}); err != nil {
		t.Fatal(err)
	}
	passRunWith(t, cs, builder, sha2, binary, deployFile(" -unhealthy"))
	d2 := finalDeploy(d1.ID)
	if d2.State != protocol.DeployRolledBack {
		t.Fatalf("deploy 2 %s: %+v", d2.State, d2.Targets)
	}
	tg := d2.Targets[0]
	if !tg.RolledBack || tg.Health != protocol.HealthFailed || !strings.Contains(tg.Error, "api failed its health check") ||
		!strings.Contains(tg.LogTail, "panic: dial db") || strings.Contains(tg.LogTail, stagingSecret) || d2.PreviousReleaseID != rel1.ID {
		t.Fatalf("deploy 2 target %+v", tg)
	}
	waitFor(t, 10*time.Second, "release 1 to answer again", func() bool {
		code, body := healthz()
		return code == http.StatusOK && body == rel1.SID
	})
	if cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, staging.ID); cur != rel1.ID {
		t.Fatalf("staging runs %q", cur)
	}

	// Release 3 passes its gate, then logs a failure: an incident in its watch window
	// rolls it back, files one issue, and resolves once the log is quiet again.
	const sha3 = "3333aaaa8888bbbb7777cccc6666dddd5555eeee"
	if _, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: proj.ID, RepoID: repos[0].ID, Ref: "main", SHA: sha3, Trigger: pipeline.TriggerMerge}); err != nil {
		t.Fatal(err)
	}
	passRunWith(t, cs, builder, sha3, binary, deployFile(" -panic-after 3s"))
	d3 := finalDeploy(d2.ID)
	if d3.State != protocol.DeploySucceeded {
		t.Fatalf("deploy 3 %s: %+v", d3.State, d3.Targets)
	}
	var inc incident.Incident
	waitFor(t, 60*time.Second, "an incident to roll release 3 back and file its issue", func() bool {
		flushEvents(t, cs.testHub)
		list, _ := cs.h.mods.incidents.List(ctx, incident.Filter{ProjectID: proj.ID})
		if len(list) != 1 || list[0].IssueID == "" {
			return false
		}
		inc = list[0]
		return true
	})
	if inc.Kind != protocol.CheckLog || inc.RolledBackID != d3.ID || inc.ReleaseID != d3.ReleaseID ||
		inc.Signature != "panic: lost the db: password [REDACTED] rejected" || strings.Contains(inc.Detail+inc.LogTail, stagingSecret) {
		t.Fatalf("incident %+v", inc)
	}
	waitFor(t, 60*time.Second, "release 1 to run again", func() bool {
		flushEvents(t, cs.testHub)
		cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, staging.ID)
		code, body := healthz()
		return cur == rel1.ID && code == http.StatusOK && body == rel1.SID
	})
	bug, err := cs.st.GetIssue(ctx, inc.IssueID)
	if err != nil || !slices.Contains(bug.Labels, incident.Label) || !strings.Contains(bug.Body, "panic: lost the db") || strings.Contains(bug.Body, stagingSecret) {
		t.Fatalf("issue %+v %v", bug, err)
	}
	waitFor(t, 60*time.Second, "the incident to resolve", func() bool {
		flushEvents(t, cs.testHub)
		cur, _ := cs.h.mods.incidents.Get(ctx, inc.ID)
		return cur.State == incident.StateResolved
	})
}
