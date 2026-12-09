// Package shellquote quotes strings for the shells and command lines Syre
// builds: POSIX sh, PowerShell and the Windows argument convention.
package shellquote

import "strings"

// POSIX single-quotes s for a POSIX shell, so the shell reads it as one word,
// unchanged.
func POSIX(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// POSIXWord is s as is when a POSIX shell takes every character of it
// literally, otherwise POSIX(s). The empty string is quoted.
func POSIXWord(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool { return !plain(r) }) < 0 {
		return s
	}
	return POSIX(s)
}

func plain(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@%=,", r)
}

// PowerShell is s as a PowerShell single-quoted (verbatim) string literal.
func PowerShell(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// WindowsArg quotes s as one argument of a Windows command line, as
// CommandLineToArgvW and the Microsoft C runtime split it: bare when it has no
// space, tab or quote, otherwise in double quotes with quotes and the
// backslashes before them escaped.
func WindowsArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			slashes++
			continue
		case '"':
			b.WriteString(strings.Repeat(`\`, 2*slashes+1))
		default:
			b.WriteString(strings.Repeat(`\`, slashes))
		}
		slashes = 0
		b.WriteByte(c)
	}
	b.WriteString(strings.Repeat(`\`, 2*slashes))
	b.WriteByte('"')
	return b.String()
}
