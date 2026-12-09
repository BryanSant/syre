package nowline

import (
	"strings"

	"github.com/BryanSant/syre/internal/textutil"
)

// Shell command lines: "cd /x && CI=1 npm test -- --watch=false | tail -20" → "running
// tests". The command is split at && || ; | and newlines; setup steps (cd, export, env
// assignments, source …) are dropped; the remaining steps are recognised across
// ecosystems and the most telling one wins (tests over a build over installs …).

// Priorities of recognised steps.
const (
	prioNone    = 0
	prioEcho    = 5
	prioOther   = 10
	prioFS      = 20
	prioRead    = 30
	prioGit     = 35
	prioSearch  = 40
	prioGH      = 45
	prioRun     = 50
	prioLint    = 60
	prioGitPush = 65
	prioInstall = 70
	prioBuild   = 80
	prioTest    = 90
)

// Command summarises a shell command line.
func Command(cmd string, c Context) summary {
	s, _ := command(cmd, c)
	return s
}

// CommandSummary returns a high-confidence human summary for a shell command line
// ("running tests", "building", "installing dependencies"), or "" when the command only
// hits a low-confidence fallback ("running <token>") so callers can show the raw command
// line on its own without a redundant or noisy title.
func CommandSummary(cmd string, c Context) string {
	s, prio := command(cmd, c)
	if prio < prioFS {
		return ""
	}
	return textutil.EllipsizeRunes(strings.TrimSpace(s.text), maxLen)
}

func command(cmd string, c Context) (summary, int) {
	if c.Home == "" {
		c.Home = guessHome(c.Dir)
	}
	cmd = trimEllipsis(strings.TrimSpace(cmd))
	best := summary{cat: "shell"}
	bestPrio := -1
	var last []string
	for _, seg := range segments(cmd) {
		toks := strip(tokenize(seg))
		if len(toks) == 0 {
			continue
		}
		last = toks
		if isSetup(toks) {
			continue
		}
		prio, text := classify(toks, c)
		if prio > bestPrio {
			best.text, bestPrio = text, prio
		}
	}
	if bestPrio < 0 {
		if last == nil {
			return bare("shell"), prioNone
		}
		bestPrio, best.text = classify(last, c)
	}
	return best, bestPrio
}

// segments splits a command line into its pipeline heads: the first command of every
// && / || / ; / & / newline-separated step (filters after a | are dropped). Quotes are
// respected.
func segments(cmd string) []string {
	var out []string
	var cur strings.Builder
	inPipe := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" && !inPipe {
			out = append(out, s)
		}
		cur.Reset()
	}
	var quote byte
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(cmd) {
				cur.WriteByte(ch)
				i++
				cur.WriteByte(cmd[i])
				continue
			}
			if ch == quote {
				quote = 0
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\'', '"', '`':
			quote = ch
			cur.WriteByte(ch)
		case '\\':
			cur.WriteByte(ch)
			if i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
			}
		case '&', '|':
			double := i+1 < len(cmd) && cmd[i+1] == ch
			if ch == '&' && !double && (i > 0 && (cmd[i-1] == '>' || cmd[i-1] == '<') || i+1 < len(cmd) && cmd[i+1] == '>') {
				cur.WriteByte(ch) // 2>&1, &>file
				continue
			}
			flush()
			if double {
				i++
				inPipe = false
			} else {
				inPipe = ch == '|'
			}
		case ';', '\n':
			flush()
			inPipe = false
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return out
}

// tokenize splits one command into words, removing quotes; redirections are dropped.
func tokenize(s string) []string {
	var out []string
	var cur strings.Builder
	has := false
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if ch == '\\' && quote == '"' && i+1 < len(s) {
				i++
				ch = s[i]
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\'', '"':
			quote, has = ch, true
		case '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				has = true
			}
		case ' ', '\t':
			if has {
				out = append(out, cur.String())
				cur.Reset()
				has = false
			}
		default:
			cur.WriteByte(ch)
			has = true
		}
	}
	if has {
		out = append(out, cur.String())
	}
	// Drop redirections (> out.txt, 2>&1, < in).
	kept := out[:0]
	for i := 0; i < len(out); i++ {
		t := out[i]
		switch {
		case t == ">" || t == ">>" || t == "<" || t == "2>" || t == "&>" || t == "2>>":
			i++ // and its target
		case strings.HasPrefix(t, ">") || strings.HasPrefix(t, "2>") || strings.HasPrefix(t, "&>") ||
			strings.HasPrefix(t, "1>") || (strings.HasPrefix(t, "<") && t != "<"):
		default:
			kept = append(kept, t)
		}
	}
	return kept
}

