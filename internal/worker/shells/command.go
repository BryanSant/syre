package shells

import (
	"encoding/base64"
	"encoding/binary"
	"path"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/worker/ownership"
)

// maxCommand caps a cleaned command line (runes).
const maxCommand = 300

// CleanCommand turns a process's argv into the command a human would recognise: the
// script of `sh -c …` / `bash -lc …` / `pwsh -Command …` / `pwsh -EncodedCommand …` /
// `cmd /c …`, through `wsl.exe [-d distro] -- …` and nested wrappers (`cmd /c bash -lc
// …`, `bash -c "zsh -c '…'"`), with the steps agents add around it removed (claude
// sources a shell snapshot, sets options, runs the command through eval '…' and records
// the working directory afterwards). Anything else is the argv joined, its program by
// base name. Capped at maxCommand runes.
func CleanCommand(argv []string) string {
	for len(argv) > 0 && argv[len(argv)-1] == "" {
		argv = argv[:len(argv)-1]
	}
	if len(argv) == 0 {
		return ""
	}
	cmd, _ := cleanArgv(argv, 0)
	cmd = strings.Join(strings.Fields(cmd), " ")
	if utf8.RuneCountInString(cmd) > maxCommand {
		r := []rune(cmd)
		cmd = string(r[:maxCommand-1]) + "…"
	}
	return cmd
}

// maxWrappers bounds how many nested wrappers CleanCommand looks through.
const maxWrappers = 4

// cleanArgv is CleanCommand's command for argv, and whether argv was a wrapper (a shell
// running a script, wsl.exe running a command) that it looked through.
func cleanArgv(argv []string, depth int) (string, bool) {
	if depth < maxWrappers {
		if inner, ok := wslArgv(argv); ok {
			cmd, _ := cleanArgv(inner, depth+1)
			return cmd, true
		}
	}
	if !isShell(argv[0]) {
		if isWSL(argv[0]) {
			return strings.Join(argv, " "), false // wsl.exe --list, a bare wsl.exe
		}
		return strings.Join(append([]string{baseName(argv[0])}, argv[1:]...), " "), false
	}
	run, ok := shellScript(argv)
	if !ok {
		return strings.Join(argv, " "), false
	}
	// cmd /c and pwsh -Command run the words that follow: a wrapper among them is still
	// an argv (Windows splits the command line before cmd.exe sees it).
	if depth < maxWrappers && len(run.words) > 1 && isWrapper(run.words[0]) {
		if cmd, unwrapped := cleanArgv(run.words, depth+1); unwrapped {
			return cmd, true
		}
	}
	script := run.text
	if isCmdExe(argv[0]) {
		script = unescapeCmdCaret(script)
	}
	script = cleanScript(script)
	// A POSIX script that is one wrapper command: bash -c "zsh -lc 'make'".
	if depth < maxWrappers {
		if words, ok := simpleWords(script); ok && len(words) > 1 && isWrapper(words[0]) {
			if cmd, unwrapped := cleanArgv(words, depth+1); unwrapped {
				return cmd, true
			}
		}
	}
	return script, true
}

// shellRun is what a shell runs: its script, and for cmd /c and pwsh -Command the words
// the script was joined from.
type shellRun struct {
	text  string
	words []string
}

// shellScript returns what a shell runs with -c (or the PowerShell / cmd.exe
// equivalents).
func shellScript(argv []string) (shellRun, bool) {
	ps, cmd := isPowerShell(argv[0]), isCmdExe(argv[0])
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		la := strings.ToLower(a)
		rest := argv[i+1:]
		switch {
		case cmd:
			// cmd /d /s /c script: /c (and /k, /r) take every remaining word.
			if la == "/c" || la == "/k" || la == "/r" {
				return shellRun{text: strings.Join(rest, " "), words: rest}, len(rest) > 0
			}
		case ps:
			switch {
			case psParam(la, "-command", 2) || la == "-commandwithargs" || la == "-cwa":
				return shellRun{text: strings.Join(rest, " "), words: rest}, len(rest) > 0
			case la == "-e" || la == "-ec" || psParam(la, "-encodedcommand", 4):
				if len(rest) == 0 {
					return shellRun{}, false
				}
				script, ok := decodePowerShell(rest[0])
				return shellRun{text: script}, ok
			case la == "-file" || la == "-f":
				return shellRun{}, false // a script file, shown as the argv
			}
		case la == "-c":
			// sh -c 'script' name args…: only the script matters. Options may follow -c
			// (claude runs `zsh -c -l 'script'`).
			for len(rest) > 0 && (strings.HasPrefix(rest[0], "-") || strings.HasPrefix(rest[0], "+")) {
				done := rest[0] == "--"
				rest = rest[1:]
				if done {
					break
				}
			}
			if len(rest) > 0 {
				return shellRun{text: rest[0]}, true
			}
			return shellRun{}, false
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "c") && len(a) <= 5:
			// Combined flags: -lc, -ic, -lic.
			if len(rest) > 0 {
				return shellRun{text: rest[0]}, true
			}
		case a == "-o" || a == "+o" || a == "-O" || a == "+O" || a == "--rcfile" || a == "--init-file":
			i++ // an option with an argument: bash -o pipefail -c …
		case !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+"):
			// The script operand (bash bench.sh -cpu 4): what follows is its arguments.
			return shellRun{}, false
		}
	}
	return shellRun{}, false
}

