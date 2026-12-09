// Package gittest runs git for tests, hermetically: the host's system and global
// config are not read, so a developer's identity, Git for Windows' core.autocrlf=true,
// a credential helper or another default branch cannot change what a test sees. Every
// test's git has the same identity (T <t@example.com>), LF checkouts, main as the
// default branch, no credential helper, no signing and no prompts. A repository's own
// config still applies.
//
// It does not import gitutil, so gitutil's own tests can use it.
package gittest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/executil"
)

// globalConfig is the global config every test git reads in place of the host's.
const globalConfig = `[user]
	name = T
	email = t@example.com
[core]
	autocrlf = false
[init]
	defaultBranch = main
[credential]
	helper =
[commit]
	gpgsign = false
[tag]
	gpgsign = false
`

// configs is each running test's global config file, written once per test.
var configs sync.Map // testing.TB -> string

func configFile(t testing.TB) string {
	if p, ok := configs.Load(t); ok {
		return p.(string)
	}
	p := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(p, []byte(globalConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if prev, loaded := configs.LoadOrStore(t, p); loaded {
		return prev.(string)
	}
	t.Cleanup(func() { configs.Delete(t) })
	return p
}

// Env is the environment test git runs with: the process's, without what would point
// git at another repository, another config or identity, plus extra.
func Env(t testing.TB, extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		k = strings.ToUpper(k)
		if k == "LC_ALL" || k == "GCM_INTERACTIVE" || k == "EMAIL" ||
			(strings.HasPrefix(k, "GIT_") && k != "GIT_EXEC_PATH" && k != "GIT_TRACE") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_CONFIG_GLOBAL="+configFile(t), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never", "LC_ALL=C")
	return append(env, extra...)
}

// Command is git with args in dir ("": the test's working directory), hermetic. Callers
// that add to its environment or input use it; the rest use Run or Try.
func Command(t testing.TB, dir string, args ...string) *exec.Cmd {
	cmd := executil.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = Env(t)
	return cmd
}

// Output runs cmd and returns its stdout and stderr together, trimmed.
func Output(cmd *exec.Cmd) (string, error) {
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// Try runs git with args in dir and returns its output (stdout and stderr) trimmed.
func Try(t testing.TB, dir string, args ...string) (string, error) {
	t.Helper()
	return Output(Command(t, dir, args...))
}

// Run runs git with args in dir and returns its output trimmed; a failure fails t.
func Run(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := Try(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return out
}
