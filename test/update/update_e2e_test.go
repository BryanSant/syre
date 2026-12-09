// Package update is the self-update end-to-end test (SYR-2KH66): real syre and syred
// binaries update themselves from a signed release site, then a broken release rolls
// back. It builds four binaries, so it runs only with SYRE_E2E_UPDATE=1 (CI runs it as
// its own step):
//
//	SYRE_E2E_UPDATE=1 go test -count=1 -timeout 10m ./test/update/
package update

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/running"
)

type env struct {
	t     *testing.T
	root  string
	repo  string
	site  *release.TestSite
	plat  release.Platform
	inst  string // the "installed" binaries the update replaces
	home  string
	url   string
	procs []*exec.Cmd
	logs  []*os.File
}

func repoRoot(t *testing.T) string {
	wd, _ := os.Getwd()
	for d := wd; d != filepath.Dir(d); d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
	}
	t.Fatal("no go.mod above the test")
	return ""
}

// build builds syre and syred at version into dir, trusting the site's key.
func (e *env) build(version, dir string) map[string][]byte {
	e.t.Helper()
	ld := "-X main.version=" + version + " -X github.com/BryanSant/syre/internal/release.keySPKI=" + e.site.SPKI
	out := map[string][]byte{}
	for _, b := range []string{"syre", "syred"} {
		bin := filepath.Join(dir, release.ExeName(b, e.plat))
		cmd := exec.Command("go", "build", "-ldflags", ld, "-o", bin, "./cmd/"+b)
		cmd.Dir = e.repo
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if o, err := cmd.CombinedOutput(); err != nil {
			e.t.Fatalf("build %s %s: %v\n%s", b, version, err, o)
		}
		raw, err := os.ReadFile(bin)
		if err != nil {
			e.t.Fatal(err)
		}
		out[b] = raw
	}
	return out
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func (e *env) start(name string, args ...string) {
	e.t.Helper()
	cmd := exec.Command(filepath.Join(e.inst, release.ExeName(name, e.plat)), args...)
	cmd.Env = append(os.Environ(),
		"SYRE_HOME="+e.home, "SYRED_HOME="+e.home, "SYRE_DOWNLOAD_URL="+e.site.URL(),
		"SYRE_NO_TRAY=1", "SYRE_UPDATE_WATCH_SECONDS=20", "SYRE_DISABLE_AGENT_DISCOVERY=1",
		"SYRE_SYRED_PATH="+filepath.Join(e.root, "no-local-syred"))
	log, err := os.Create(filepath.Join(e.root, name+".log"))
	if err != nil {
		e.t.Fatal(err)
	}
	e.logs = append(e.logs, log)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.procs = append(e.procs, cmd)
}

type status struct {
	Current  string `json:"current"`
	Phase    string `json:"phase"`
	Error    string `json:"error"`
	Machines []struct {
		Version string `json:"version"`
		State   string `json:"state"`
		Detail  string `json:"detail"`
	} `json:"machines"`
}

func (e *env) status() (status, bool) {
	c := http.Client{Timeout: 2 * time.Second}
	res, err := c.Get(e.url + "/api/update")
	if err != nil {
		return status{}, false
	}
	defer res.Body.Close()
	var s status
	return s, json.NewDecoder(res.Body).Decode(&s) == nil
}

func (e *env) post(path string) {
	c := http.Client{Timeout: 5 * time.Second}
	if res, err := c.Post(e.url+path, "application/json", bytes.NewReader(nil)); err == nil {
		res.Body.Close()
	}
}

func (e *env) waitFor(what string, d time.Duration, ok func(status) bool) status {
	e.t.Helper()
	deadline := time.Now().Add(d)
	var last status
	for time.Now().Before(deadline) {
		if s, got := e.status(); got {
			last = s
			if ok(s) {
				return s
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	e.dumpLogs()
	e.t.Fatalf("timed out waiting for %s; last status %+v", what, last)
	return last
}

func (e *env) dumpLogs() {
	for _, n := range []string{"syre", "syred"} {
		raw, _ := os.ReadFile(filepath.Join(e.root, n+".log"))
		e.t.Logf("--- %s.log ---\n%s", n, tail(string(raw), 4000))
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// brokenSyred builds a syred that passes the update's --version check and then does
// not start (it exits at once).
func (e *env) brokenSyred(version string) []byte {
	e.t.Helper()
	dir := filepath.Join(e.root, "broken")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	src := "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() {\n" +
		"\tif len(os.Args) > 1 && os.Args[1] == \"--version\" {\n\t\tfmt.Println(\"syred version " + version + "\")\n\t\treturn\n\t}\n\tos.Exit(1)\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module broken\n\ngo 1.21\n"), 0o644); err != nil {
		e.t.Fatal(err)
	}
	bin := filepath.Join(dir, release.ExeName("syred", e.plat))
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	if o, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("build the broken syred: %v\n%s", err, o)
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		e.t.Fatal(err)
	}
	return raw
}

// waitGone waits for dir to hold no files.
func (e *env) waitGone(dir string, d time.Duration) {
	e.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) == 0 {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, en := range entries {
		names = append(names, en.Name())
	}
	e.t.Fatalf("%s still holds %v: a rollback watch did not confirm", dir, names)
}

func (e *env) version(name string) string {
	out, _ := exec.Command(filepath.Join(e.inst, release.ExeName(name, e.plat)), "--version").CombinedOutput()
	return strings.TrimSpace(string(out))
}

func (e *env) stopAll() {
	for _, c := range e.procs {
		if c.Process != nil {
			_ = c.Process.Kill()
		}
	}
	// Processes a restart helper started have no handle here: their records do.
	for _, kind := range []string{running.KindHub, running.KindSyred} {
		for _, r := range running.Running(running.OSProcs{}, e.home, kind) {
			if p, err := os.FindProcess(r.PID); err == nil {
				_ = p.Kill()
			}
		}
	}
	for _, c := range e.procs {
		_, _ = c.Process.Wait()
	}
	// Windows cannot remove a file this process still has open.
	for _, f := range e.logs {
		_ = f.Close()
	}
}

func TestSelfUpdateEndToEnd(t *testing.T) {
	if os.Getenv("SYRE_E2E_UPDATE") != "1" {
		t.Skip("set SYRE_E2E_UPDATE=1 to build real binaries and update them")
	}
	root := t.TempDir()
	site, err := release.NewTestSite(filepath.Join(root, "site"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, root: root, repo: repoRoot(t), site: site, plat: release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
		inst: filepath.Join(root, "inst"), home: filepath.Join(root, "home")}
	for _, d := range []string{e.inst, e.home, filepath.Join(root, "v1"), filepath.Join(root, "v2"), filepath.Join(root, "v3")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(e.stopAll)

	v1 := e.build("0.9.0", filepath.Join(root, "v1"))
	v2 := e.build("0.9.1", filepath.Join(root, "v2"))
	for n, b := range v1 {
		if err := os.WriteFile(filepath.Join(e.inst, release.ExeName(n, e.plat)), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := site.Publish("0.9.1", []release.Platform{e.plat}, v2, true); err != nil {
		t.Fatal(err)
	}

	port := freePort(t)
	e.url = fmt.Sprintf("http://127.0.0.1:%d", port)
	e.start("syre", "serve", "--no-auth", "--listen", fmt.Sprintf("127.0.0.1:%d", port))
	e.waitFor("the hub", 30*time.Second, func(s status) bool { return s.Current == "0.9.0" })
	e.start("syred", "run", "--controller", fmt.Sprintf("ws://127.0.0.1:%d/ws/worker", port), "--enable-mock-driver", "--name", "e2e-box")
	e.waitFor("the machine", 30*time.Second, func(s status) bool { return len(s.Machines) == 1 && s.Machines[0].Version == "0.9.0" })

	// Check for Updates: the hub updates itself, then the machine.
	e.post("/api/update/check")
	e.waitFor("hub and machine on 0.9.1", 2*time.Minute, func(s status) bool {
		return s.Current == "0.9.1" && len(s.Machines) == 1 && s.Machines[0].Version == "0.9.1" && s.Machines[0].State == "current"
	})
	if v := e.version("syre"); !strings.Contains(v, "0.9.1") {
		t.Fatalf("installed syre reports %q", v)
	}
	if v := e.version("syred"); !strings.Contains(v, "0.9.1") {
		t.Fatalf("installed syred reports %q", v)
	}

	// Both rollback watches confirm and remove their saved old binaries (on Windows a
	// moment after they exit).
	e.waitGone(filepath.Join(e.home, "updates", "previous"), 30*time.Second)

	// A release whose syred does not start: it comes back on 0.9.1 and the hub says so.
	v3 := e.build("0.9.2", filepath.Join(root, "v3"))
	v3["syred"] = e.brokenSyred("0.9.2")
	if err := site.Publish("0.9.2", []release.Platform{e.plat}, v3, true); err != nil {
		t.Fatal(err)
	}
	e.post("/api/update/check")
	// The hub first sees syred reconnect on 0.9.1 ("came back on 0.9.1"); syred's own
	// rollback report follows a moment later and is what the machine settles on.
	e.waitFor("the broken update to roll back", 3*time.Minute, func(s status) bool {
		return s.Current == "0.9.2" && len(s.Machines) == 1 && s.Machines[0].State == "failed" &&
			s.Machines[0].Version == "0.9.1" && strings.Contains(s.Machines[0].Detail, "rolled back")
	})
	if v := e.version("syred"); !strings.Contains(v, "0.9.1") {
		t.Fatalf("after the rollback syred reports %q", v)
	}
	// The helper that rolled back runs from the saved old binary: on Windows it can be
	// removed only once the helper has exited.
	prev := filepath.Join(e.home, "updates", "previous")
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if os.RemoveAll(prev) == nil {
			break
		}
	}
	if os.Getenv("SYRE_E2E_DEBUG") != "" {
		time.Sleep(25 * time.Second)
		s, _ := e.status()
		t.Logf("status 25 s after the rollback: %+v", s)
		e.dumpLogs()
	}
}
