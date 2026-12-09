package gitutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil/gittest"
)

// A clone of a hosted repo has the credential helper it was given as its only one; a
// clone already there gets the new remote (a new hub address) and the helper.
func TestCloneRepoWithHelper(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src, "init", "-q", "-b", "main")
	gittest.Run(t, src, "commit", "-q", "--allow-empty", "-m", "first")
	other := filepath.Join(t.TempDir(), "moved")
	gittest.Run(t, filepath.Dir(other), "clone", "-q", "--bare", src, other)

	dir := filepath.Join(t.TempDir(), "clones", "api")
	const helper = "!echo helper"
	if err := CloneRepoWith(ctx, src, dir, CloneOptions{CredentialHelper: helper}); err != nil {
		t.Fatal(err)
	}
	helpers := func() []string {
		out, err := gittest.Command(t, dir, "config", "--local", "--get-all", "credential.helper").Output()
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
	if got := gittest.Run(t, dir, "remote", "get-url", "origin"); got != other {
		t.Fatalf("origin %s", got)
	}
	if got := helpers(); !slices.Equal(got, []string{"", helper}) {
		t.Fatalf("helpers after a second clone %q", got)
	}
}
