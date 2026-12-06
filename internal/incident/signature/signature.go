// Package signature normalizes a log line into its signature (docs/design/factory.md,
// "Checks and incidents"): what stays the same when a service prints the same failure
// again at another time, for another request, with another id or count. A log check is
// keyed by it on the target (internal/worker/check), and an incident's fingerprint
// includes it on the hub (internal/incident), so one failure printed a thousand times is
// one incident. It is its own package so syred does not link the hub's code.
//
// The rules, applied in this order:
//
//  1. ANSI escape sequences and other control characters are removed.
//  2. Timestamps become <ts>: ISO 8601 / RFC 3339 dates with an optional time and zone
//     (2026-12-06T14:02:03.123Z, 2026-12-06 14:02:03,5+01:00), Go's log format
//     (2026/12/06 14:02:03.123456), syslog's (Dec  6 14:02:03) and a bare time of day
//     (14:02:03, 14:02:03.123).
//  3. UUIDs become <uuid>.
//  4. IPv4 addresses, with a port, become <ip>.
//  5. Paths (a word starting with /, ./, ../ or ~/): every segment that holds a digit
//     becomes * (a release directory, a temporary build directory, a pid file), so
//     /srv/releases/rl8x9k2/api and /srv/releases/rl3m4n5/api are one path. A line number
//     after the file (main.go:42) is a number (rule 8).
//  6. Hex: 0x-prefixed numbers, and words of 8 or more hex digits with at least one digit
//     (a commit, a pointer, a request id), become <hex>.
//  7. Other ids: words of 6 or more letters, digits, '_' and '-' with both a letter and a
//     digit (req_8fJ2kQ9z, worker-7f3a2) become <id>.
//  8. Every other run of digits (with a decimal fraction) becomes <n>: counts, sizes,
//     ports, durations, line numbers.
//  9. Runs of white space become one space; the result is trimmed and cut to MaxLen
//     bytes (at a character boundary).
//
// Normalize is idempotent: a signature normalizes to itself, so the hub may normalize
// what a machine sent again.
package signature

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxLen bounds a signature, in bytes.
const MaxLen = 200

var (
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b[@-Z\\-_]`)
	tsRes  = []*regexp.Regexp{
		// ISO 8601 / RFC 3339, the time optional.
		regexp.MustCompile(`\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2}(?:[.,]\d+)?)?(?:Z|[+-]\d{2}:?\d{2})?)?`),
		// Go's log package: 2026/12/06 14:02:03.123456.
		regexp.MustCompile(`\d{4}/\d{2}/\d{2}(?: \d{2}:\d{2}:\d{2}(?:\.\d+)?)?`),
		// syslog: Dec  6 14:02:03.
		regexp.MustCompile(`\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) +\d{1,2} \d{2}:\d{2}:\d{2}\b`),
		// A time of day.
		regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:[.,]\d+)?\b`),
	}
	uuidRe  = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	ipRe    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	pathRe  = regexp.MustCompile(`(?:^|[\s"'(=\[])((?:\.\.?/|~/|/)[^\s"'()\[\]]*)`)
	hex0xRe = regexp.MustCompile(`\b0[xX][0-9a-fA-F]+\b`)
	hexRe   = regexp.MustCompile(`\b[0-9a-fA-F]{8,}\b`)
	idRe    = regexp.MustCompile(`\b[A-Za-z0-9_-]{6,}\b`)
	numRe   = regexp.MustCompile(`\d+(?:\.\d+)?`)
	spaceRe = regexp.MustCompile(`\s+`)
)

// Normalize returns line's signature.
func Normalize(line string) string {
	s := ansiRe.ReplaceAllString(line, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case unicode.IsControl(r) || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	for _, re := range tsRes {
		s = re.ReplaceAllString(s, "<ts>")
	}
	s = uuidRe.ReplaceAllString(s, "<uuid>")
	s = ipRe.ReplaceAllString(s, "<ip>")
	s = pathRe.ReplaceAllStringFunc(s, normalizePath)
	s = hex0xRe.ReplaceAllString(s, "<hex>")
	s = hexRe.ReplaceAllStringFunc(s, func(w string) string {
		if strings.ContainsAny(w, "0123456789") {
			return "<hex>"
		}
		return w
	})
	s = idRe.ReplaceAllStringFunc(s, func(w string) string {
		if strings.ContainsAny(w, "0123456789") && strings.IndexFunc(w, unicode.IsLetter) >= 0 {
			return "<id>"
		}
		return w
	})
	s = numRe.ReplaceAllString(s, "<n>")
	s = strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
	return cut(s, MaxLen)
}

// normalizePath replaces each segment of a path (the match may start with the character
// before it) that holds a digit with *.
func normalizePath(m string) string {
	lead := ""
	if m != "" && !strings.ContainsRune("/.~", rune(m[0])) {
		lead, m = m[:1], m[1:]
	}
	segs := strings.Split(m, "/")
	for i, seg := range segs {
		// A trailing ":42" (a line number) is a number, not the segment's name.
		name, rest, _ := strings.Cut(seg, ":")
		if strings.ContainsAny(name, "0123456789") {
			name = "*"
		}
		if rest != "" || strings.Contains(seg, ":") {
			segs[i] = name + ":" + rest
		} else {
			segs[i] = name
		}
	}
	return lead + strings.Join(segs, "/")
}

// cut shortens s to at most n bytes, at a character boundary.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n])
}
