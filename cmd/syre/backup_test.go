package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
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

	"github.com/BryanSant/syre/internal/backup"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/maintenance/probe"
	"github.com/BryanSant/syre/internal/secrets"
)

// startTestHub runs the hub of the Syre home $SYRE_CONFIG_DIR (its hub.toml) until the
// returned stop is called; it returns the hub's base URL.
func startTestHub(t *testing.T) (string, func()) {
	t.Helper()
	cfg, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	absServePaths(&cfg, func(string) {})
	if err := prepareServeConfig(&cfg, discardLogger()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	addrCh := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfg, discardLogger(), nil, func(a net.Addr) { addrCh <- a }) }()
	var addr net.Addr
	select {
	case addr = <-addrCh:
	case err := <-done:
		cancel()
		t.Fatalf("the hub did not start: %v", err)
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("the hub did not start")
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the hub stopped with %v", err)
		}
	}
	t.Cleanup(stop)
	return "http://" + addr.String(), stop
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper=", "-c", "user.name=P", "-c", "user.email=p@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out.String())
	}
	return strings.TrimSpace(out.String())
}

func postJSON(t *testing.T, url string, body any, out any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST %s: %d %s", url, resp.StatusCode, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}
}

// A backup taken while the hub runs restores into an empty Syre home: that hub starts,
// and its repos clone with the refs they had (branches and tags; an empty repo is still
// there); the keys and the blobs come back; a home that is not empty is refused.
func TestBackupRestoreRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv(secrets.KeyEnv, "") // the secret key in a file, as a real home keeps it
	homeA := t.TempDir()
	t.Setenv("SYRE_CONFIG_DIR", homeA)
	if err := os.WriteFile(filepath.Join(homeA, "hub.toml"), []byte("listen_addr = \"127.0.0.1:0\"\nno_auth = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base, stopA := startTestHub(t)

	var proj struct {
		SID string `json:"sid"`
	}
	postJSON(t, base+"/api/projects", map[string]any{"name": "Hosted"}, &proj)
	var api struct {
		CloneURL string `json:"clone_url"`
	}
	postJSON(t, base+"/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "api"}, &api)
	postJSON(t, base+"/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "empty"}, nil)
	work := filepath.Join(t.TempDir(), "work")
	gitIn(t, t.TempDir(), "clone", "-q", api.CloneURL, work)
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hosted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-q", "-m", "first")
	gitIn(t, work, "tag", "-a", "v1", "-m", "v1")
	gitIn(t, work, "checkout", "-q", "-b", "feature")
	gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "feature")
	gitIn(t, work, "push", "-q", "origin", "main", "feature", "v1")
	refsA := gitIn(t, work, "ls-remote", api.CloneURL)

	disk, err := blob.NewDisk(filepath.Join(homeA, "blobs"), 0)
	if err != nil {
		t.Fatal(err)
	}
	art := []byte("an artifact")
	if _, err := disk.Put(context.Background(), blob.DigestOf(art), int64(len(art)), bytes.NewReader(art)); err != nil {
		t.Fatal(err)
	}

	// The backup, while the hub runs.
	out := t.TempDir()
	cmd := newBackupCmd()
	cmd.SetArgs([]string{"--out", out, "--blobs"})
	var printed bytes.Buffer
	cmd.SetOut(&printed)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	archives, _ := filepath.Glob(filepath.Join(out, "syre-backup-*.tar.gz"))
	if len(archives) != 1 || !strings.Contains(printed.String(), "secret key") {
		t.Fatalf("archives %v, printed %s", archives, printed.String())
	}
	if fi, err := os.Stat(archives[0]); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("archive mode: %v %v", fi.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(out, ".syre-backup-*")); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	// A maintenance backup check reads the archive's name for its time.
	if m, err := probe.Archives(out); err != nil || m.Archives != 1 || m.Newest != filepath.Base(archives[0]) || time.Since(m.At) > time.Hour {
		t.Fatalf("the backup check reads %+v, %v", m, err)
	}
	stopA()
	secretA, err := os.ReadFile(filepath.Join(homeA, "syre-secret.key"))
	if err != nil {
		t.Fatal(err)
	}

	// Restore into an empty home, start that hub, clone.
	homeB := filepath.Join(t.TempDir(), "home")
	t.Setenv("SYRE_CONFIG_DIR", homeB)
	if err := restoreHub(context.Background(), homeB, archives[0]); err != nil {
		t.Fatal(err)
	}
	if err := restoreHub(context.Background(), homeB, archives[0]); !errors.Is(err, backup.ErrNotEmpty) {
		t.Fatalf("a second restore into the same home: %v", err)
	}
	if secretB, err := os.ReadFile(filepath.Join(homeB, "syre-secret.key")); err != nil || !bytes.Equal(secretA, secretB) {
		t.Fatalf("the secret key was not restored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(homeB, "blobs", "sha256", blob.DigestOf(art).Hex()[:2], blob.DigestOf(art).Hex())); err != nil {
		t.Fatalf("the blob was not restored: %v", err)
	}
	baseB, _ := startTestHub(t)
	cloneB := strings.Replace(api.CloneURL, base, baseB, 1)
	if refsB := gitIn(t, t.TempDir(), "ls-remote", cloneB); refsB != refsA {
		t.Fatalf("refs after the restore:\n%s\nbefore:\n%s", refsB, refsA)
	}
	gitIn(t, t.TempDir(), "clone", "-q", cloneB, "api")
	gitIn(t, t.TempDir(), "clone", "-q", strings.Replace(cloneB, "/api.git", "/empty.git", 1), "empty")

	// A corrupt archive is refused before anything is written.
	raw, _ := os.ReadFile(archives[0])
	bad := filepath.Join(t.TempDir(), "bad.tar.gz")
	if err := os.WriteFile(bad, raw[:len(raw)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreHub(context.Background(), filepath.Join(t.TempDir(), "other"), bad); err == nil {
		t.Fatal("a truncated archive restored")
	}
}