// psParam reports whether a lower-case argument names PowerShell's parameter full: the
// parameter or an abbreviation of it at least minLen characters long ("-c", "-com").
func psParam(a, full string, minLen int) bool {
	return len(a) >= minLen && strings.HasPrefix(full, a)
}

// decodePowerShell decodes -EncodedCommand's argument: base64 of UTF-16LE text.
func decodePowerShell(s string) (string, bool) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b)%2 != 0 {
		return "", false
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u)), true
}

// wslArgv returns the command `wsl.exe` runs in a distro: the words after its options
// (-d/--distribution, -u/--user, --cd, --shell-type, --system), after -e/--exec or --,
// or the first word that isn't an option. A management call (wsl --list, a bare wsl.exe)
// runs no command.
func wslArgv(argv []string) ([]string, bool) {
	if !isWSL(argv[0]) {
		return nil, false
	}
	for i := 1; i < len(argv); i++ {
		switch strings.ToLower(argv[i]) {
		case "-d", "--distribution", "-u", "--user", "--cd", "--shell-type":
			i++ // and its value
		case "--system":
		case "-e", "--exec", "--":
			return argv[i+1:], i+1 < len(argv)
		default:
			if strings.HasPrefix(argv[i], "-") {
				return nil, false
			}
			return argv[i:], true
		}
	}
	return nil, false
}

// simpleWords splits a POSIX script into its words when it is one simple command: no
// unquoted operator, redirection, substitution or variable. Quotes and backslashes are
// removed as the shell would.
func simpleWords(s string) ([]string, bool) {
	var words []string
	var cur strings.Builder
	has := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			has = true
		case c == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				switch {
				case s[i] == '$' || s[i] == '`':
					return nil, false
				case s[i] == '\\' && i+1 < len(s) && strings.IndexByte(`"\$`+"`", s[i+1]) >= 0:
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, false
			}
			has = true
		case c == '\\':
			if i+1 >= len(s) {
				return nil, false
			}
			i++
			cur.WriteByte(s[i])
			has = true
		case c == ' ' || c == '\t':
			if has {
				words = append(words, cur.String())
				cur.Reset()
				has = false
			}
		case strings.IndexByte("|&;<>()$`\n*?[]{}~#", c) >= 0:
			return nil, false
		default:
			cur.WriteByte(c)
			has = true
		}
	}
	if has {
		words = append(words, cur.String())
	}
	return words, true
}

// isWrapper reports a program CleanCommand looks through.
func isWrapper(arg0 string) bool { return isShell(arg0) || isWSL(arg0) }

// isShell is ownership.IsShell on either path separator: a Windows argv (C:\…\cmd.exe)
// reads the same on every OS, as it does under WSL interop.
func isShell(arg0 string) bool { return ownership.IsShell(baseName(arg0)) }

