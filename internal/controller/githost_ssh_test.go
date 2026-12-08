package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/store"
)

// sshKeyFile is an ed25519 key pair for an ssh client: its private key file and public key.
type sshKeyFile struct {
	file string
	pub  ssh.PublicKey
}

func newSSHKeyFile(t *testing.T, dir, name string) sshKeyFile {
	t.Helper()
	pub, sk, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(sk, name)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return sshKeyFile{file: file, pub: p}
}

func (k sshKeyFile) line() string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.pub))) }

// realSSH is the ssh client git should run: past the fake ssh this package's tests put
// first on PATH elsewhere (installFakeSSH); on Windows (no fake there) the one git's own
// shell finds, Git for Windows' ssh, since Windows' OpenSSH can stall git's pipes.
// "" when there is none.
func realSSH() string {
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("ssh"); err != nil {
			return ""
		}
		return "ssh"
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || filepath.Base(dir) == "ssh-shim" {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, "ssh")); err == nil && !fi.IsDir() {
			return filepath.Join(dir, "ssh")
		}
	}
	return ""
}

// sshGit runs git with key as its only SSH identity, trusting only the host key known.
func sshGit(t *testing.T, key sshKeyFile, known, dir string, args ...string) (string, bool) {
	t.Helper()
	// The known hosts file is quoted inside the option: ssh splits its value on spaces.
	sshCmd := fmt.Sprintf("'%s' -F none -i '%s' -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o 'UserKnownHostsFile=\"%s\"'",
		filepath.ToSlash(realSSH()), filepath.ToSlash(key.file), filepath.ToSlash(known))
	cmd := exec.Command("git", append([]string{"-c", "user.name=P", "-c", "user.email=p@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+sshCmd, "GIT_SSH_VARIANT=ssh", "GIT_TERMINAL_PROMPT=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err == nil
}

// Git over SSH on a hub with authentication: off until a listener is served; a person's
// key added under Settings → Devices (REST, a person's route an MCP credential cannot
// use) clones and pushes, and the push records the person and starts a pipeline run; a
// machine signs in with its fleet identity (its transfer key); an unknown or removed key
// is refused. The repo views carry the SSH URL on the hub's public host and the server's
// port, and the host key's fingerprint is shown.
func TestHostedRepoOverSSH(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	srv, ts, _ := newMachineAuthServer(t)
	ctx := context.Background()
	admin := map[string]string{"Authorization": "Bearer " + machineAdminTok, "Content-Type": "application/json"}
	call := func(method, path, body string, hdr map[string]string, want int) []byte {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		resp := doReq(t, method, ts.URL+path, r, hdr)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
		return raw
	}

	// Off until served.
	var sshView struct {
		Enabled     bool   `json:"enabled"`
		Port        int    `json:"port"`
		Fingerprint string `json:"fingerprint"`
		HostKey     string `json:"host_key"`
	}
	_ = json.Unmarshal(call(http.MethodGet, "/api/git/ssh", "", admin, http.StatusOK), &sshView)
	if sshView.Enabled {
		t.Fatalf("ssh on before it was served: %+v", sshView)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeGitSSH(ln) }()
	t.Cleanup(func() {
		srv.closeGitSSH()
		if err := <-served; err != nil {
			t.Errorf("serve ssh: %v", err)
		}
	})
	port := ln.Addr().(*net.TCPAddr).Port
	waitFor(t, 5*time.Second, "the ssh server", func() bool { return srv.hub.mods.githost.SSH().Port == port })
	_ = json.Unmarshal(call(http.MethodGet, "/api/git/ssh", "", admin, http.StatusOK), &sshView)
	if !sshView.Enabled || sshView.Port != port || !strings.HasPrefix(sshView.Fingerprint, "SHA256:") {
		t.Fatalf("ssh view %+v", sshView)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(srv.cfg.DBPath), "syre-git-host-key")); err != nil {
		t.Fatalf("the host key is not in the Syre home: %v", err)
	}
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(known, []byte(fmt.Sprintf("[127.0.0.1]:%d %s\n", port, sshView.HostKey)), 0o600); err != nil {
		t.Fatal(err)
	}

	var proj store.Project
	_ = json.Unmarshal(call(http.MethodPost, "/api/projects", `{"name":"Hosted"}`, admin, http.StatusCreated), &proj)
	var created struct {
		store.Repo
		CloneURL string `json:"clone_url"`
		SSHURL   string `json:"ssh_url"`
	}
	_ = json.Unmarshal(call(http.MethodPost, "/api/projects/"+proj.SID+"/repos", `{"hosted":true,"name":"api"}`, admin, http.StatusCreated), &created)
	if want := fmt.Sprintf("ssh://hub.example.ts.net:%d/Hosted/api.git", port); created.SSHURL != want {
		t.Fatalf("ssh url %q, want %q", created.SSHURL, want)
	}
	url := fmt.Sprintf("ssh://git@127.0.0.1:%d/Hosted/api.git", port)

	keysDir := t.TempDir()
	person, machine, stranger := newSSHKeyFile(t, keysDir, "person"), newSSHKeyFile(t, keysDir, "machine"), newSSHKeyFile(t, keysDir, "stranger")

	// An MCP credential cannot add a key (a person's route).
	now := time.Now().UTC()
	secret, hash, err := auth.NewDeviceSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.CreateDevice(ctx, store.Device{Name: "orchestrator", Kind: store.DeviceKindMCP, SecretHash: hash, CreatedAt: now,
		LastUsedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	mcpHdr := map[string]string{"Authorization": "Bearer " + secret, "Content-Type": "application/json"}
	body, _ := json.Marshal(map[string]string{"name": "laptop", "public_key": person.line() + " me@laptop"})
	resp := doReq(t, http.MethodPost, ts.URL+"/api/git/ssh-keys", bytes.NewReader(body), mcpHdr)
	_ = resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("an MCP credential added an ssh key: %d", resp.StatusCode)
	}
	var key githost.SSHKey
	_ = json.Unmarshal(call(http.MethodPost, "/api/git/ssh-keys", string(body), admin, http.StatusCreated), &key)
	if key.Name != "laptop" || key.Fingerprint != ssh.FingerprintSHA256(person.pub) {
		t.Fatalf("key %+v", key)
	}
	call(http.MethodPost, "/api/git/ssh-keys", `{"public_key":"ssh-dss AAAA"}`, admin, http.StatusBadRequest)

	// The machine's fleet identity: its transfer key, as worker.hello registers it.
	if _, err := srv.store.EnsureWorker(ctx, store.Worker{ID: wA, Name: "builder"}); err != nil {
		t.Fatal(err)
	}
	testMachineCredential(t, srv, wA) // it joined with a code
	if _, err := srv.store.SetTransferKey(ctx, store.TransferKey{WorkerID: wA, PublicKey: machine.line(), Fingerprint: ssh.FingerprintSHA256(machine.pub),
		RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}

	if realSSH() == "" {
		t.Skip("no ssh client")
	}
	work := filepath.Join(t.TempDir(), "work")
	if out, ok := sshGit(t, person, known, t.TempDir(), "clone", "-q", url, work); !ok {
		t.Fatalf("person clone: %s", out)
	}
	if err := os.MkdirAll(filepath.Join(work, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".syre", "pipeline.toml"), []byte(hostedPipeline), 0o644); err != nil {
		t.Fatal(err)
	}
	sshGit(t, person, known, work, "add", "-A")
	sshGit(t, person, known, work, "commit", "-q", "-m", "the pipeline")
	if out, ok := sshGit(t, person, known, work, "push", "-q", "origin", "HEAD:main"); !ok {
		t.Fatalf("person push: %s", out)
	}
	head, _ := sshGit(t, person, known, work, "rev-parse", "HEAD")

	// The push over SSH is a push like any other: its run is queued.
	waitFor(t, 10*time.Second, "the ssh push's pipeline run", func() bool {
		if err := srv.hub.mods.bus.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		runs, _ := srv.hub.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: created.ID})
		return len(runs) == 1 && runs[0].SHA == head && runs[0].Trigger == pipeline.TriggerPush
	})
	keys, _ := srv.hub.mods.githost.ListSSHKeys(ctx)
	if len(keys) != 1 || keys[0].LastUsedAt.IsZero() {
		t.Fatalf("keys %+v", keys)
	}

	if out, ok := sshGit(t, machine, known, t.TempDir(), "clone", "-q", url, "m"); !ok {
		t.Fatalf("machine clone: %s", out)
	}
	if out, ok := sshGit(t, stranger, known, t.TempDir(), "clone", "-q", url, "s"); ok || !strings.Contains(out, "Permission denied") {
		t.Fatalf("a stranger cloned: %s", out)
	}

	// A removed key, a revoked machine, a machine without its key: refused.
	call(http.MethodDelete, "/api/git/ssh-keys/"+key.ID, "", admin, http.StatusOK)
	if out, ok := sshGit(t, person, known, t.TempDir(), "ls-remote", url); ok {
		t.Fatalf("a removed key: %s", out)
	}
	if _, err := srv.revokeAndDisconnect(ctx, wA, "test"); err != nil {
		t.Fatal(err)
	}
	if out, ok := sshGit(t, machine, known, t.TempDir(), "ls-remote", url); ok {
		t.Fatalf("a revoked machine: %s", out)
	}
	testMachineCredential(t, srv, wA) // joined again
	if out, ok := sshGit(t, machine, known, t.TempDir(), "ls-remote", url); !ok {
		t.Fatalf("a machine that joined again: %s", out)
	}
	if err := srv.store.DeleteTransferKey(ctx, wA); err != nil {
		t.Fatal(err)
	}
	if out, ok := sshGit(t, machine, known, t.TempDir(), "ls-remote", url); ok {
		t.Fatalf("a machine without its key: %s", out)
	}
}
