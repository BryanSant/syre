package gitutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every git Syre runs gets no prompts and the C locale, and does not follow a GIT_DIR
// (or the like) inherited from whoever started Syre.
func TestEnvPinsPromptsAndLocale(t *testing.T) {
	t.Setenv("GIT_DIR", "/elsewhere/.git")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	env := Env("EXTRA=1")
	for _, kv := range []string{"GIT_DIR=/elsewhere/.git", "LC_ALL=de_DE.UTF-8", "GIT_TERMINAL_PROMPT=1"} {
		if slices.Contains(env, kv) {
			t.Fatalf("env kept %s", kv)
		}
	}
	for _, kv := range []string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "EXTRA=1"} {
		if !slices.Contains(env, kv) {
			t.Fatalf("env lacks %s", kv)
		}
	}
	if args := Command(context.Background(), "/r", "status").Args; !slices.Equal(args[1:], []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", "/r", "status"}) {
		t.Fatalf("args = %q", args)
	}
}

func TestRunFailureIsAnError(t *testing.T) {
	_, err := Run(context.Background(), t.TempDir(), "rev-parse", "--verify", "HEAD")
	var gerr *Error
	if !errors.As(err, &gerr) || gerr.Stderr == "" || !slices.Equal(gerr.Args, []string{"rev-parse", "--verify", "HEAD"}) {
		t.Fatalf("err = %#v", err)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("err %v does not unwrap to the exit status", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, "", "version"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled run: %v", err)
	}
}

// A remote that starts with "-" is a remote, not an option.
func TestCloneRepoTakesADashURLAsTheRemote(t *testing.T) {
	root := t.TempDir()
	src := initCheckpointTestRepo(t)
	if err := os.Rename(src, filepath.Join(root, "-src")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	dest := filepath.Join(root, "dest")
	if err := CloneRepo(context.Background(), "-src", dest); err != nil {
		t.Fatal(err)
	}
	if _, ok := IsGitRepo(context.Background(), dest); !ok {
		t.Fatal("no clone")
	}
}

// runGitAs supplies Syre's identity only for the half git lacks.
func TestRunGitAsFillsOnlyTheMissingIdentity(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := Run(ctx, dir, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, dir, "config", "user.name", "Ada"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitAs(ctx, dir, "commit", "-q", "--allow-empty", "-m", "first"); err != nil {
		t.Fatal(err)
	}
	if who, _ := Run(ctx, dir, "log", "-1", "--format=%an <%ae>"); who != "Ada <"+fallbackGitEmail+">" {
		t.Fatalf("author = %q", who)
	}
}

// A person's commit needs their identity: Syre does not invent one for it.
func TestCommitChangesNeedsAnIdentity(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := Run(ctx, dir, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := CommitChanges(ctx, dir, "add a", true)
	if err != nil || res.OK || !strings.Contains(res.Error, "git identity not configured") {
		t.Fatalf("commit without an identity: %+v %v", res, err)
	}
	if _, err := Run(ctx, dir, "rev-parse", "--verify", "HEAD"); err == nil {
		t.Fatal("a commit was made")
	}
}