// strip removes leading environment assignments and wrappers that don't change what a
// step does (sudo, time, env, timeout N, npx, uv run, bundle exec, python -m …), and
// unwraps "bash -lc '…'".
func strip(t []string) []string {
	for len(t) > 0 {
		p := prog(t[0])
		switch {
		case t[0] == "{" || t[0] == "}" || t[0] == "(" || t[0] == ")" || t[0] == "!":
			t = t[1:]
		case isAssignment(t[0]):
			t = t[1:]
		case p == "env":
			t = t[1:]
			for len(t) > 0 && (isAssignment(t[0]) || strings.HasPrefix(t[0], "-")) {
				if t[0] == "-u" && len(t) > 1 {
					t = t[1:]
				}
				t = t[1:]
			}
		case p == "sudo" || p == "time" || p == "nice" || p == "nohup" || p == "command" || p == "exec" ||
			p == "caffeinate" || p == "xvfb-run" || p == "stdbuf" || p == "unbuffer" || p == "ionice":
			t = t[1:]
			for len(t) > 0 && strings.HasPrefix(t[0], "-") {
				t = t[1:]
			}
		case p == "timeout" || p == "gtimeout":
			t = t[1:]
			for len(t) > 0 && strings.HasPrefix(t[0], "-") {
				t = t[1:]
			}
			if len(t) > 0 {
				t = t[1:] // the duration
			}
		case p == "npx" || p == "bunx" || p == "pnpx":
			t = t[1:]
			for len(t) > 0 && strings.HasPrefix(t[0], "-") {
				t = t[1:]
			}
		case (p == "pnpm" || p == "yarn") && len(t) > 1 && (t[1] == "dlx" || t[1] == "exec"):
			t = t[2:]
		case (p == "uv" || p == "poetry" || p == "pipenv" || p == "pdm" || p == "hatch" || p == "rye") && len(t) > 1 && t[1] == "run":
			t = t[2:]
			for len(t) > 0 && strings.HasPrefix(t[0], "-") {
				t = t[1:]
			}
		case p == "uvx" || p == "pipx" && len(t) > 1 && t[1] == "run":
			if p == "pipx" {
				t = t[1:]
			}
			t = t[1:]
		case p == "bundle" && len(t) > 1 && t[1] == "exec":
			t = t[2:]
		case isPython(p) && len(t) > 2 && t[1] == "-m":
			t = t[2:]
		case p == "wsl":
			// wsl.exe [-d distro] [-u user] [--cd dir] [-e | --] command…
			t = t[1:]
		wsl:
			for len(t) > 0 {
				switch strings.ToLower(t[0]) {
				case "-d", "--distribution", "-u", "--user", "--cd", "--shell-type":
					t = t[min(2, len(t)):]
				case "--system":
					t = t[1:]
				case "-e", "--exec", "--":
					t = t[1:]
					break wsl
				default:
					if strings.HasPrefix(t[0], "-") {
						return nil // wsl --list, --install: no command in a distro
					}
					break wsl
				}
			}
		case isShell(p):
			if inner, ok := shellScript(t); ok {
				// Summarise the script's own steps.
				return strip(tokenize(firstStep(inner)))
			}
			return t
		default:
			return t
		}
	}
	return t
}

// firstStep returns the most telling step of a script (for "bash -lc 'cd x && make'").
func firstStep(script string) string {
	segs := segments(script)
	for _, s := range segs {
		if toks := strip(tokenize(s)); len(toks) > 0 && !isSetup(toks) {
			return s
		}
	}
	if len(segs) > 0 {
		return segs[len(segs)-1]
	}
	return script
}

