package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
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

// The deploy file a run reports is the one in the commit, not whatever the checkout has.
func TestCommitDeployFileIsReadFromTheCommit(t *testing.T) {
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	gittest.Run(t, dir, "config", "user.email", "t@example.com")
	gittest.Run(t, dir, "config", "user.name", "T")
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "no deploy file")
	without := gittest.Run(t, dir, "rev-parse", "HEAD")
	const file = "[service.api]\nkind = \"binary\"\nartifact = \"api\"\nrun = \"{bin}\"\n"
	if err := os.MkdirAll(filepath.Join(dir, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".syre", "deploy.toml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "deploy file")
	with := gittest.Run(t, dir, "rev-parse", "HEAD")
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
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, dir, "init", "-q")
	gittest.Run(t, dir, "config", "user.email", "t@example.com")
	gittest.Run(t, dir, "config", "user.name", "T")
	const file = "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \".syre/host/a.sh\"\n[[step]]\nname = \"b\"\ncheck = \"true\"\napply = \"missing.sh\"\n"
	write(".syre/host.toml", file)
	write(".syre/host/a.sh", "echo a\n")
	write("other.sh", "not named\n")
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "runbook")
	sha := gittest.Run(t, dir, "rev-parse", "HEAD")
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
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "tofu")
	_, scripts = commitRunbook(ctx, dir, gittest.Run(t, dir, "rev-parse", "HEAD"))
	if len(scripts) != 2 || scripts["infra/dns/main.tf"] == "" || strings.TrimSpace(scripts["infra/dns/modules/z/z.tf"]) != "# z" {
		t.Fatalf("tofu files = %v", scripts)
	}
	write(".syre/host.toml", "not toml [")
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "broken")
	host, scripts = commitRunbook(ctx, dir, gittest.Run(t, dir, "rev-parse", "HEAD"))
	if host != "not toml [" || scripts != nil {
		t.Fatalf("broken: %q %v", host, scripts)
	}
}
