package gitutil

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
)

// quietGit keeps git from starting its own maintenance (gc, repack, prune) in the
// background after a command: a detached job rewriting objects/ while Syre clones
// or reads the same repository makes those fail at random. Syre's repositories are
// short-lived or kept by the hub (which runs gc itself), and nothing needs git to tidy
// them on its own.
var quietGit = []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}

// exactGit turns off the line-ending conversion a machine's git config can ask for
// (core.autocrlf, and core.safecrlf refusing or warning about it), for git that copies
// a working tree's bytes into objects or objects' bytes back into a working tree on
// Syre's behalf. Without attributes core.eol converts nothing once core.autocrlf is
// off. A repository's own .gitattributes (text, eol, filters) still apply: they are
// the repository's declaration of what its files are, not the machine's preference.
var exactGit = []string{"-c", "core.autocrlf=false", "-c", "core.safecrlf=false"}

// exactBytesKey marks a context whose git commands run with exactGit.
type exactBytesKey struct{}

// exactBytes is ctx with every git command run under it byte-exact (exactGit): what a
// checkpoint, a turn snapshot or a capture records, and what a revert, a restore or a
// snapshot's checkout on another machine writes back, are the working tree's bytes,
// whatever line endings the machine's git config would convert to. The functions that
// capture or restore working-tree bytes wrap their context with it on entry, so every
// git they run, and every helper they call, is exact. A checkout the user and their
// agents work in (CreateCheckout for new work, CloneRepo) and a commit made for the
// user (CommitChanges) keep honouring the machine's config.
func exactBytes(ctx context.Context) context.Context {
	return context.WithValue(ctx, exactBytesKey{}, true)
}

func isExactBytes(ctx context.Context) bool {
	exact, _ := ctx.Value(exactBytesKey{}).(bool)
	return exact
}

// Env is the environment Syre runs git with: the process's, without the variables that
// would point git at another repository, never prompting for credentials, and in the C
// locale so the messages Syre reads (conflicts, rejections) are git's English ones;
// extra comes last.
func Env(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_PROTOCOL", "GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES", "GIT_TERMINAL_PROMPT", "LC_ALL":
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), extra...)
}

// Command is git with args in dir ("" none), with Syre's settings: no background
// maintenance, no line-ending conversion under exactBytes, and Env. Callers that stream
// its output use it; the rest use Run.
func Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	full := slices.Clone(quietGit)
	if isExactBytes(ctx) {
		full = append(full, exactGit...)
	}
	if dir != "" {
		full = append(full, "-C", dir)
	}
	cmd := executil.CommandContext(ctx, "git", append(full, args...)...)
	cmd.Env = Env()
	return cmd
}

// RunOpts are what RunWith adds to a git command.
type RunOpts struct {
	// Env is added to Env's.
	Env []string
	// Stdin is the command's input (nil: none).
	Stdin io.Reader
}

// Run runs git with args in dir ("" none) and returns its output, trimmed.
func Run(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := RunWith(ctx, dir, RunOpts{}, args...)
	return strings.TrimSpace(out), err
}

// RunWith runs git with args in dir ("" none) and returns its output as git wrote it.
// A failure is an *Error.
func RunWith(ctx context.Context, dir string, o RunOpts, args ...string) (string, error) {
	cmd := Command(ctx, dir, args...)
	cmd.Env = append(cmd.Env, o.Env...)
	cmd.Stdin = o.Stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", &Error{Args: args, Stdout: stdout.String(), Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return stdout.String(), nil
}

// Error is a git command that failed: its arguments, what it wrote, and why it ended
// (the exit status, or the context's error when that ended it).
type Error struct {
	Args   []string
	Stdout string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := e.Stderr
	if msg == "" {
		msg = e.Err.Error()
	}
	return "git " + strings.Join(e.Args, " ") + ": " + msg
}

func (e *Error) Unwrap() error { return e.Err }
