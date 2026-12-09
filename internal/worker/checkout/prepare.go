package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/redact"
	"github.com/BryanSant/syre/internal/worker/shellenv"
)

// PrepareTimeout bounds the prepare script; its process group is killed when it runs
// over.
const PrepareTimeout = 30 * time.Second

// killGrace is how long a script stopped by its timeout has to exit before it is killed
// hard.
const killGrace = 2 * time.Second

// digestTailLines is how many of the script's last output lines a failure's digest keeps.
const digestTailLines = 20

// prepareTimeout is PrepareTimeout; tests shorten it.
var prepareTimeout = PrepareTimeout

// Options say which checkout to prepare and where its linked files come from.
type Options struct {
	// Checkout is the new checkout; Base its base commit (the file and the script are
	// read from it).
	Checkout string
	Base     string
	// Repo names the repo (its folder under <workdir root>/.syre/linked).
	Repo string
	// Source is the repository the checkout was cloned from (SYRE_REPO_ROOT).
	Source string
	// UserCheckout is the machine's own checkout of the repo, whose copies of the linked
	// files are linked when it has them ("" when the machine has none: the source is
	// Syre's clone).
	UserCheckout string
	// LinkedDir is <workdir root>/.syre/linked/<repo id>: the linked files' home when the
	// machine's checkout lacks them.
	LinkedDir string
	// Branch and Issue are the checkout's branch and issue sid ("" for a task without
	// an issue), for the script (SYRE_BRANCH, SYRE_ISSUE).
	Branch, Issue string
	// ScriptDir is where the script is written while it runs (default: the OS temp dir).
	ScriptDir string
}

// Error is a failed prep: what was done before it failed, and why.
type Error struct {
	Repo string
	Prep protocol.CheckoutPrep
	Err  error
}

