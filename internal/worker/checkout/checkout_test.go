package checkout

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// A #! script runs through the interpreter its first line names, never exec'd from the
// temp dir (which may be noexec); the line's one argument is kept whole.
func TestInterpreterRunsTheShebangsInterpreter(t *testing.T) {
	for body, want := range map[string][]string{
		"#!/usr/bin/env python3\nprint(1)\n": {"/usr/bin/env", "python3"},
		"#!/bin/bash -eu\r\necho\n":          {"/bin/bash", "-eu"},
		"#! /bin/sh\n":                       {"/bin/sh"},
		"#!/usr/bin/env\t-S node --x\n":      {"/usr/bin/env", "-S node --x"},
		"echo plain\n":                       nil,
	} {
		if got := shebang([]byte(body)); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("shebang(%q) = %q, want %q", body, got, want)
		}
	}
	if runtime.GOOS == "windows" {
		return // Windows runs shell scripts with Git Bash
	}
	if got, err := interpreter("f", []byte("#!/bin/bash -eu\n")); err != nil || strings.Join(got, "|") != "/bin/bash|-eu|f" {
		t.Errorf("interpreter = %q %v, want the shebang's interpreter, then the file", got, err)
	}
}

func TestParse(t *testing.T) {
	s, err := Parse([]byte("prepare = \"./.syre/prepare.sh\"\nlinked = [\".env\", \"config\\\\local.toml\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Prepare != ".syre/prepare.sh" || len(s.Linked) != 2 || s.Linked[0] != ".env" || s.Linked[1] != "config/local.toml" {
		t.Fatalf("Parse = %+v", s)
	}
	if s, err := Parse(nil); err != nil || s.Prepare != "" || len(s.Linked) != 0 {
		t.Fatalf("an empty file = %+v, %v", s, err)
	}
	for _, c := range []struct{ text, want string }{
		{`prepare = "x.sh"` + "\nsetup = \"y\"\n", "unknown key setup"},
		{"[env]\nA = \"1\"\n", "unknown key env"},
		{`prepare = "npm ci && make"`, "not a command line"},
		{`prepare = "/etc/prepare.sh"`, "is absolute"},
		{`prepare = "C:\\prepare.ps1"`, "is absolute"},
		{`prepare = "../x.sh"`, "goes up"},
		{`linked = [".git/config"]`, "inside .git"},
		{`linked = ["a/../../b"]`, "goes up"},
		{`linked = ["."]`, "the repo itself"},
		{`linked = ["*.env"]`, "not a pattern"},
		{`linked = [".env", "./.env"]`, "listed twice"},
		{`linked = [""]`, "empty path"},
		{`prepare = 3`, "line 1"},
	} {
		if _, err := Parse([]byte(c.text)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Parse(%q) = %v, want %q", c.text, err, c.want)
		}
	}
	if _, err := Parse([]byte(strings.Repeat("#", MaxSize+1))); err == nil {
		t.Error("a file over MaxSize parsed")
	}
}

// fixture is a user's checkout of a repo with a .syre/checkout.toml, and a work root.
type fixture struct {
	user, root string
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T, files map[string]string) fixture {
	t.Helper()
	base := t.TempDir()
	f := fixture{user: filepath.Join(base, "app"), root: filepath.Join(base, "work")}
	if err := os.MkdirAll(f.user, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, f.user, "init", "-q", "-b", "main")
	write(t, filepath.Join(f.user, ".gitignore"), ".env\nconfig/local.toml\n.prepared\nshared/\n")
	write(t, filepath.Join(f.user, "README.md"), "app\n")
	for name, body := range files {
		write(t, filepath.Join(f.user, filepath.FromSlash(name)), body)
	}
	git(t, f.user, "add", "-A")
	git(t, f.user, "commit", "-q", "-m", "init")
	return f
}

// checkout makes the issue's checkout of the user's repo and its prep options.
func (f fixture) checkout(t *testing.T, sid string) Options {
	t.Helper()
	co, err := gitutil.CreateCheckout(context.Background(), gitutil.CheckoutSpec{Source: f.user, Path: gitutil.CheckoutPath(f.root, sid, "app"), BaseBranch: "main", Branch: "syre/" + sid})
	if err != nil {
		t.Fatal(err)
	}
	return Options{Checkout: co.Path, Base: co.BaseSHA, Repo: "app", Source: f.user, UserCheckout: f.user,
		LinkedDir: gitutil.LinkedSourceDir(f.root, "app"), Branch: co.Branch, Issue: sid, ScriptDir: t.TempDir()}
}

const prepareScript = `#!/bin/sh
echo "prepared $SYRE_BRANCH for $SYRE_ISSUE in $(basename "$SYRE_CHECKOUT") from $(basename "$SYRE_REPO_ROOT")"
printf '%s' "$SYRE_ISSUE" > .prepared
echo "token=supersecretvalue1"
`

func needShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if _, ok := drivers.DetectGitBash(); !ok {
			t.Skip("no Git Bash to run a shell prepare script")
		}
	}
}

