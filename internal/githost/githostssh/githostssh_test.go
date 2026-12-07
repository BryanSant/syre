package githostssh_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/githost/githostsql"
	"github.com/BryanSant/syre/internal/githost/githostssh"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The SSH server against the git host's own store and a fake of the core's repos, driven
// by a real git over a real ssh client where one is installed (OpenSSH on Windows, Linux
// and macOS), else by x/crypto's client running the exec request itself.

type fakeRepos struct{ repos []githost.CoreRepo }

func (f fakeRepos) Repo(_ context.Context, id string) (githost.CoreRepo, error) {
	for _, r := range f.repos {
		if r.ID == id {
			return r, nil
		}
	}
	return githost.CoreRepo{}, fmt.Errorf("%w: repo %s", githost.ErrNotFound, id)
}

func (f fakeRepos) Find(_ context.Context, project, repo string) (githost.CoreRepo, error) {
	for _, r := range f.repos {
		if !strings.EqualFold(r.Name, repo) {
			continue
		}
		for _, p := range r.Projects {
			if strings.EqualFold(p.Name, project) {
				return r, nil
			}
		}
	}
	return githost.CoreRepo{}, fmt.Errorf("%w: %s/%s", githost.ErrNotFound, project, repo)
}

// keys is the test's Authenticator: a key's fingerprint names a principal.
type keys map[string]hubapi.Principal

func (k keys) Principal(_ context.Context, key ssh.PublicKey) (hubapi.Principal, error) {
	if p, ok := k[ssh.FingerprintSHA256(key)]; ok {
		return p, nil
	}
	return hubapi.Principal{}, hubapi.ErrUnauthorized
}

// clientKey is a key pair a client signs in with: its private key file and signer.
type clientKey struct {
	file   string
	signer ssh.Signer
}

func newClientKey(t *testing.T, dir, name string) clientKey {
	t.Helper()
	_, sk, err := ed25519.GenerateKey(rand.Reader)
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
	signer, err := ssh.NewSignerFromKey(sk)
	if err != nil {
		t.Fatal(err)
	}
	return clientKey{file: file, signer: signer}
}

type world struct {
	svc     *githost.Service
	bus     *events.Bus
	srv     *githostssh.Server
	addr    *net.TCPAddr
	hostKey ssh.Signer
	dir     string
	person  clientKey
	machine clientKey
	mcp     clientKey
	nobody  clientKey
	mu      sync.Mutex
	got     []githost.RefsUpdated
}

func newWorld(t *testing.T) *world {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	bus := events.New(ob, nil)
	proj := githost.Project{ID: "proj-1", SID: "p7qk3m", Name: "Factory"}
	repos := fakeRepos{repos: []githost.CoreRepo{{ID: "repo-1", SID: "r8x2k1", Name: "api", DefaultBranch: "main", Hosted: true,
		Projects: []githost.Project{proj}}}}
	svc, err := githost.New(githost.Deps{Store: githostsql.New(db.DB(), ob), Repos: repos, Events: bus, Dir: filepath.Join(t.TempDir(), "git")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, "repo-1", "proj-1", "main"); err != nil {
		t.Fatal(err)
	}
	w := &world{svc: svc, bus: bus, dir: t.TempDir()}
	events.On(bus, "test.refs", func(_ context.Context, _ events.Meta, ev githost.RefsUpdated) error {
		w.mu.Lock()
		w.got = append(w.got, ev)
		w.mu.Unlock()
		return nil
	})
	w.person, w.machine = newClientKey(t, w.dir, "person"), newClientKey(t, w.dir, "machine")
	w.mcp, w.nobody = newClientKey(t, w.dir, "mcp"), newClientKey(t, w.dir, "nobody")
	auth := keys{
		ssh.FingerprintSHA256(w.person.signer.PublicKey()):  {Kind: hubapi.PrincipalPerson, Name: "ssh key laptop"},
		ssh.FingerprintSHA256(w.machine.signer.PublicKey()): {Kind: hubapi.PrincipalMachine, Name: "builder", MachineID: "m-1"},
		ssh.FingerprintSHA256(w.mcp.signer.PublicKey()):     {Kind: hubapi.PrincipalMCP, Name: "orchestrator"},
	}
	w.hostKey, err = githostssh.LoadOrCreateHostKey(filepath.Join(t.TempDir(), githostssh.HostKeyFileName))
	if err != nil {
		t.Fatal(err)
	}
	w.srv = githostssh.New(svc, auth, w.hostKey, githostssh.Options{HandshakeTimeout: 5 * time.Second})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w.addr = ln.Addr().(*net.TCPAddr)
	done := make(chan error, 1)
	go func() { done <- w.srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = w.srv.Close()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return w
}

func (w *world) events(t *testing.T) []githost.RefsUpdated {
	t.Helper()
	if err := w.bus.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.got)
}

// url is the repo's SSH URL.
func (w *world) url(path string) string {
	return fmt.Sprintf("ssh://git@127.0.0.1:%d/%s", w.addr.Port, path)
}

// sshClient finds an OpenSSH client git can run, or skips.
func sshClient(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh client")
	}
}

