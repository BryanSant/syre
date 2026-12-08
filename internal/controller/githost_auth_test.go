package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// tryGit runs git with no credential helper and no prompt; it returns the output and
// whether git succeeded.
func tryGit(t *testing.T, dir string, args ...string) (string, bool) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper=", "-c", "user.name=P", "-c", "user.email=p@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err == nil
}

// With authentication on, the hub's git host takes the credentials its REST API does,
// as HTTP Basic passwords: a person's device credential and the recovery key read and
// write, a machine credential reads and writes, an MCP credential only reads; no
// credential, a wrong one, or a revoked machine's is refused. A machine the hub attaches
// to itself is minted a credential for git when it links (the one before is revoked);
// a machine that joined with its own gets none.
func TestHostedRepoCredentials(t *testing.T) {
	t.Parallel()
	srv, ts, _ := newMachineAuthServer(t)
	ctx := context.Background()
	admin := map[string]string{"Authorization": "Bearer " + machineAdminTok, "Content-Type": "application/json"}
	post := func(path, body string, want int) []byte {
		t.Helper()
		resp := doReq(t, http.MethodPost, ts.URL+path, strings.NewReader(body), admin)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("POST %s: %d %s", path, resp.StatusCode, raw)
		}
		return raw
	}
	var proj store.Project
	_ = json.Unmarshal(post("/api/projects", `{"name":"Hosted"}`, http.StatusCreated), &proj)
	var created struct {
		CloneURL string `json:"clone_url"`
	}
	_ = json.Unmarshal(post("/api/projects/"+proj.SID+"/repos", `{"hosted":true,"name":"api"}`, http.StatusCreated), &created)
	// The clone URL is on the hub's public URL; the test reaches it on the test server.
	if created.CloneURL != "https://hub.example.ts.net/git/Hosted/api.git" {
		t.Fatalf("clone url %q", created.CloneURL)
	}
	repoURL := func(token string) string {
		u, _ := url.Parse(ts.URL + "/git/Hosted/api.git")
		if token != "" {
			u.User = url.UserPassword("syre", token)
		}
		return u.String()
	}

	now := time.Now().UTC()
	device := func(name, kind string) string {
		secret, hash, err := auth.NewDeviceSecret()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := srv.store.CreateDevice(ctx, store.Device{Name: name, Kind: kind, SecretHash: hash, CreatedAt: now, LastUsedAt: now,
			ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		return secret
	}
	person, mcp := device("laptop", store.DeviceKindCLI), device("orchestrator", store.DeviceKindMCP)
	machine := testMachineCredential(t, srv, wA)

	// A person clones the empty repo and pushes.
	work := filepath.Join(t.TempDir(), "work")
	if out, ok := tryGit(t, t.TempDir(), "clone", "-q", repoURL(person), work); !ok {
		t.Fatalf("person clone: %s", out)
	}
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tryGit(t, work, "add", "README.md")
	tryGit(t, work, "commit", "-q", "-m", "first")
	if out, ok := tryGit(t, work, "push", "-q", "origin", "main"); !ok {
		t.Fatalf("person push: %s", out)
	}

	// No credential, a wrong one: refused.
	for _, tok := range []string{"", "sdv_" + strings.Repeat("0", 40), "smc_nope"} {
		if out, ok := tryGit(t, t.TempDir(), "ls-remote", repoURL(tok)); ok {
			t.Fatalf("ls-remote with %q: %s", tok, out)
		}
	}
	// A browser session cookie never authenticates git.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/git/Hosted/api.git/info/refs?service=git-upload-pack", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: person})
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie: %v %v", resp, err)
	}

	// The recovery key and a machine read and write; an MCP credential only reads.
	for name, tok := range map[string]string{"recovery key": machineAdminTok, "machine": machine} {
		dir := filepath.Join(t.TempDir(), "c")
		if out, ok := tryGit(t, t.TempDir(), "clone", "-q", repoURL(tok), dir); !ok {
			t.Fatalf("%s clone: %s", name, out)
		}
		tryGit(t, dir, "commit", "-q", "--allow-empty", "-m", name)
		if out, ok := tryGit(t, dir, "push", "-q", "origin", "main"); !ok {
			t.Fatalf("%s push: %s", name, out)
		}
	}
	mcpDir := filepath.Join(t.TempDir(), "m")
	if out, ok := tryGit(t, t.TempDir(), "clone", "-q", repoURL(mcp), mcpDir); !ok {
		t.Fatalf("mcp clone: %s", out)
	}
	tryGit(t, mcpDir, "commit", "-q", "--allow-empty", "-m", "mcp")
	if out, ok := tryGit(t, mcpDir, "push", "-q", "origin", "main"); ok || !strings.Contains(out, "403") {
		t.Fatalf("mcp push: %v %s", ok, out)
	}

	// A revoked machine is refused.
	if _, err := srv.revokeAndDisconnect(ctx, wA, "test"); err != nil {
		t.Fatal(err)
	}
	if out, ok := tryGit(t, t.TempDir(), "ls-remote", repoURL(machine)); ok {
		t.Fatalf("revoked machine: %s", out)
	}

	// The git credential of machines the hub attaches to itself.
	const local, joined = "0196a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a77", "0196a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a78"
	for id, launch := range map[string]string{local: store.LaunchLocal, joined: store.LaunchManual} {
		if _, err := srv.store.EnsureWorker(ctx, store.Worker{ID: id, Name: "box-" + id[len(id)-2:], Launch: launch}); err != nil {
			t.Fatal(err)
		}
	}
	creds := machineGitCredentials{srv}
	if _, ok, err := creds.ForMachine(ctx, joined); err != nil || ok {
		t.Fatalf("a joined machine got a git credential: %v %v", ok, err)
	}
	first, ok, err := creds.ForMachine(ctx, local)
	if err != nil || !ok {
		t.Fatalf("local machine: %v %v", ok, err)
	}
	second, _, _ := creds.ForMachine(ctx, local)
	if out, ok := tryGit(t, t.TempDir(), "ls-remote", repoURL(second)); !ok {
		t.Fatalf("the newest git credential: %s", out)
	}
	if out, ok := tryGit(t, t.TempDir(), "ls-remote", repoURL(first)); ok {
		t.Fatalf("the replaced git credential still works: %s", out)
	}
	list, _ := srv.store.ListMachineCredentials(ctx, local)
	active := 0
	for _, c := range list {
		if c.RevokedAt == nil {
			active++
			if c.Source != store.MachineCredGit {
				t.Fatalf("credential source %q", c.Source)
			}
		}
	}
	if active != 1 {
		t.Fatalf("%d active git credentials", active)
	}
	// It never shows when printed; JSON carries it to the machine.
	s := protocol.GitCredential{Credential: protocol.Secret(second)}
	if printed := fmt.Sprintf("%v %+v %#v %s", s, s, s, s.Credential); strings.Contains(printed, second) {
		t.Fatalf("the credential prints: %s", printed)
	}
	if b, err := json.Marshal(s); err != nil || !strings.Contains(string(b), second) {
		t.Fatalf("json %s %v", b, err)
	}
}
