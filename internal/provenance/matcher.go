package provenance

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// The pure half of the domain: reading a unified diff's hunks, normalizing lines,
// fingerprints and hashes, and matching a line with the lines around it against
// recorded hunks.

// FilePatch is one file of a unified diff without context lines.
type FilePatch struct {
	Path    string
	OldPath string
	Binary  bool
	Hunks   []PatchHunk
}

// PatchHunk is one changed range: OldCount lines at OldStart became NewCount lines at
// NewStart; Added are the new lines' text.
type PatchHunk struct {
	OldStart, OldCount int
	NewStart, NewCount int
	Added              []string
}

var patchHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ParsePatch reads a git unified diff (any context) into its files and hunks. Lines are
// counted by the hunk headers, so an added line that looks like a header ("+++ x") is
// still a line.
func ParsePatch(patch string) []FilePatch {
	var files []FilePatch
	var cur *FilePatch
	var hunk *PatchHunk
	oldLeft, newLeft := 0, 0
	for line := range strings.SplitSeq(patch, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if hunk != nil && (oldLeft > 0 || newLeft > 0) {
			var first byte
			if line != "" {
				first = line[0]
			}
			switch first {
			case '+':
				hunk.Added = append(hunk.Added, line[1:])
				newLeft--
			case '-':
				oldLeft--
			case '\\':
				// "\ No newline at end of file": not a line
			default: // a context line
				oldLeft--
				newLeft--
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			files = append(files, FilePatch{})
			cur, hunk = &files[len(files)-1], nil
		case cur == nil:
			// before the first file
		case strings.HasPrefix(line, "rename from "):
			cur.OldPath = unquotePath(strings.TrimPrefix(line, "rename from "))
		case strings.HasPrefix(line, "rename to "):
			cur.Path = unquotePath(strings.TrimPrefix(line, "rename to "))
		case strings.HasPrefix(line, "--- "):
			if p := diffSidePath(strings.TrimPrefix(line, "--- "), "a/"); p != "" && cur.OldPath == "" {
				cur.OldPath = p
			}
		case strings.HasPrefix(line, "+++ "):
			if p := diffSidePath(strings.TrimPrefix(line, "+++ "), "b/"); p != "" {
				cur.Path = p
			}
		case strings.HasPrefix(line, "Binary files "), strings.HasPrefix(line, "GIT binary patch"):
			cur.Binary = true
		default:
			m := patchHunkHeader.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			cur.Hunks = append(cur.Hunks, PatchHunk{OldStart: atoi(m[1], 0), OldCount: atoi(m[2], 1), NewStart: atoi(m[3], 0), NewCount: atoi(m[4], 1)})
			hunk = &cur.Hunks[len(cur.Hunks)-1]
			oldLeft, newLeft = hunk.OldCount, hunk.NewCount
		}
	}
	out := files[:0]
	for _, f := range files {
		if f.Path == "" {
			f.Path = f.OldPath // a mode change or a deletion: nothing added
		}
		out = append(out, f)
	}
	return out
}

func atoi(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// diffSidePath is a "--- a/x" or "+++ b/x" line's path ("" for /dev/null).
func diffSidePath(s, prefix string) string {
	s = unquotePath(strings.TrimRight(s, "\t"))
	if s == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(s, prefix)
}

// unquotePath undoes git's C-style quoting of an unusual path.
func unquotePath(s string) string {
	if strings.HasPrefix(s, `"`) {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}

// Normalize is a line as fingerprints see it: trimmed, inner whitespace runs as one space.
// Re-indenting or re-spacing a line does not change it.
func Normalize(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

// Trivial reports whether a normalized line says nothing on its own: no letter or digit
// (a brace, a blank line, punctuation). Trivial lines have no fingerprint.
func Trivial(norm string) bool {
	return !strings.ContainsFunc(norm, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// Fingerprint is a line's fingerprint: the first 8 bytes of the SHA-256 of its normalized
// text, in hex ("" for a trivial line).
func Fingerprint(line string) string {
	n := Normalize(line)
	if Trivial(n) {
		return ""
	}
	sum := sha256.Sum256([]byte(n))
	return hex.EncodeToString(sum[:8])
}

// Fingerprints are lines' fingerprints.
func Fingerprints(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = Fingerprint(l)
	}
	return out
}

// HunkHash is the SHA-256 of a hunk's normalized lines, in hex.
func HunkHash(lines []string) string {
	h := sha256.New()
	for i, l := range lines {
		if i > 0 {
			h.Write([]byte{'\n'})
		}
		h.Write([]byte(Normalize(l)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Window is a line and up to three lines on each side of it, as the asker sees them
// (Before ends next to the line, After starts next to it).
type Window struct {
	Line   string
	Before []string
	After  []string
}

// windowSpan is how many lines on each side of a line a window compares.
const windowSpan = 3

// WindowAt is the window of lines[i] (0-based).
func WindowAt(lines []string, i int) Window {
	return Window{Line: lines[i], Before: lines[max(0, i-windowSpan):i], After: lines[i+1 : min(len(lines), i+1+windowSpan)]}
}

// Match is a line found in a recorded hunk: at Offset of its lines, with Context of the
// window's Of non-trivial lines around it agreeing.
type Match struct {
	Hunk    Hunk
	Offset  int
	Context int
	Of      int
}

// MatchWindow finds the line of w in hunks, which are newest first: the first hunk that
// holds the line with enough of the window agreeing (at least half of its non-trivial
// lines; a trivial line needs two agreeing lines besides). Within a hunk the best
// agreeing position wins.
func MatchWindow(w Window, hunks []Hunk) (Match, bool) {
	fp := Fingerprint(w.Line)
	before, after := Fingerprints(lastN(w.Before, windowSpan)), Fingerprints(firstN(w.After, windowSpan))
	for _, h := range hunks {
		best, found := Match{}, false
		for i, l := range h.Lines {
			if l != fp {
				continue
			}
			m := scoreAt(h, i, before, after)
			if !acceptable(fp, m) {
				continue
			}
			if !found || m.Context > best.Context {
				best, found = m, true
			}
		}
		if found {
			return best, true
		}
	}
	return Match{}, false
}

// scoreAt compares a window's fingerprints with the lines around offset i of h.
func scoreAt(h Hunk, i int, before, after []string) Match {
	m := Match{Hunk: h, Offset: i}
	ext := make([]string, 0, len(h.Before)+len(h.Lines)+len(h.After))
	ext = append(append(append(ext, h.Before...), h.Lines...), h.After...)
	pos := len(h.Before) + i
	for d := 1; d <= len(before); d++ {
		want := before[len(before)-d]
		if want == "" {
			continue
		}
		m.Of++
		if pos-d >= 0 && ext[pos-d] == want {
			m.Context++
		}
	}
	for d := 1; d <= len(after); d++ {
		want := after[d-1]
		if want == "" {
			continue
		}
		m.Of++
		if pos+d < len(ext) && ext[pos+d] == want {
			m.Context++
		}
	}
	return m
}

// acceptable reports whether a match is good enough to name.
func acceptable(fp string, m Match) bool {
	if fp == "" {
		return m.Context >= 2 && m.Context*2 >= m.Of
	}
	return m.Of == 0 || m.Context*2 >= m.Of
}

func lastN(xs []string, n int) []string {
	if len(xs) > n {
		return xs[len(xs)-n:]
	}
	return xs
}

func firstN(xs []string, n int) []string {
	if len(xs) > n {
		return xs[:n]
	}
	return xs
}

// splitLines is a file's text as lines (no trailing empty line for a final newline).
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}
