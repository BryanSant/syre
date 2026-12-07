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

	"github.com/BryanSant/syre/internal/executil"
)

// Git reads and writes for the provenance domain (docs/design/provenance.md), on the hub's
// shadow repos (bare) and, for a fetch of delivered commits, on a machine's checkout:
// blame, a commit's parents, message trailers and patch ids, a zero-context patch,
// commits made from snapshots' trees, and refs pinned and dropped under refs/syre/.

// BlamedLine is one line of a file as git blame tells it: the commit that last changed
// it, its number and path there, its number in the blamed revision, and its text.
type BlamedLine struct {
	Commit   string
	OrigLine int
	OrigPath string
	Line     int
	Text     string
}

var blameHeader = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64}) (\d+) (\d+)`)

// Blame blames path at commit in the repository dir: every line, or only those of ranges
// (inclusive 1-based [start, end] pairs, which must lie within the file). Renames are
// followed as git blame does by default.
func Blame(ctx context.Context, dir, commit, path string, ranges [][2]int) ([]BlamedLine, error) {
	if !ValidObjectName(commit) {
		return nil, fmt.Errorf("invalid commit %q", commit)
	}
	if !ValidSnapshotPath(path) {
		return nil, fmt.Errorf("invalid path %q", path)
	}
	args := []string{"blame", "--line-porcelain"}
	for _, r := range ranges {
		if r[0] < 1 || r[1] < r[0] {
			return nil, fmt.Errorf("invalid line range %d,%d", r[0], r[1])
		}
		args = append(args, "-L", strconv.Itoa(r[0])+","+strconv.Itoa(r[1]))
	}
	args = append(args, commit, "--", path)
	out, err := runGitRaw(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	return parseLinePorcelain(out), nil
}

// parseLinePorcelain reads git blame --line-porcelain.
func parseLinePorcelain(out string) []BlamedLine {
	var lines []BlamedLine
	var cur BlamedLine
	open := false
	for raw := range strings.SplitSeq(out, "\n") {
		if open && strings.HasPrefix(raw, "\t") {
			cur.Text = strings.TrimSuffix(raw[1:], "\r")
			lines = append(lines, cur)
			open = false
			continue
		}
		if m := blameHeader.FindStringSubmatch(raw); m != nil && !open {
			orig, _ := strconv.Atoi(m[2])  //nolint:errcheck // \d+
			final, _ := strconv.Atoi(m[3]) //nolint:errcheck // \d+
			cur, open = BlamedLine{Commit: m[1], OrigLine: orig, Line: final}, true
			continue
		}
		if open {
			if p, ok := strings.CutPrefix(raw, "filename "); ok {
				cur.OrigPath = p
			}
		}
	}
	return lines
}

// CommitParents are commit's parents in the repository dir, first parent first.
func CommitParents(ctx context.Context, dir, commit string) ([]string, error) {
	if !ValidObjectName(commit) {
		return nil, fmt.Errorf("invalid commit %q", commit)
	}
	out, err := runGit(ctx, dir, "rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return nil, err
	}
	f := strings.Fields(out)
	if len(f) == 0 {
		return nil, fmt.Errorf("no commit %s", commit)
	}
	return f[1:], nil
}

// IsAncestor reports whether a is an ancestor of (or is) b in the repository dir.
func IsAncestor(ctx context.Context, dir, a, b string) bool {
	if !ValidObjectName(a) || !ValidObjectName(b) {
		return false
	}
	_, err := runGit(ctx, dir, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// Trailer is one "Key: value" trailer of a commit message.
type Trailer struct{ Key, Value string }

// CommitTrailers are the trailers of commit's message in the repository dir.
func CommitTrailers(ctx context.Context, dir, commit string) ([]Trailer, error) {
	if !ValidObjectName(commit) {
		return nil, fmt.Errorf("invalid commit %q", commit)
	}
	out, err := runGit(ctx, dir, "log", "-1", "--format=%(trailers:only,unfold)", commit)
	if err != nil {
		return nil, err
	}
	var ts []Trailer
	for line := range strings.SplitSeq(out, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) != "" {
			ts = append(ts, Trailer{Key: strings.TrimSpace(k), Value: strings.TrimSpace(v)})
		}
	}
	return ts, nil
}

// PatchIDs are the stable patch ids of the non-merge commits revs select in the repository
// dir (a range such as "a..b", or commits with noWalk), by commit.
func PatchIDs(ctx context.Context, dir string, noWalk bool, revs ...string) (map[string]string, error) {
	if len(revs) == 0 {
		return map[string]string{}, nil
	}
	for _, r := range revs {
		from, to, isRange := strings.Cut(r, "..")
		if isRange && (!ValidObjectName(from) || !ValidObjectName(to)) || !isRange && !ValidObjectName(r) {
			return nil, fmt.Errorf("invalid revision %q", r)
		}
	}
	args := []string{"log", "-p", "--no-color", "--no-ext-diff", "--no-textconv", "--no-merges", "--format=commit %H"}
	if noWalk {
		args = append(args, "--no-walk")
	}
	patches, err := runGitRaw(ctx, dir, append(args, revs...)...)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if strings.TrimSpace(patches) == "" {
		return out, nil
	}
	ids, err := gitIn(ctx, dir, nil, strings.NewReader(patches+"\n"), "patch-id", "--stable")
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(ids, "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			out[f[1]] = f[0]
		}
	}
	return out, nil
}

// ZeroContextPatch is the unified diff without context lines (renames detected) from
// commit from ("": the empty tree) to commit to in the repository dir, at most maxBytes
// long (0: all; a cut ends at a line and truncated says so).
func ZeroContextPatch(ctx context.Context, dir, from, to string, maxBytes int) (patch string, truncated bool, err error) {
	if !ValidObjectName(to) || (from != "" && !ValidObjectName(from)) {
		return "", false, fmt.Errorf("invalid commits %q..%q", from, to)
	}
	if from == "" {
		if from, err = gitIn(ctx, dir, nil, strings.NewReader(""), "hash-object", "-t", "tree", "--stdin"); err != nil {
			return "", false, err
		}
	}
	cmd := executil.CommandContext(ctx, "git", "-C", dir, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M", "-U0", from, to)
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
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = werr.Error()
		}
		return "", false, fmt.Errorf("git diff %s..%s: %s", from, to, msg)
	}
	return string(out), truncated, nil
}

// CommitOfTree makes a commit in the repository dir whose tree is commit's tree, with
// parent ("": none) and message, under Syre's identity, and returns it. The provenance
// domain chains a work's snapshots so git blame tells which turn wrote a line; nothing
// points at these commits, and the shadow repo's gc drops them.
func CommitOfTree(ctx context.Context, dir, commit, parent, message string) (string, error) {
	if !ValidObjectName(commit) || (parent != "" && !ValidObjectName(parent)) {
		return "", fmt.Errorf("invalid commits %q %q", commit, parent)
	}
	args := []string{"commit-tree", commit + "^{tree}"}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return gitIn(ctx, dir, snapshotIdentity, nil, append(args, "-m", message)...)
}

// DeleteRefsUnder deletes every ref under prefix (which is under refs/syre/ and ends in
// '/') in the repository dir.
func DeleteRefsUnder(ctx context.Context, dir, prefix string) error {
	if !strings.HasPrefix(prefix, "refs/syre/") || !strings.HasSuffix(prefix, "/") || !ValidRef(strings.TrimSuffix(strings.TrimPrefix(prefix, "refs/"), "/")) {
		return fmt.Errorf("invalid ref prefix %q", prefix)
	}
	out, err := runGit(ctx, dir, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil || out == "" {
		return err
	}
	var script bytes.Buffer
	for ref := range strings.SplitSeq(out, "\n") {
		if ref = strings.TrimSpace(ref); ref != "" {
			script.WriteString("delete " + ref + "\n")
		}
	}
	_, err = gitIn(ctx, dir, nil, &script, "update-ref", "--stdin")
	return err
}

// FetchBranch fetches branch from the checkout dir's primary remote (a merge a forge
// made, which the machine has not seen yet). Its objects stay unreferenced: the caller
// points a ref at what it wants.
func FetchBranch(ctx context.Context, dir, branch string) error {
	if !ValidRef("heads/" + branch) {
		return fmt.Errorf("invalid branch %q", branch)
	}
	remote, _ := primaryRemote(ctx, dir)
	if remote == "" {
		return errors.New("the checkout has no remote")
	}
	_, err := gitIn(ctx, dir, nil, nil, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remote, "refs/heads/"+branch)
	return err
}
