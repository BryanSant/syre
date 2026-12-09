package gitutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// Patches and hunks between two snapshots or commits of a repository (a bare shadow repo
// on the hub), for the review domain: a reviewer's capped diff, a quoted line range, and
// whether a later round changed the lines a comment is on.

// SnapshotPatch is the unified diff (renames detected, three lines of context) from
// commit from ("": the empty tree) to commit to in the repository dir, limited to paths
// when any are given, and at most maxBytes long (0: all). truncated says it was cut; a
// cut ends at a line.
func SnapshotPatch(ctx context.Context, dir, from, to string, paths []string, maxBytes int) (patch string, truncated bool, err error) {
	if !ValidObjectName(to) || (from != "" && !ValidObjectName(from)) {
		return "", false, fmt.Errorf("invalid commits %q..%q", from, to)
	}
	for _, p := range paths {
		if !ValidSnapshotPath(p) {
			return "", false, fmt.Errorf("invalid path %q", p)
		}
	}
	return cappedDiff(ctx, dir, from, to, 3, paths, maxBytes)
}

// cappedDiff is the unified diff (renames detected, context lines of context) from
// commit from ("": the empty tree) to commit to in dir, limited to paths when any are
// given, at most maxBytes long (0: all; a cut ends at a line and truncated says so).
func cappedDiff(ctx context.Context, dir, from, to string, context int, paths []string, maxBytes int) (patch string, truncated bool, err error) {
	if from == "" {
		if from, err = gitIn(ctx, dir, nil, strings.NewReader(""), "hash-object", "-t", "tree", "--stdin"); err != nil {
			return "", false, err
		}
	}
	args := append([]string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M", "-U" + strconv.Itoa(context), from, to, "--"}, paths...)
	cmd := Command(ctx, dir, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", false, err
	}
	var buf bytes.Buffer
	if maxBytes > 0 {
		_, err = io.CopyN(&buf, stdout, int64(maxBytes)+1)
	} else {
		_, err = io.Copy(&buf, stdout)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		_ = cmd.Process.Kill() // the read failed; its error is the one returned
		_ = cmd.Wait()         // reaped; the read's error is the one returned
		return "", false, err
	}
	out := buf.Bytes()
	if maxBytes > 0 && len(out) > maxBytes {
		truncated = true
		out = out[:maxBytes]
		if i := bytes.LastIndexByte(out, '\n'); i >= 0 {
			out = out[:i+1]
		}
		_ = cmd.Process.Kill() // the rest is not wanted
	}
	if werr := cmd.Wait(); werr != nil && !truncated {
		return "", false, &Error{Args: args, Stderr: strings.TrimSpace(stderr.String()), Err: werr}
	}
	return string(out), truncated, nil
}

// Hunk is one changed range of a file between two commits: OldLines lines from OldStart
// became NewLines lines at NewStart (a count of 0 is an insertion or deletion at that
// point).
type Hunk struct {
	OldStart, OldLines int
	NewStart, NewLines int
}

// OverlapsOld reports whether the hunk changes any of the old side's lines start..end.
// An insertion between two lines touches the lines on either side.
func (h Hunk) OverlapsOld(start, end int) bool {
	if h.OldLines == 0 {
		// Inserted after line OldStart.
		return h.OldStart >= start-1 && h.OldStart <= end
	}
	return h.OldStart <= end && h.OldStart+h.OldLines-1 >= start
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// DiffHunks lists the hunks of path between commits from and to in the repository dir
// (no context lines; renames are not followed: a path the other side lacks is one hunk
// covering the whole file).
func DiffHunks(ctx context.Context, dir, from, to, path string) ([]Hunk, error) {
	if !ValidObjectName(from) || !ValidObjectName(to) {
		return nil, fmt.Errorf("invalid commits %q..%q", from, to)
	}
	if !ValidSnapshotPath(path) {
		return nil, fmt.Errorf("invalid path %q", path)
	}
	out, err := runGitRaw(ctx, dir, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "-U0", from, to, "--", path)
	if err != nil {
		return nil, err
	}
	return parseHunks(out), nil
}

// parseHunks reads the hunk headers of a unified diff.
func parseHunks(diff string) []Hunk {
	var out []Hunk
	for line := range strings.SplitSeq(diff, "\n") {
		m := hunkHeader.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		num := func(s string, def int) int {
			if s == "" {
				return def
			}
			n, err := strconv.Atoi(s)
			if err != nil {
				return def
			}
			return n
		}
		out = append(out, Hunk{OldStart: num(m[1], 0), OldLines: num(m[2], 1), NewStart: num(m[3], 0), NewLines: num(m[4], 1)})
	}
	return out
}