func TestPrepareLinksThenRunsTheBaseCommitsScript(t *testing.T) {
	needShell(t)
	ctx := context.Background()
	f := newFixture(t, map[string]string{
		Path:                "prepare = \".syre/prepare.sh\"\nlinked = [\".env\", \"config/local.toml\"]\n",
		".syre/prepare.sh":  prepareScript,
		"config/default.ts": "x\n",
	})
	write(t, filepath.Join(f.user, ".env"), "API=1\n")
	o := f.checkout(t, "i1")

	// The working tree's file and script are not what runs: an agent (or anyone) editing
	// them changes nothing.
	write(t, filepath.Join(o.Checkout, filepath.FromSlash(Path)), "prepare = \"evil.sh\"\nlinked = [\"README.md\"]\n")
	write(t, filepath.Join(o.Checkout, ".syre", "prepare.sh"), "#!/bin/sh\necho tampered > .prepared\nexit 0\n")
	write(t, filepath.Join(o.Checkout, "evil.sh"), "#!/bin/sh\necho evil > .prepared\n")

	prep, err := Prepare(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if prep == nil || prep.Base != o.Base || prep.Prepare == nil || prep.Prepare.Exit != 0 || prep.Prepare.Script != ".syre/prepare.sh" {
		t.Fatalf("prep = %+v", prep)
	}
	if !strings.Contains(prep.Prepare.Output, "prepared syre/i1 for i1 in app from app") {
		t.Fatalf("output = %q", prep.Prepare.Output)
	}
	if strings.Contains(prep.Prepare.Output, "supersecretvalue1") {
		t.Fatalf("output not redacted: %q", prep.Prepare.Output)
	}
	if b, _ := os.ReadFile(filepath.Join(o.Checkout, ".prepared")); string(b) != "i1" {
		t.Fatalf(".prepared = %q: the working tree's script ran", b)
	}
	// .env links to the user's copy; config/local.toml (the user has none) to the
	// shared one under .syre/linked, made empty.
	if len(prep.Linked) != 2 || prep.Linked[0].Path != ".env" || prep.Linked[0].Source != filepath.Join(f.user, ".env") ||
		prep.Linked[1].Source != filepath.Join(o.LinkedDir, "config", "local.toml") {
		t.Fatalf("linked = %+v", prep.Linked)
	}
	if b, _ := os.ReadFile(filepath.Join(o.Checkout, ".env")); string(b) != "API=1\n" {
		t.Fatalf(".env in the checkout = %q", b)
	}
	if err := os.WriteFile(filepath.Join(o.Checkout, "config", "local.toml"), []byte("port = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(prep.Linked[1].Source); string(b) != "port = 1\n" {
		t.Fatalf("a write in the checkout did not reach the shared file: %q", b)
	}
	// A second checkout of the repo shares it.
	o2 := f.checkout(t, "i2")
	write(t, filepath.Join(o2.Checkout, filepath.FromSlash(Path)), "linked = []\n") // tampering again: ignored
	if _, err := Prepare(ctx, o2); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(o2.Checkout, "config", "local.toml")); string(b) != "port = 1\n" {
		t.Fatalf("the second checkout's config/local.toml = %q", b)
	}
	// The links are ignored: the checkout is clean but for the tampering above.
	if st := git(t, o.Checkout, "status", "--porcelain", "--untracked-files=all"); strings.Contains(st, ".env") || strings.Contains(st, "local.toml") {
		t.Fatalf("status shows linked files:\n%s", st)
	}
}

func TestPrepareWithoutTheFileDoesNothing(t *testing.T) {
	f := newFixture(t, nil)
	o := f.checkout(t, "i1")
	write(t, filepath.Join(o.Checkout, filepath.FromSlash(Path)), "prepare = \"x.sh\"\n") // not in the commit
	prep, err := Prepare(context.Background(), o)
	if err != nil || prep != nil {
		t.Fatalf("Prepare = %+v, %v", prep, err)
	}
}

func TestPrepareRefusesLinkedFilesGitWouldCommit(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ linked, want string }{
		{"README.md", "git tracks it"},
		{"notes.txt", "does not ignore it"},
		{"config", "git tracks it"}, // a directory with tracked files
	} {
		f := newFixture(t, map[string]string{Path: "linked = [\"" + c.linked + "\"]\n", "config/default.ts": "x\n"})
		o := f.checkout(t, "i1")
		_, err := Prepare(ctx, o)
		var pe *Error
		if !errors.As(err, &pe) || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("linked %s: %v, want %q", c.linked, err, c.want)
		}
		if d := pe.Digest(protocol.RunDigest{IssueSID: "i1"}); d.Failure == nil || d.Failure.Category != protocol.ErrKindPrepare || d.Status != protocol.DigestStatusFailed || d.IssueSID != "i1" {
			t.Fatalf("digest = %+v", d)
		}
	}
	// A bad file fails as well.
	f := newFixture(t, map[string]string{Path: "linked = [\"../x\"]\n"})
	if _, err := Prepare(ctx, f.checkout(t, "i1")); err == nil || !strings.Contains(err.Error(), "goes up") {
		t.Fatalf("a bad file: %v", err)
	}
}