func isShell(p string) bool {
	switch p {
	case "bash", "sh", "zsh", "dash", "fish", "pwsh", "powershell", "cmd":
		return true
	}
	return false
}

// shellScript returns the script of "bash -lc '…'", "pwsh -Command …", "cmd /c …".
func shellScript(t []string) (string, bool) {
	for i := 1; i < len(t); i++ {
		a := strings.ToLower(t[i])
		if a == "-c" || a == "-lc" || a == "-ic" || a == "-cl" || a == "-command" || a == "/c" {
			if i+1 < len(t) {
				return strings.Join(t[i+1:], " "), true
			}
		}
	}
	return "", false
}

func isAssignment(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		ch := s[i]
		if !(ch == '_' || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || i > 0 && ch >= '0' && ch <= '9') {
			return false
		}
	}
	return true
}

func isPython(p string) bool {
	return p == "python" || p == "python3" || p == "py" || strings.HasPrefix(p, "python3.")
}

// prog is a command word's program name: base name, lower case, without .exe/.cmd.
func prog(s string) string {
	b := strings.ToLower(baseName(s))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		b = strings.TrimSuffix(b, ext)
	}
	return b
}

// isSetup reports steps that only prepare the environment.
func isSetup(t []string) bool {
	switch prog(t[0]) {
	case "cd", "pushd", "popd", "export", "set", "setopt", "source", ".", "true", ":", "unset", "alias",
		"ulimit", "umask", "clear", "shopt", "trap", "eval", "nvm", "pyenv", "conda", "rbenv", "chcp", "set-location":
		return prog(t[0]) != "conda" || len(t) > 1 && (t[1] == "activate" || t[1] == "deactivate")
	}
	return false
}

// args returns the positional (non-flag) arguments after skip words.
func positional(t []string) []string {
	var out []string
	for _, a := range t {
		if strings.HasPrefix(a, "-") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func at(t []string, i int) string {
	if i < len(t) {
		return t[i]
	}
	return ""
}

// testScope names what a test run is limited to, when that is a file or directory.
func testScope(args []string, c Context) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			continue
		}
		if strings.HasPrefix(a, "-") {
			// Flags that take a value.
			switch a {
			case "-run", "-k", "-m", "-p", "-t", "--grep", "-g", "--filter", "-timeout", "-count", "--project", "-c", "--config", "-n", "--testNamePattern":
				i++
			}
			continue
		}
		if a == "./..." || a == "." || a == "..." || a == "test" || a == "tests" {
			continue
		}
		if strings.ContainsAny(a, "/\\") || strings.Contains(a, ".") {
			scope := strings.TrimSuffix(ShortPath(strings.TrimSuffix(a, "/..."), c), "/")
			if scope != "" && scope != "." {
				return " in " + scope
			}
		}
	}
	return ""
}

// classify recognises one step: its priority and line. Known programs go to their
// family's classifier (see classifiers); anything else is named by its command word.
func classify(t []string, c Context) (int, string) {
	rest := t[1:]
	pos := positional(rest)
	s := step{t: t, p: prog(t[0]), rest: rest, pos: pos, sub: at(pos, 0), c: c}
	if fn, ok := classifiers[s.p]; ok {
		return fn(s)
	}
	// ./script.sh, bin/tool, /usr/local/bin/x
	if strings.ContainsAny(t[0], "/\\") && !strings.HasPrefix(t[0], "@") {
		return prioOther, "running " + ShortPath(t[0], c)
	}
	if !isCommandWord(s.p) {
		return prioNone, "running a command"
	}
	return prioOther, "running " + s.p
}

func isCommandWord(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return true
		}
	}
	return false
}

// runTarget names what a "run" step runs: a file, else the fallback.
func runTarget(pos []string, c Context, fallback string) string {
	for _, a := range pos {
		if a == "--" {
			continue
		}
		if a == "." {
			return "the program"
		}
		return ShortPath(a, c)
	}
	return fallback
}