// baseName is an argv[0]'s base name, on either path separator.
func baseName(arg0 string) string {
	return path.Base(strings.ReplaceAll(strings.TrimSpace(arg0), `\`, "/"))
}

// progBase is an argv[0]'s lower-case base name without .exe.
func progBase(arg0 string) string {
	return strings.TrimSuffix(strings.ToLower(baseName(arg0)), ".exe")
}

func isWSL(arg0 string) bool { return progBase(arg0) == "wsl" }

func isPowerShell(arg0 string) bool {
	b := progBase(arg0)
	return b == "pwsh" || b == "powershell"
}

func isCmdExe(arg0 string) bool { return progBase(arg0) == "cmd" }

// cleanScript removes agent wrapper steps from a shell script. claude runs every Bash call
// as
//
//	source …/shell-snapshots/snapshot-zsh-….sh 2>/dev/null || true && \builtin setopt … ||
//	true && { \builtin unalias -- 'which'; … } >/dev/null 2>&1 || true && eval 'CMD' < /dev/null
//	&& pwd -P >| /tmp/claude-…-cwd
//
// and writes its shell snapshot with a script starting SNAPSHOT_FILE=….
func cleanScript(s string) string {
	s = unwrapGroup(strings.TrimSpace(s))
	if strings.HasPrefix(s, "SNAPSHOT_FILE=") {
		return "claude: shell snapshot"
	}
	parts := splitAnd(s)
	var keep []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "{") && strings.Contains(p, "unalias") {
			continue // claude drops aliases that would shadow builtins
		}
		inner := unwrapGroup(p)
		bare := strings.TrimPrefix(strings.TrimPrefix(inner, `\`), "builtin ")
		switch {
		case inner == "":
			continue
		case (strings.HasPrefix(inner, "source ") || strings.HasPrefix(inner, ". ")) && strings.Contains(inner, "snapshot"):
			continue // claude's shell snapshot
		case strings.HasPrefix(bare, "setopt ") || strings.HasPrefix(bare, "shopt ") || strings.HasPrefix(bare, "unsetopt "):
			continue
		case isTempExport(inner):
			continue // claude sets TEMP/TMP for Git Bash
		case strings.HasPrefix(inner, "pwd -P >") || strings.HasPrefix(inner, "pwd >"):
			continue // the agent records the working directory
		case strings.HasPrefix(inner, "eval "):
			p = unquoteEval(strings.TrimSpace(inner[len("eval "):]))
		case inner != p && strings.Contains(inner, "&&"):
			p = cleanScript(inner)
		}
		keep = append(keep, p)
	}
	if len(keep) == 0 {
		return s
	}
	return strings.Join(keep, " && ")
}

// unescapeCmdCaret removes cmd.exe's ^ escape characters (e.g. "npx ^@playwright/mcp@latest^").
func unescapeCmdCaret(s string) string {
	if !strings.ContainsRune(s, '^') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	var inQuote bool
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '"' {
			inQuote = !inQuote
			b.WriteByte(ch)
			continue
		}
		if !inQuote && ch == '^' {
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// unwrapGroup strips a single matching outer "( ... )" or "{ ... }" group, respecting
// quotes and nesting so "(a) && (b)" is left intact.
func unwrapGroup(s string) string {
	for {
		s = strings.TrimSpace(s)
		if len(s) < 2 {
			return s
		}
		open, close := s[0], byte(0)
		switch open {
		case '(':
			close = ')'
		case '{':
			close = '}'
		default:
			return s
		}
		if s[len(s)-1] != close {
			return s
		}
		depth := 0
		var quote byte
		wrapsAll := true
		for i := 0; i < len(s); i++ {
			ch := s[i]
			if quote != 0 {
				if ch == '\\' && quote == '"' && i+1 < len(s) {
					i++
					continue
				}
				if ch == quote {
					quote = 0
				}
				continue
			}
			switch ch {
			case '\'', '"':
				quote = ch
			case '\\':
				if i+1 < len(s) {
					i++
				}
			case open:
				depth++
			case close:
				depth--
				if depth == 0 && i < len(s)-1 {
					wrapsAll = false
				}
			}
			if !wrapsAll {
				break
			}
		}
		if !wrapsAll || depth != 0 {
			return s
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
		s = strings.TrimSuffix(s, ";")
	}
}

// isTempExport reports boilerplate "export TEMP=/var/tmp TMP=/var/tmp" setup steps.
func isTempExport(s string) bool {
	fields := strings.Fields(s)
	if len(fields) < 2 || fields[0] != "export" {
		return false
	}
	for _, f := range fields[1:] {
		k, _, ok := strings.Cut(f, "=")
		if !ok {
			return false
		}
		switch k {
		case "TEMP", "TMP", "TMPDIR":
		default:
			return false
		}
	}
	return true
}

// splitAnd splits a script at top-level " && " (outside quotes and groups).
func splitAnd(s string) []string {
	var parts []string
	var quote rune
	depth := 0
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote != 0:
			if r == '\\' && quote == '"' {
				i++
			} else if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '\\':
			i++
		case r == '(' || r == '{':
			depth++
		case (r == ')' || r == '}') && depth > 0:
			depth--
		case depth == 0 && r == '&' && i+1 < len(rs) && rs[i+1] == '&':
			parts = append(parts, string(rs[start:i]))
			i++
			start = i + 1
		}
	}
	return append(parts, string(rs[start:]))
}

// unquoteEval turns eval's argument ('cmd' with '\” escapes, then redirections claude
// adds such as \< /dev/null) back into the command.
func unquoteEval(s string) string {
	if !strings.HasPrefix(s, "'") && !strings.HasPrefix(s, "\"") {
		return s
	}
	var b strings.Builder
	rs := []rune(s)
	i := 0
	for i < len(rs) {
		switch rs[i] {
		case '\'':
			j := i + 1
			for j < len(rs) && rs[j] != '\'' {
				j++
			}
			b.WriteString(string(rs[i+1 : min(j, len(rs))]))
			i = j + 1
		case '"':
			j := i + 1
			for j < len(rs) && rs[j] != '"' {
				if rs[j] == '\\' && j+1 < len(rs) {
					j++
				}
				j++
			}
			b.WriteString(strings.ReplaceAll(string(rs[i+1:min(j, len(rs))]), `\"`, `"`))
			i = j + 1
		case '\\':
			if i+1 < len(rs) && rs[i+1] == '\'' {
				b.WriteRune('\'')
				i += 2
				continue
			}
			i++
		default:
			// Unquoted text after the quoted command: claude's "\< /dev/null".
			rest := strings.TrimSpace(string(rs[i:]))
			rest = strings.TrimPrefix(rest, `\`)
			if rest != "< /dev/null" && rest != "</dev/null" {
				b.WriteString(" " + rest)
			}
			i = len(rs)
		}
	}
	return strings.TrimSpace(b.String())
}
