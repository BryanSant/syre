// Package textutil shortens and flattens text for labels, logs and wire fields
// without ever splitting a UTF-8 character.
package textutil

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Ellipsis marks where Ellipsize* cut text.
const Ellipsis = "…"

// TruncateBytes is the longest prefix of s of at most n bytes that ends on a
// character boundary.
func TruncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// TruncateRunes is the first n characters of s.
func TruncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// EllipsizeBytes is s when it fits in n bytes, otherwise a prefix ending in
// Ellipsis that fits in n bytes, the marker included.
func EllipsizeBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n < len(Ellipsis) {
		return TruncateBytes(s, n)
	}
	return TruncateBytes(s, n-len(Ellipsis)) + Ellipsis
}

// EllipsizeRunes is s when it has at most n characters, otherwise its first
// n-1 characters followed by Ellipsis.
func EllipsizeRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return TruncateRunes(s, n-1) + Ellipsis
}

// TailBytes is the longest suffix of s of at most n bytes that starts on a
// character boundary.
func TailBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// LogTail is the end of output s that a report carries: TailBytes(s, n),
// starting after the first line break in it when a line starts there.
func LogTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = TailBytes(s, n)
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	return s
}

// FirstLine is the first line of s with surrounding space trimmed.
func FirstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(s)
}

// OneLine is s with every run of white space, line breaks included, collapsed
// to one space and the ends trimmed.
func OneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// Clip is OneLine(s) cut to at most n characters, Ellipsis marking a cut: the
// form for labels, titles and audit summaries.
func Clip(s string, n int) string {
	return EllipsizeRunes(OneLine(s), n)
}

// FirstNonBlank is the first of vals with something other than white space in
// it, unchanged, or "" when there is none: cmp.Or for text that may be blank.
func FirstNonBlank(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Capitalize upper-cases the first character of s.
func Capitalize(s string) string {
	for i, r := range s {
		return string(unicode.ToUpper(r)) + s[i+len(string(r)):]
	}
	return s
}

// HumanBytes renders a byte count with a binary unit, up to GiB: "512 B", "1.5 KiB",
// "3.0 GiB".
func HumanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