func (e *Error) Error() string {
	return fmt.Sprintf("preparing the checkout of %s (%s at %s) failed: %v", e.Repo, Path, shortSHA(e.Prep.Base), e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Digest is the failed run's digest (the agent never started): the error, and the
// prepare script's last output lines when it ran.
func (e *Error) Digest(base protocol.RunDigest) protocol.RunDigest {
	d := base
	d.Status = protocol.DigestStatusFailed
	d.Summary = e.Error()
	d.Failure = &protocol.DigestFailure{Category: protocol.ErrKindPrepare}
	if p := e.Prep.Prepare; p != nil {
		d.Failure.Tail = tailLines(p.Output, digestTailLines)
	}
	return d
}

// Prepare reads .syre/checkout.toml at o.Base and does what it says: the links, then the
// prepare script. It returns nil when the commit has no such file. A failure is an
// *Error; the checkout is left as it is (the caller removes it).
func Prepare(ctx context.Context, o Options) (*protocol.CheckoutPrep, error) {
	if strings.TrimSpace(o.Base) == "" {
		return nil, nil // a repository with no commits yet has no file
	}
	data, found, err := gitutil.ShowFile(ctx, o.Checkout, o.Base, Path)
	prep := protocol.CheckoutPrep{Base: o.Base}
	fail := func(err error) (*protocol.CheckoutPrep, error) {
		return nil, &Error{Repo: o.Repo, Prep: prep, Err: err}
	}
	if err != nil {
		return fail(err)
	}
	if !found {
		return nil, nil
	}
	spec, err := Parse(data)
	if err != nil {
		return fail(err)
	}
	linked, err := linkFiles(ctx, o, spec.Linked)
	prep.Linked = linked
	if err != nil {
		return fail(err)
	}
	if spec.Prepare != "" {
		run, err := runPrepare(ctx, o, spec.Prepare)
		prep.Prepare = run
		if err != nil {
			return fail(err)
		}
	}
	return &prep, nil
}

// runPrepare writes the script (from the base commit) to a private file and runs it in
// the checkout. A run that does not exit 0 is an error.
func runPrepare(ctx context.Context, o Options, script string) (*protocol.PrepareRun, error) {
	run := &protocol.PrepareRun{Script: script, Exit: -1}
	body, found, err := gitutil.ShowFile(ctx, o.Checkout, o.Base, script)
	switch {
	case err != nil:
		return run, err
	case !found:
		return run, fmt.Errorf("prepare names %s, which is not in the commit", script)
	case len(body) > MaxSize:
		return run, fmt.Errorf("prepare script %s is %d bytes; at most %d", script, len(body), MaxSize)
	}
	dir, err := os.MkdirTemp(o.ScriptDir, "syre-prepare-*")
	if err != nil {
		return run, err
	}
	defer func() { _ = os.RemoveAll(dir) }() // the script is in the commit; a leftover copy is harmless
	file := filepath.Join(dir, path.Base(script))
	if err := os.WriteFile(file, append(body, '\n'), 0o700); err != nil {
		return run, err
	}
	argv, err := interpreter(file, body)
	if err != nil {
		return run, err
	}
	rctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	cmd := executil.CommandContext(rctx, argv[0], argv[1:]...)
	cmd.Dir = o.Checkout
	cmd.Env = append(shellenv.Environ(),
		"SYRE_REPO_ROOT="+o.Source,
		"SYRE_CHECKOUT="+o.Checkout,
		"SYRE_BRANCH="+o.Branch,
		"SYRE_ISSUE="+o.Issue,
	)
	launch.SetGroup(cmd)
	cmd.Cancel = func() error {
		launch.KillGroup(cmd, false)
		return nil
	}
	cmd.WaitDelay = killGrace
	buf := launch.NewTailBuffer(protocol.PrepareOutputMax)
	cmd.Stdout, cmd.Stderr = buf, buf
	started := time.Now()
	runErr := cmd.Run()
	if rctx.Err() != nil {
		launch.KillGroup(cmd, true) // whatever the script left running
	}
	run.DurationMS = time.Since(started).Milliseconds()
	run.Output = redact.Secrets(buf.String())
	var exit *exec.ExitError
	switch {
	case errors.Is(rctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		run.TimedOut = true
		return run, fmt.Errorf("prepare script %s ran over its %s timeout", script, prepareTimeout)
	case ctx.Err() != nil:
		return run, context.Cause(ctx)
	case runErr == nil:
		run.Exit = 0
		return run, nil
	case errors.As(runErr, &exit):
		run.Exit = exit.ExitCode()
		return run, fmt.Errorf("prepare script %s exited %d", script, run.Exit)
	}
	return run, fmt.Errorf("prepare script %s could not run: %w", script, runErr)
}

// interpreter is the command that runs the script file: PowerShell for .ps1, cmd for
// .cmd and .bat on Windows, else on Linux and macOS the interpreter its #! line names
// (else /bin/sh), and Git Bash on Windows.
func interpreter(file string, body []byte) ([]string, error) {
	ext := strings.ToLower(filepath.Ext(file))
	if ext == ".ps1" {
		for _, ps := range []string{"pwsh", "powershell"} {
			if p, err := exec.LookPath(ps); err == nil {
				return []string{p, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", file}, nil
			}
		}
		return nil, errors.New("the prepare script is a PowerShell script, and this machine has no PowerShell")
	}
	if runtime.GOOS == "windows" {
		if ext == ".cmd" || ext == ".bat" {
			return []string{"cmd.exe", "/d", "/c", file}, nil
		}
		bash, ok := drivers.DetectGitBash()
		if !ok {
			return nil, errors.New("the prepare script is a shell script, and this machine has no Git Bash to run it (install Git for Windows, or name a .ps1 script)")
		}
		return []string{bash, file}, nil
	}
	if argv := shebang(body); argv != nil {
		return append(argv, file), nil
	}
	return []string{"/bin/sh", file}, nil
}

// shebang is the interpreter a "#!" line names, with its one optional argument (the
// rest of the line, as Linux passes it), or nil when body has no such line. Syre runs
// the interpreter itself rather than exec the file: the script is written to a temp dir,
// which may be mounted noexec.
func shebang(body []byte) []string {
	rest, ok := strings.CutPrefix(string(body), "#!")
	if !ok {
		return nil
	}
	line, _, _ := strings.Cut(rest, "\n")
	line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	interp, arg := line, ""
	if i := strings.IndexAny(line, " \t"); i >= 0 {
		interp, arg = line[:i], line[i+1:]
	}
	if interp == "" {
		return nil
	}
	if arg = strings.TrimSpace(arg); arg != "" {
		return []string{interp, arg}
	}
	return []string{interp}
}

func tailLines(s string, n int) []string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
