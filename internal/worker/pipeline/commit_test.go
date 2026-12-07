package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/fleet"
)

func TestUnmetRequires(t *testing.T) {
	m := Machine{ID: "m-uuid", Name: "builder", HostGroup: "ci", OS: "linux", Arch: "amd64", RAMMB: 32 * 1024, Tools: map[string]string{"Go": "1.27", "make": ""}}
	for _, ok := range []fleet.Requires{
		{},
		{OS: "Linux", Arch: "amd64", MinRAMGB: 32, Tools: []string{"go", "make"}},
		{Machine: "builder"}, {Machine: "m-uuid"}, {Machine: "ci"},
	} {
		if why := Unmet(ok, m); why != "" {
			t.Errorf("Unmet(%+v) = %q", ok, why)
		}
	}
	why := Unmet(fleet.Requires{OS: "darwin", Arch: "arm64", GPU: true, MinRAMGB: 64, Tools: []string{"nvcc", "go"}, Machine: "big"}, m)
	for _, want := range []string{"machine big", "os darwin", "arch arm64", "a GPU", "64 GB of RAM", "tool nvcc"} {
		if !strings.Contains(why, want) {
			t.Errorf("Unmet lacks %q: %s", want, why)
		}
	}
	if strings.Contains(why, "tool go") {
		t.Errorf("a tool the machine has is named: %s", why)
	}
	if Unmet(fleet.Requires{OS: "macos"}, Machine{OS: "darwin"}) != "" {
		t.Error("macos is darwin")
	}
}

func TestTailKeepsTheEndOnALine(t *testing.T) {
	if got := Tail([]byte("short\n"), 100); got != "short\n" {
		t.Fatalf("short output: %q", got)
	}
	out := strings.Repeat("ünïcode line\n", 600)
	got := Tail([]byte(out), 4096)
	if len(got) > 4096 || !strings.HasPrefix(got, "ünïcode line\n") || !strings.HasSuffix(got, "ünïcode line\n") || !utf8.ValidString(got) {
		t.Fatalf("tail of %d bytes starts %q", len(got), got[:20])
	}
}

// The deploy file a run reports is the one in the commit, not whatever the checkout has.
func TestCommitDeployFileIsReadFromTheCommit(t *testing.T) {
	dir := t.TempDir()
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
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "no deploy file")
	without := git("rev-parse", "HEAD")
	const file = "[service.api]\nkind = \"binary\"\nartifact = \"api\"\nrun = \"{bin}\"\n"
	if err := os.MkdirAll(filepath.Join(dir, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".syre", "deploy.toml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "deploy file")
	with := git("rev-parse", "HEAD")
	// An uncommitted edit is not what the commit holds.
	if err := os.WriteFile(filepath.Join(dir, ".syre", "deploy.toml"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if got := commitDeployFile(ctx, dir, with); strings.TrimSpace(got) != strings.TrimSpace(file) {
		t.Fatalf("deploy file at %s: %q", with, got)
	}
	if got := commitDeployFile(ctx, dir, without); got != "" {
		t.Fatalf("deploy file at %s: %q", without, got)
	}
}

func TestCommitRunbookIsReadFromTheCommit(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "T")
	const file = "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \".syre/host/a.sh\"\n[[step]]\nname = \"b\"\ncheck = \"true\"\napply = \"missing.sh\"\n"
	write(".syre/host.toml", file)
	write(".syre/host/a.sh", "echo a\n")
	write("other.sh", "not named\n")
	git("add", "-A")
	git("commit", "-q", "-m", "runbook")
	sha := git("rev-parse", "HEAD")
	write(".syre/host/a.sh", "echo edited\n")
	ctx := context.Background()
	host, scripts := commitRunbook(ctx, dir, sha)
	if strings.TrimSpace(host) != strings.TrimSpace(file) {
		t.Fatalf("host file = %q", host)
	}
	if len(scripts) != 1 || strings.TrimSpace(scripts[".syre/host/a.sh"]) != "echo a" {
		t.Fatalf("scripts = %v", scripts)
	}
	// A tofu step's module: every file under its directory, from the commit.
	write(".syre/host.toml", "[[step]]\nname = \"dns\"\nkind = \"tofu\"\ndir = \"infra/dns\"\n")
	write("infra/dns/main.tf", "resource \"x\" \"y\" {}\n")
	write("infra/dns/modules/z/z.tf", "# z\n")
	write("infra/dnsx/other.tf", "# not the module\n")
	git("add", "-A")
	git("commit", "-q", "-m", "tofu")
	_, scripts = commitRunbook(ctx, dir, git("rev-parse", "HEAD"))
	if len(scripts) != 2 || scripts["infra/dns/main.tf"] == "" || strings.TrimSpace(scripts["infra/dns/modules/z/z.tf"]) != "# z" {
		t.Fatalf("tofu files = %v", scripts)
	}
	write(".syre/host.toml", "not toml [")
	git("add", "-A")
	git("commit", "-q", "-m", "broken")
	host, scripts = commitRunbook(ctx, dir, git("rev-parse", "HEAD"))
	if host != "not toml [" || scripts != nil {
		t.Fatalf("broken: %q %v", host, scripts)
	}
}
