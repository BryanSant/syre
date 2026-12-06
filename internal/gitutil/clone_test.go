package gitutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A clone of a hosted repo has the credential helper it was given as its only one; a
// clone already there gets the new remote (a new hub address) and the helper.
func TestCloneRepoWithHelper(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src")
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	run(src, "init", "-q", "-b", "main")
	run(src, "commit", "-q", "--allow-empty", "-m", "first")
	other := filepath.Join(t.TempDir(), "moved")
	run(filepath.Dir(other), "clone", "-q", "--bare", src, other)

	dir := filepath.Join(t.TempDir(), "clones", "api")
	const helper = "!echo helper"
	if err := CloneRepoWith(ctx, src, dir, CloneOptions{CredentialHelper: helper}); err != nil {
		t.Fatal(err)
	}
	helpers := func() []string {
		out, err := exec.Command("git", "-C", dir, "config", "--local", "--get-all", "credential.helper").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	}
	if got := helpers(); !slices.Equal(got, []string{"", helper}) {
		t.Fatalf("helpers %q", got)
	}
	// Again, from elsewhere (the hub moved): the origin follows, the helper stays one.
	if err := CloneRepoWith(ctx, other, dir, CloneOptions{CredentialHelper: helper}); err != nil {
		t.Fatal(err)
	}
	if got := run(dir, "remote", "get-url", "origin"); got != other {
		t.Fatalf("origin %s", got)
	}
	if got := helpers(); !slices.Equal(got, []string{"", helper}) {
		t.Fatalf("helpers after a second clone %q", got)
	}
}
