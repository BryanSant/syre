package shells

import (
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/worker/ownership"
)

// maxCommand caps a cleaned command line (runes).
const maxCommand = 300

// CleanCommand turns a shell's argv into the command a human would recognise: the script
// of `sh -c …` / `bash -lc …` / `pwsh -Command …` / `cmd /c …`, with the wrappers agents
// add around it removed (claude sources a shell snapshot, sets options, runs the command
// through eval '…' and records the working directory afterwards). Anything else is the
// argv joined. Capped at maxCommand runes.
func CleanCommand(argv []string) string {
	for len(argv) > 0 && argv[len(argv)-1] == "" {
		argv = argv[:len(argv)-1]
	}
	if len(argv) == 0 {
		return ""
	}
	cmd := strings.Join(argv, " ")
	if ownership.IsShell(argv[0]) {
		if script, ok := shellScript(argv); ok {
			if isCmdExe(argv[0]) {
				script = unescapeCmdCaret(script)
			}
			cmd = cleanScript(script)
		}
	} else {
		args := append([]string{filepath.Base(argv[0])}, argv[1:]...)
		cmd = strings.Join(args, " ")
	}
	cmd = strings.Join(strings.Fields(cmd), " ")
	if utf8.RuneCountInString(cmd) > maxCommand {
		r := []rune(cmd)
		cmd = string(r[:maxCommand-1]) + "…"
	}
	return cmd
}

// shellScript returns the script a shell runs with -c (or the PowerShell / cmd.exe
// equivalents).
func shellScript(argv []string) (string, bool) {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		la := strings.ToLower(a)
		switch {
		case la == "-c" || la == "/c" || la == "/k" || la == "-command" || la == "-commandwithargs":
			rest := argv[i+1:]
			// sh -c 'script' name args…: only the script matters; cmd /c and pwsh
			// -Command join every remaining word.
			if strings.HasPrefix(la, "/") || strings.HasPrefix(la, "-command") {
				return strings.Join(rest, " "), len(rest) > 0
			}
			// Options may follow -c (claude runs `zsh -c -l 'script'`).
			for len(rest) > 0 && (strings.HasPrefix(rest[0], "-") || strings.HasPrefix(rest[0], "+")) {
				done := rest[0] == "--"
				rest = rest[1:]
				if done {
					break
				}
			}
			if len(rest) > 0 {
				return rest[0], true
			}
			return "", false
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "c") && len(a) <= 5:
			// Combined flags: -lc, -ic, -lic.
			if i+1 < len(argv) {
				return argv[i+1], true
			}
		}
	}
	return "", false
}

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

func isCmdExe(arg0 string) bool {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(strings.TrimSpace(arg0), `\`, "/")))
	return base == "cmd" || base == "cmd.exe"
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