func TestPrepareScriptFailureAndTimeout(t *testing.T) {
	needShell(t)
	ctx := context.Background()
	f := newFixture(t, map[string]string{
		Path:           "prepare = \"fail.sh\"\n",
		"fail.sh":      "#!/bin/sh\necho installing\necho 'npm ERR! missing token=abcdefghijklmnop' >&2\nexit 3\n",
		"slow/hang.sh": "#!/bin/sh\necho started\nsleep 30\n",
	})
	_, err := Prepare(ctx, f.checkout(t, "i1"))
	var pe *Error
	if !errors.As(err, &pe) || pe.Prep.Prepare == nil || pe.Prep.Prepare.Exit != 3 || !strings.Contains(err.Error(), "exited 3") {
		t.Fatalf("Prepare = %v (%+v)", err, pe)
	}
	d := pe.Digest(protocol.RunDigest{})
	if d.Failure == nil || len(d.Failure.Tail) == 0 || !strings.Contains(strings.Join(d.Failure.Tail, "\n"), "npm ERR!") || strings.Contains(strings.Join(d.Failure.Tail, "\n"), "abcdefghijklmnop") {
		t.Fatalf("digest = %+v", d.Failure)
	}

	prev := prepareTimeout
	prepareTimeout = 2 * time.Second
	t.Cleanup(func() { prepareTimeout = prev })
	g := newFixture(t, map[string]string{Path: "prepare = \"slow/hang.sh\"\n", "slow/hang.sh": "#!/bin/sh\necho started\nsleep 30\n"})
	started := time.Now()
	_, err = Prepare(ctx, g.checkout(t, "i2"))
	if !errors.As(err, &pe) || pe.Prep.Prepare == nil || !pe.Prep.Prepare.TimedOut || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("Prepare = %v", err)
	}
	if took := time.Since(started); took > 20*time.Second {
		t.Fatalf("the timeout took %s", took)
	}
}

// A linked file is a symlink, or on Windows without symlinks a hard link; never a copy.
func TestLinkOnThisHost(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.env")
	write(t, src, "A=1\n")
	dst := filepath.Join(dir, "dst.env")
	kind, err := link(src, dst)
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Fatalf("neither link worked on this host: %v", err)
		}
		t.Fatal(err)
	}
	t.Logf("this host links with a %s", kind)
	assertLinked(t, src, dst, kind)

	// Without symlinks: a hard link on Windows; an error elsewhere.
	prev := symlink
	symlink = func(string, string) error { return errors.New("symlinks not allowed") }
	t.Cleanup(func() { symlink = prev })
	dst2 := filepath.Join(dir, "dst2.env")
	kind, err = link(src, dst2)
	if runtime.GOOS != "windows" {
		if err == nil {
			t.Fatal("linked without symlinks")
		}
		return
	}
	if err != nil || kind != protocol.LinkHardlink {
		t.Fatalf("link without symlinks = %s, %v", kind, err)
	}
	assertLinked(t, src, dst2, kind)
	// A directory cannot be hard linked: a clear error, no copy.
	srcDir := filepath.Join(dir, "shared")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := link(srcDir, filepath.Join(dir, "dst-dir")); err == nil || !strings.Contains(err.Error(), "Developer Mode") {
		t.Fatalf("a directory without symlinks: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "dst-dir")); !os.IsNotExist(err) {
		t.Fatal("something was made for the directory")
	}
}

func assertLinked(t *testing.T, src, dst string, kind protocol.LinkKind) {
	t.Helper()
	fi, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	switch kind {
	case protocol.LinkSymlink:
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is not a symlink", dst)
		}
	case protocol.LinkHardlink:
		sfi, err := os.Stat(src)
		if err != nil || !os.SameFile(sfi, fi) {
			t.Fatalf("%s is not a hard link of %s", dst, src)
		}
	}
	if err := os.WriteFile(dst, []byte("B=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(src); string(b) != "B=2\n" {
		t.Fatalf("a write to the link did not reach the source: %q", b)
	}
	if err := os.WriteFile(src, []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