// git runs git in dir with key as the only SSH identity and the server's host key as the
// only known host.
func (w *world) git(t *testing.T, key clientKey, dir string, args ...string) (string, error) {
	t.Helper()
	known := filepath.Join(w.dir, "known_hosts")
	line := fmt.Sprintf("[127.0.0.1]:%d %s\n", w.addr.Port, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(w.hostKey.PublicKey()))))
	if err := os.WriteFile(known, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	// The known hosts file is quoted inside the option: ssh splits its value on spaces.
	sshCmd := fmt.Sprintf("ssh -F none -i '%s' -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o 'UserKnownHostsFile=\"%s\"'",
		filepath.ToSlash(key.file), filepath.ToSlash(known))
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+sshCmd, "GIT_TERMINAL_PROMPT=0", "GIT_SSH_VARIANT=ssh")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

func (w *world) mustGit(t *testing.T, key clientKey, dir string, args ...string) string {
	t.Helper()
	out, err := w.git(t, key, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func commit(t *testing.T, w *world, dir, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.mustGit(t, w.person, dir, "add", name)
	w.mustGit(t, w.person, dir, "commit", "-q", "-m", "add "+name)
	return w.mustGit(t, w.person, dir, "rev-parse", "HEAD")
}

// A person clones over ssh:// with their key and pushes (the push is one RefsUpdated, by
// that person); a machine clones with its fleet key; protocol v2 passes through
// GIT_PROTOCOL; a key nobody added is refused, and an MCP principal may not push.
func TestGitOverSSH(t *testing.T) {
	w := newWorld(t)
	sshClient(t)
	work := filepath.Join(t.TempDir(), "work")
	w.mustGit(t, w.person, t.TempDir(), "clone", "-q", w.url("Factory/api.git"), work)
	first := commit(t, w, work, "README.md")
	w.mustGit(t, w.person, work, "push", "-q", "origin", "main")
	evs := w.events(t)
	if len(evs) != 1 || evs[0].Pusher != "ssh key laptop" || evs[0].PusherKind != hubapi.PrincipalPerson ||
		!slices.Equal(evs[0].Changes, []githost.RefChange{{Ref: "refs/heads/main", New: first}}) {
		t.Fatalf("push over ssh: %+v", evs)
	}

	clone := filepath.Join(t.TempDir(), "clone")
	w.mustGit(t, w.machine, t.TempDir(), "-c", "protocol.version=2", "clone", "-q", w.url("Factory/api"), clone)
	if head := w.mustGit(t, w.machine, clone, "rev-parse", "HEAD"); head != first {
		t.Fatalf("the machine's clone is at %s, want %s", head, first)
	}

	if out, err := w.git(t, w.nobody, t.TempDir(), "clone", "-q", w.url("Factory/api.git"), "x"); err == nil ||
		!strings.Contains(out, "Permission denied") {
		t.Fatalf("an unknown key cloned: %v %s", err, out)
	}

	mcpClone := filepath.Join(t.TempDir(), "mcp")
	w.mustGit(t, w.mcp, t.TempDir(), "clone", "-q", w.url("Factory/api.git"), mcpClone)
	commit(t, w, mcpClone, "evil.txt")
	if out, err := w.git(t, w.mcp, mcpClone, "push", "-q", "origin", "main"); err == nil || !strings.Contains(out, "not push") {
		t.Fatalf("an MCP principal pushed: %v %s", err, out)
	}
	if evs := w.events(t); len(evs) != 1 {
		t.Fatalf("the refused push changed refs: %+v", evs)
	}
}

// exec runs command over x/crypto's client as key and returns its stderr and exit status.
func (w *world) exec(t *testing.T, key clientKey, command string) (string, int) {
	t.Helper()
	client, err := ssh.Dial("tcp", w.addr.String(), &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{ssh.PublicKeys(key.signer)},
		HostKeyCallback: ssh.FixedHostKey(w.hostKey.PublicKey()), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	sess.Stdin = strings.NewReader("0000") // a client that wants nothing
	err = sess.Run(command)
	var ee *ssh.ExitError
	switch {
	case err == nil:
		return stderr.String(), 0
	case errors.As(err, &ee):
		return stderr.String(), ee.ExitStatus()
	}
	t.Fatalf("%s: %v", command, err)
	return "", 0
}

// Only git-upload-pack and git-receive-pack of <project>/<repo> run: traversal, a third
// segment, archive, a shell, a pty and port forwarding are refused, and an unknown key
// never gets a session.
func TestSSHRefusals(t *testing.T) {
	w := newWorld(t)
	for _, cmd := range []string{
		"git-upload-pack '../../etc/passwd'", "git-upload-pack '/Factory/../api.git'", "git-upload-pack 'Factory/api.git/..'",
		"git-receive-pack 'a/b/c'", "git-upload-pack '/etc'", "git-upload-pack 'Factory/..'", `git-upload-pack 'Factory\api.git'`,
		"git-upload-pack Factory/api.git;id", "git-upload-archive 'Factory/api.git'", "ls -la", "git-upload-pack",
	} {
		msg, status := w.exec(t, w.person, cmd)
		if status != 128 || !strings.HasPrefix(msg, "fatal: ") {
			t.Errorf("%s: status %d %q", cmd, status, msg)
		}
	}
	if msg, status := w.exec(t, w.person, "git-upload-pack 'Factory/nope.git'"); status != 128 || !strings.Contains(msg, "no hosted repo") {
		t.Errorf("a missing repo: %d %q", status, msg)
	}
	// The real thing answers with the refs advertisement and exits 0 once the client
	// says it wants nothing (EOF on its input).
	if msg, status := w.exec(t, w.person, "git-upload-pack 'Factory/api.git'"); status != 0 {
		t.Errorf("upload-pack: %d %q", status, msg)
	}

	client, err := ssh.Dial("tcp", w.addr.String(), &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{ssh.PublicKeys(w.person.signer)},
		HostKeyCallback: ssh.FixedHostKey(w.hostKey.PublicKey()), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err == nil {
		t.Error("a pty was granted")
	}
	var out bytes.Buffer
	sess.Stderr = &out
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	if err := sess.Wait(); err == nil || !strings.Contains(out.String(), "no shell") {
		t.Errorf("shell: %v %q", err, out.String())
	}
	if _, err := client.Dial("tcp", "127.0.0.1:22"); err == nil {
		t.Error("port forwarding was granted")
	}

	if _, err := ssh.Dial("tcp", w.addr.String(), &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{ssh.PublicKeys(w.nobody.signer)},
		HostKeyCallback: ssh.FixedHostKey(w.hostKey.PublicKey()), Timeout: 5 * time.Second}); err == nil {
		t.Error("an unknown key signed in")
	}
}

func TestParseCommand(t *testing.T) {
	for cmd, want := range map[string][3]string{
		"git-upload-pack 'Factory/api.git'":     {"git-upload-pack", "Factory", "api.git"},
		"git-receive-pack '/Factory/api.git'":   {"git-receive-pack", "Factory", "api.git"},
		"git-upload-pack '/My Project/api.git'": {"git-upload-pack", "My Project", "api.git"},
		`git-upload-pack 'it'\''s/api'`:         {"git-upload-pack", "it's", "api"},
		"git-upload-pack Factory/api.git":       {"git-upload-pack", "Factory", "api.git"},
	} {
		svc, p, r, err := githostssh.ParseCommand(cmd)
		if err != nil || string(svc) != want[0] || p != want[1] || r != want[2] {
			t.Errorf("%s: %s %q %q %v", cmd, svc, p, r, err)
		}
	}
	for _, cmd := range []string{"git-upload-pack 'a", "git-upload-pack 'a'b'", "git-upload-pack '~x/y'", "git-upload-pack '-x/y'",
		"git upload-pack 'a/b'", "git-upload-pack 'a/b' 'c/d'", "git-upload-pack 'a/\x01'"} {
		if _, _, _, err := githostssh.ParseCommand(cmd); err == nil {
			t.Errorf("%q parsed", cmd)
		}
	}
}

// The host key is made once and kept (0600 where the OS has modes).
func TestHostKeyIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), githostssh.HostKeyFileName)
	a, err := githostssh.LoadOrCreateHostKey(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := githostssh.LoadOrCreateHostKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.PublicKey().Marshal(), b.PublicKey().Marshal()) || a.PublicKey().Type() != ssh.KeyAlgoED25519 {
		t.Fatal("the host key changed")
	}
	info := githostssh.Info(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2222}, a)
	if info.Port != 2222 || !strings.HasPrefix(info.Fingerprint, "SHA256:") || !strings.HasPrefix(info.HostKey, "ssh-ed25519 ") {
		t.Fatalf("info %+v", info)
	}
}
