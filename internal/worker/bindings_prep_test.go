package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/checkout"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// prepRepo is a user's checkout of a repo whose main carries a .syre/checkout.toml.
func prepRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	initTestRepo(t, dir, "main")
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "-m", "checkout prep")
}

// A new checkout is prepared before anything runs in it: .env links to the user's
// checkout's copy, the prepare script runs with the checkout's facts, and the record
// comes back with the checkout. A reused checkout is not prepared again.
func TestProvisionBindingsPreparesNewCheckouts(t *testing.T) {
	if runtime.GOOS == "windows" {
		if _, ok := drivers.DetectGitBash(); !ok {
			t.Skip("no Git Bash to run a shell prepare script")
		}
	}
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(root, "src", "demo")
	prepRepo(t, user, map[string]string{
		".gitignore":          ".env\n.prepared\n",
		checkout.Path:         "prepare = \"prep.sh\"\nlinked = [\".env\"]\n",
		"prep.sh":             "#!/bin/sh\nprintf '%s|%s' \"$SYRE_ISSUE\" \"$SYRE_BRANCH\" > .prepared\necho \"prepared $(basename \"$SYRE_REPO_ROOT\")\"\n",
		"config/settings.txt": "x\n",
	})
	if err := os.WriteFile(filepath.Join(user, ".env"), []byte("KEY=user\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bindings := []protocol.TaskRepoBinding{{RepoName: "demo", CheckoutPath: user, BaseBranch: "main"}}
	prov, err := provisionBindings(ctx, []string{root}, root, "i7", "i7", bindings, true, repoCloner{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wt := prov.checkouts[0]
	if wt.Path != gitutil.CheckoutPath(root, "i7", "demo") || wt.Prep == nil || wt.Prep.Base != wt.BaseSHA {
		t.Fatalf("checkout %+v", wt)
	}
	if p := wt.Prep.Prepare; p == nil || p.Exit != 0 || !strings.Contains(p.Output, "prepared demo") {
		t.Fatalf("prepare %+v", p)
	}
	if b, _ := os.ReadFile(filepath.Join(wt.Path, ".prepared")); string(b) != "i7|syre/i7" {
		t.Fatalf(".prepared %q", b)
	}
	if l := wt.Prep.Linked; len(l) != 1 || l[0].Source != filepath.Join(user, ".env") {
		t.Fatalf("linked %+v", l)
	}
	if b, _ := os.ReadFile(filepath.Join(wt.Path, ".env")); string(b) != "KEY=user\n" {
		t.Fatalf(".env %q", b)
	}

	// Reopened: the checkout is reused as it is, not prepared again.
	_ = os.Remove(filepath.Join(wt.Path, ".prepared"))
	again, err := provisionBindings(ctx, []string{root}, root, "i7", "i7", bindings, true, repoCloner{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.checkouts[0].Prep != nil || len(again.created) != 0 {
		t.Fatalf("reused %+v", again.checkouts[0])
	}
	if _, err := os.Stat(filepath.Join(wt.Path, ".prepared")); !os.IsNotExist(err) {
		t.Fatal("the reused checkout was prepared again")
	}
}

// A failed prep fails the provisioning with a *checkout.Error and leaves no checkout.
func TestProvisionBindingsFailedPrepLeavesNoCheckout(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(root, "src", "demo")
	prepRepo(t, user, map[string]string{checkout.Path: "linked = [\"file.txt\"]\n"}) // tracked: refused
	_, err = provisionBindings(ctx, []string{root}, root, "i8", "i8",
		[]protocol.TaskRepoBinding{{RepoName: "demo", CheckoutPath: user, BaseBranch: "main"}}, false, repoCloner{}, nil)
	var pe *checkout.Error
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), "git tracks it") {
		t.Fatalf("provisionBindings = %v", err)
	}
	if _, err := os.Stat(gitutil.CheckoutWorkdir(root, "i8")); !os.IsNotExist(err) {
		t.Fatalf("a checkout is left: %v", err)
	}
}
