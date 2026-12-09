package gitutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
)

// Checkout snapshots (docs/design/snapshots.md): the state of a working tree recorded as
// a commit under a private ref, without touching the working tree, the real index or
// HEAD. A clean tree's snapshot is HEAD itself; a dirty one is a commit whose parent is
// HEAD and whose tree holds the tracked changes, the deletions and the untracked files
// that are not ignored, written through a temporary index. Snapshots are never tags.
// Decision checkpoints (checkpoints.go) and chat turns use the same helper.

// SnapshotKind is what a snapshot records.
type SnapshotKind string

const (
	// SnapshotDecision: before a delegated decision is applied
	// (refs/syre/decisions/<question sid>).
	SnapshotDecision SnapshotKind = "decision"
	// SnapshotTurnBefore: a chat turn's checkout as the prompt was sent
	// (refs/syre/turns/<chat sid>/<seq>/<repo>/before).
	SnapshotTurnBefore SnapshotKind = "turn_before"
	// SnapshotTurnAfter: the checkout as the turn ended (…/after).
	SnapshotTurnAfter SnapshotKind = "turn_after"
	// SnapshotCapture: a checkout taken outside any turn so the hub can move it to another
	// machine (a migration, a machine switch): refs/syre/capture/<op>/<repo>.
	SnapshotCapture SnapshotKind = "capture"
)

// CaptureRefPrefix is the private ref namespace of captures (dropped once bundled).
const CaptureRefPrefix = "refs/syre/capture/"

// CaptureRef is a capture's ref of one repo: refs/syre/capture/<op>/<repo>.
func CaptureRef(op, repo string) (string, error) {
	if !ValidRefSegment(op) || !ValidRefSegment(repo) {
		return "", fmt.Errorf("invalid capture ref %q/%q", op, repo)
	}
	return CaptureRefPrefix + op + "/" + repo, nil
}

// Capture bounds: a capture moves a checkout to another machine, so it takes in far more
// than a turn's snapshot does; a file past them stays behind and is named.
const (
	CaptureMaxFileBytes  int64 = 256 << 20
	CaptureMaxTotalBytes int64 = 1 << 30
	CaptureBudget              = 2 * time.Minute
)

// snapshotCommitPrefix starts the message of every snapshot commit (a dirty tree's): a
// revert tells a snapshot commit from a real one by it.
const snapshotCommitPrefix = "syre-snapshot:"

// skippedTrailer starts a snapshot commit's message line naming a file the snapshot
// skipped (its path Go-quoted, so any byte survives).
const skippedTrailer = "Syre-Skipped: "

// TurnSnapshotRefPrefix is the private ref namespace of chat turn snapshots.
const TurnSnapshotRefPrefix = "refs/syre/turns/"

// Bounds of a snapshot (docs/design/snapshots.md, "Bounds").
const (
	// DefaultSnapshotMaxFileBytes: a changed file larger than this is left out of the
	// snapshot and recorded as skipped.
	DefaultSnapshotMaxFileBytes int64 = 8 << 20
	// DefaultSnapshotMaxTurnBytes: the changed files a turn's snapshots take in, across its
	// repos; past it the rest are skipped.
	DefaultSnapshotMaxTurnBytes int64 = 64 << 20
	// DefaultSnapshotBudget: the time one repo's snapshot may take; past it the turn
	// records no snapshot of that repo and goes on.
	DefaultSnapshotBudget = 5 * time.Second
)

// ErrSnapshotBudget: the snapshot did not finish within its time budget.
var ErrSnapshotBudget = errors.New("the snapshot took longer than its time budget")

// SkipReason is why a changed file is not in a snapshot.
type SkipReason string

const (
	// SkipFileTooLarge: the file is larger than the per-file cap.
	SkipFileTooLarge SkipReason = "file_too_large"
	// SkipTurnTooLarge: the turn's snapshots reached their total cap.
	SkipTurnTooLarge SkipReason = "turn_too_large"
)

// SkippedFile is a changed file a snapshot left out: its tree keeps the file as HEAD has
// it (or without it, when HEAD has none).
type SkippedFile struct {
	Path   string     `json:"path"`
	Size   int64      `json:"size"`
	Reason SkipReason `json:"reason"`
}

// SnapshotLimits bound what a snapshot takes in (0: no bound).
type SnapshotLimits struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
}

// SnapshotOptions tune CreateCheckoutSnapshot.
type SnapshotOptions struct {
	Kind SnapshotKind
	// Label goes into a snapshot commit's message after the kind.
	Label  string
	Limits SnapshotLimits
	// Budget bounds the whole snapshot (0: none); past it the error is ErrSnapshotBudget.
	Budget time.Duration
	// Prev is the checkout's previous snapshot: when HEAD and the tree are unchanged since,
	// its commit is the snapshot again (no new commit).
	Prev *Snapshot
}

// Snapshot is one recorded state of a checkout.
type Snapshot struct {
	Ref  string
	Kind SnapshotKind
	// Commit is what Ref points at: Head for a clean tree, else a snapshot commit whose
	// parent is Head (also when every change was skipped).
	Commit string
	Head   string
	Tree   string
	// Reused: unchanged since the previous snapshot, whose commit this is.
	Reused bool
	// Bytes are the sizes of the changed files the snapshot took in.
	Bytes   int64
	Skipped []SkippedFile
}

// Dirty reports a snapshot of uncommitted changes (a snapshot commit, not HEAD).
func (s Snapshot) Dirty() bool { return s.Commit != s.Head }

// CreateCheckoutSnapshot records dir's working tree under ref and returns the snapshot.
// A clean tree points ref at HEAD; anything else is staged into a temporary index (git
// read-tree HEAD; git add -A, without the files over the limits), written as a tree and
// committed on top of HEAD with Syre's identity, the skipped files named in its message
// (a revert leaves them as they are, having no copy of them). Nothing of the user's
// (index, working tree, HEAD, other refs) changes.
func CreateCheckoutSnapshot(ctx context.Context, dir, ref string, o SnapshotOptions) (Snapshot, error) {
	if o.Budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Budget)
		defer cancel()
	}
	snap, err := createCheckoutSnapshot(ctx, dir, ref, o)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Snapshot{}, fmt.Errorf("%w (%s)", ErrSnapshotBudget, o.Budget)
	}
	return snap, err
}

func createCheckoutSnapshot(ctx context.Context, dir, ref string, o SnapshotOptions) (Snapshot, error) {
	if !strings.HasPrefix(ref, "refs/syre/") || !ValidRef(strings.TrimPrefix(ref, "refs/")) {
		return Snapshot{}, fmt.Errorf("invalid snapshot ref %q", ref)
	}
	head, err := runGit(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head == "" {
		if ctx.Err() != nil {
			return Snapshot{}, ctx.Err()
		}
		return Snapshot{}, fmt.Errorf("cannot snapshot %s: the repository has no HEAD commit", dir)
	}
	snap := Snapshot{Ref: ref, Kind: o.Kind, Head: head, Commit: head}
	status, err := runGitRaw(ctx, dir, "status", "--porcelain=v1", "-z", "-uall", "--no-renames")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read the checkout's status: %w", err)
	}
	if status == "" {
		if snap.Tree, err = runGit(ctx, dir, "rev-parse", head+"^{tree}"); err != nil {
			return Snapshot{}, err
		}
		return snap, setRef(ctx, dir, ref, head)
	}
	root, err := runGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return Snapshot{}, err
	}
	var exclude []string
	for _, path := range statusPaths(status) {
		st, err := os.Lstat(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil || !st.Mode().IsRegular() {
			continue // deleted, a symlink, a submodule: no size to bound
		}
		size := st.Size()
		switch {
		case o.Limits.MaxFileBytes > 0 && size > o.Limits.MaxFileBytes:
			snap.Skipped = append(snap.Skipped, SkippedFile{Path: path, Size: size, Reason: SkipFileTooLarge})
		case o.Limits.MaxTotalBytes > 0 && snap.Bytes+size > o.Limits.MaxTotalBytes:
			snap.Skipped = append(snap.Skipped, SkippedFile{Path: path, Size: size, Reason: SkipTurnTooLarge})
		default:
			snap.Bytes += size
			continue
		}
		exclude = append(exclude, path)
	}

	idx, err := os.CreateTemp("", "syre-snapshot-idx-*")
	if err != nil {
		return Snapshot{}, fmt.Errorf("create a temporary index: %w", err)
	}
	idxPath := idx.Name()
	_ = idx.Close()                           // only its name is used: git creates the index there
	_ = os.Remove(idxPath)                    // git cannot use an empty file as an index
	defer func() { _ = os.Remove(idxPath) }() // gone already when git never wrote it
	env := []string{"GIT_INDEX_FILE=" + idxPath}
	if _, err := gitIn(ctx, dir, env, nil, "read-tree", "HEAD"); err != nil {
		return Snapshot{}, fmt.Errorf("fill the temporary index: %w", err)
	}
	if len(exclude) == 0 {
		_, err = gitIn(ctx, dir, env, nil, "add", "-A")
	} else {
		var specs bytes.Buffer
		specs.WriteString(":/\x00")
		for _, p := range exclude {
			specs.WriteString(":(top,exclude,literal)" + p + "\x00")
		}
		_, err = gitIn(ctx, dir, env, &specs, "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul")
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("stage the snapshot: %w", err)
	}
	if snap.Tree, err = gitIn(ctx, dir, env, nil, "write-tree"); err != nil {
		return Snapshot{}, fmt.Errorf("write the snapshot's tree: %w", err)
	}
	headTree, err := runGit(ctx, dir, "rev-parse", head+"^{tree}")
	if err != nil {
		return Snapshot{}, err
	}
	switch {
	case snap.Tree == headTree && len(snap.Skipped) == 0:
		// Nothing git records changed: HEAD is the snapshot.
	case o.Prev != nil && o.Prev.Head == head && o.Prev.Tree == snap.Tree && o.Prev.Commit != "" &&
		slices.EqualFunc(o.Prev.Skipped, snap.Skipped, func(a, b SkippedFile) bool { return a.Path == b.Path }):
		snap.Commit, snap.Reused = o.Prev.Commit, true
	default:
		// A snapshot with skipped files is a commit even when its tree is HEAD's: its
		// message names them, so a revert leaves them alone.
		msg := snapshotCommitPrefix + string(o.Kind)
		if o.Label != "" {
			msg += " " + o.Label
		}
		if len(snap.Skipped) > 0 {
			msg += "\n"
			for _, f := range snap.Skipped {
				msg += "\n" + skippedTrailer + strconv.Quote(f.Path)
			}
		}
		if snap.Commit, err = gitIn(ctx, dir, snapshotIdentity, nil, "commit-tree", snap.Tree, "-p", head, "-m", msg); err != nil {
			return Snapshot{}, fmt.Errorf("commit the snapshot: %w", err)
		}
	}
	if o.Prev != nil && o.Prev.Commit == snap.Commit {
		snap.Reused = true
	}
	return snap, setRef(ctx, dir, ref, snap.Commit)
}

// snapshotIdentity is who snapshot commits are by: fixed, so a machine without a git
// identity snapshots too, and no user's name lands in the hub's shadow repos.
var snapshotIdentity = []string{
	"GIT_AUTHOR_NAME=" + fallbackGitName, "GIT_AUTHOR_EMAIL=" + fallbackGitEmail,
	"GIT_COMMITTER_NAME=" + fallbackGitName, "GIT_COMMITTER_EMAIL=" + fallbackGitEmail,
}

func setRef(ctx context.Context, dir, ref, sha string) error {
	if _, err := runGit(ctx, dir, "update-ref", ref, sha); err != nil {
		return fmt.Errorf("write %s: %w", ref, err)
	}
	return nil
}

// statusPaths are the paths of `git status --porcelain=v1 -z --no-renames` output.
func statusPaths(out string) []string {
	var paths []string
	for entry := range strings.SplitSeq(out, "\x00") {
		if len(entry) > 3 {
			paths = append(paths, entry[3:])
		}
	}
	return paths
}

// gitIn runs git in dir with extra environment and stdin (nil: none) and returns its
// trimmed output.
func gitIn(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) (string, error) {
	cmd := executil.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, env...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// --- turn refs ----------------------------------------------------------------------

// refSegment is what a chat sid or a repo name is in a turn ref: one path segment.
var refSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)

// ValidRefSegment reports whether s can be one segment of a turn ref (a chat's sid, a
// repo's name): letters, digits, '.', '_', '-', not starting with '.' or '-', no "..",
// not ending in ".lock".
func ValidRefSegment(s string) bool {
	return refSegment.MatchString(s) && !strings.Contains(s, "..") && !strings.HasSuffix(s, ".lock")
}

// RefSegmentFor is a repo's name as a turn ref's segment: characters a segment cannot
// hold become '-', and a name with nothing left is "repo".
func RefSegmentFor(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.TrimLeft(b.String(), ".-")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", ".")
	}
	s = strings.TrimSuffix(s, ".lock")
	if len(s) > 100 {
		s = s[:100]
	}
	if !ValidRefSegment(s) {
		return "repo"
	}
	return s
}

// TurnRef is the ref of a chat turn's snapshot of one repo:
// refs/syre/turns/<chat sid>/<seq>/<repo>/before|after.
func TurnRef(chatSID string, seq int, repo string, kind SnapshotKind) (string, error) {
	end := ""
	switch kind {
	case SnapshotTurnBefore:
		end = "before"
	case SnapshotTurnAfter:
		end = "after"
	case SnapshotDecision, SnapshotCapture:
	}
	switch {
	case end == "":
		return "", fmt.Errorf("a turn ref is before or after, not %q", kind)
	case !ValidRefSegment(chatSID):
		return "", fmt.Errorf("invalid chat sid %q for a turn ref", chatSID)
	case !ValidRefSegment(repo):
		return "", fmt.Errorf("invalid repo name %q for a turn ref", repo)
	case seq <= 0:
		return "", fmt.Errorf("invalid turn %d for a turn ref", seq)
	}
	return TurnSnapshotRefPrefix + chatSID + "/" + strconv.Itoa(seq) + "/" + repo + "/" + end, nil
}

// DeleteTurnSnapshots deletes the turn refs of a chat in dir: every turn's when seq is
// 0, else that turn's; with repo set only that repo's. One transaction; idempotent (a
// directory that is not a repository, or has none, is fine).
func DeleteTurnSnapshots(ctx context.Context, dir, chatSID string, seq int, repo string) error {
	if strings.TrimSpace(dir) == "" || !ValidRefSegment(chatSID) || (repo != "" && !ValidRefSegment(repo)) {
		return nil
	}
	if _, err := runGit(ctx, dir, "rev-parse", "--git-dir"); err != nil {
		return nil //nolint:nilerr // not a repository (or gone): nothing to reap
	}
	prefix := TurnSnapshotRefPrefix + chatSID + "/"
	if seq > 0 {
		prefix += strconv.Itoa(seq) + "/"
	}
	out, err := runGit(ctx, dir, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return fmt.Errorf("list turn snapshots: %w", err)
	}
	var script bytes.Buffer
	for ref := range strings.SplitSeq(out, "\n") {
		ref = strings.TrimSpace(ref)
		// <seq>/<repo>/<before|after> after the chat's prefix.
		segs := strings.Split(strings.TrimPrefix(ref, TurnSnapshotRefPrefix+chatSID+"/"), "/")
		if ref == "" || len(segs) != 3 || (repo != "" && segs[1] != repo) {
			continue
		}
		script.WriteString("delete " + ref + "\n")
	}
	if script.Len() == 0 {
		return nil
	}
	if _, err := gitIn(ctx, dir, nil, &script, "update-ref", "--stdin"); err != nil {
		return fmt.Errorf("delete turn snapshots: %w", err)
	}
	return nil
}

// ReapTurnSnapshots deletes every turn snapshot ref of chatSID in dir.
func ReapTurnSnapshots(ctx context.Context, dir, chatSID string) error {
	return DeleteTurnSnapshots(ctx, dir, chatSID, 0, "")
}

// --- diffs and files ----------------------------------------------------------------

// objectName is a full object name (SHA-1 or SHA-256).
var objectName = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ValidObjectName reports whether s is a full lower-case object name.
func ValidObjectName(s string) bool { return objectName.MatchString(s) }

// FileStatus is how a file changed between two snapshots.
type FileStatus string

const (
	FileAdded       FileStatus = "added"
	FileModified    FileStatus = "modified"
	FileDeleted     FileStatus = "deleted"
	FileRenamed     FileStatus = "renamed"
	FileCopied      FileStatus = "copied"
	FileTypeChanged FileStatus = "type_changed"
)

// FileChange is one changed file. OldPath is set for a rename or copy; the blobs are ""
// on the side that has no file.
type FileChange struct {
	Path       string     `json:"path"`
	OldPath    string     `json:"old_path,omitempty"`
	Status     FileStatus `json:"status"`
	OldBlob    string     `json:"old_blob,omitempty"`
	NewBlob    string     `json:"new_blob,omitempty"`
	OldMode    string     `json:"old_mode,omitempty"`
	NewMode    string     `json:"new_mode,omitempty"`
	Insertions int        `json:"insertions"`
	Deletions  int        `json:"deletions"`
	Binary     bool       `json:"binary,omitzero"`
}

// DiffStats totals a diff.
type DiffStats struct {
	FilesChanged int `json:"files_changed"`
	Insertions   int `json:"insertions"`
	Deletions    int `json:"deletions"`
}

// SnapshotDiff is what changed between two commits.
type SnapshotDiff struct {
	Files []FileChange `json:"files"`
	Stats DiffStats    `json:"stats"`
}

// DiffSnapshots lists what changed from commit from ("": the empty tree) to commit to
// in the repository dir (a checkout or a bare repo): each file with its status (renames
// detected), blobs, modes and line counts (git diff --raw and --numstat).
func DiffSnapshots(ctx context.Context, dir, from, to string) (SnapshotDiff, error) {
	if !ValidObjectName(to) || (from != "" && !ValidObjectName(from)) {
		return SnapshotDiff{}, fmt.Errorf("invalid commits %q..%q", from, to)
	}
	if from == "" {
		empty, err := gitIn(ctx, dir, nil, strings.NewReader(""), "hash-object", "-t", "tree", "--stdin")
		if err != nil {
			return SnapshotDiff{}, err
		}
		from = empty
	}
	raw, err := runGitRaw(ctx, dir, "diff", "--raw", "-z", "-M", "--no-abbrev", "--no-ext-diff", "--no-textconv", from, to, "--")
	if err != nil {
		return SnapshotDiff{}, err
	}
	num, err := runGitRaw(ctx, dir, "diff", "--numstat", "-z", "-M", "--no-ext-diff", "--no-textconv", from, to, "--")
	if err != nil {
		return SnapshotDiff{}, err
	}
	files, err := parseRawDiff(raw)
	if err != nil {
		return SnapshotDiff{}, err
	}
	counts := parseNumstat(num)
	out := SnapshotDiff{Files: files}
	for i := range out.Files {
		f := &out.Files[i]
		if c, ok := counts[f.Path]; ok {
			f.Insertions, f.Deletions, f.Binary = c.ins, c.del, c.binary
		}
		out.Stats.Insertions += f.Insertions
		out.Stats.Deletions += f.Deletions
	}
	out.Stats.FilesChanged = len(out.Files)
	return out, nil
}

// parseRawDiff parses `git diff --raw -z` output.
func parseRawDiff(out string) ([]FileChange, error) {
	fields := strings.Split(out, "\x00")
	var files []FileChange
	for i := 0; i < len(fields); i++ {
		meta := fields[i]
		if meta == "" {
			continue
		}
		parts := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(parts) < 5 || i+1 >= len(fields) {
			return nil, fmt.Errorf("unexpected diff line %q", meta)
		}
		f := FileChange{OldMode: parts[0], NewMode: parts[1], OldBlob: parts[2], NewBlob: parts[3]}
		code := parts[4]
		i++
		f.Path = fields[i]
		switch code[0] {
		case 'A':
			f.Status = FileAdded
		case 'D':
			f.Status = FileDeleted
		case 'T':
			f.Status = FileTypeChanged
		case 'R', 'C':
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("unexpected diff line %q", meta)
			}
			f.Status = FileRenamed
			if code[0] == 'C' {
				f.Status = FileCopied
			}
			f.OldPath = f.Path
			i++
			f.Path = fields[i]
		default:
			f.Status = FileModified
		}
		if strings.Trim(f.OldBlob, "0") == "" {
			f.OldBlob, f.OldMode = "", ""
		}
		if strings.Trim(f.NewBlob, "0") == "" {
			f.NewBlob, f.NewMode = "", ""
		}
		files = append(files, f)
	}
	return files, nil
}

type lineCounts struct {
	ins, del int
	binary   bool
}

// parseNumstat parses `git diff --numstat -z` output, by the file's (new) path.
func parseNumstat(out string) map[string]lineCounts {
	counts := map[string]lineCounts{}
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		parts := strings.SplitN(fields[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		var c lineCounts
		if parts[0] == "-" && parts[1] == "-" {
			c.binary = true
		} else {
			c.ins, _ = strconv.Atoi(parts[0]) //nolint:errcheck // numstat prints a number or "-"
			c.del, _ = strconv.Atoi(parts[1]) //nolint:errcheck // numstat prints a number or "-"
		}
		path := parts[2]
		if path == "" && i+2 < len(fields) {
			// A rename: the old path, then the new.
			path = fields[i+2]
			i += 2
		}
		counts[path] = c
	}
	return counts
}

// ValidSnapshotPath reports whether p can name a file in a commit: a relative path with
// '/' separators, no empty, "." or ".." segment, no backslash or control character.
func ValidSnapshotPath(p string) bool {
	if p == "" || len(p) > 4096 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// FileAt is a file as a commit has it.
type FileAt struct {
	// Exists: the commit has a file (a blob) at the path.
	Exists bool   `json:"exists"`
	Blob   string `json:"blob,omitempty"`
	Size   int64  `json:"size"`
	// Binary: the file's first 8000 bytes hold a NUL byte (git's own test).
	Binary bool `json:"binary,omitzero"`
	// Truncated: Data holds only the first maxBytes bytes.
	Truncated bool   `json:"truncated,omitzero"`
	Data      []byte `json:"-"`
}

// ReadFileAtCommit reads the file path of commit in the repository dir, at most maxBytes
// of it (0: all). A path the commit does not have is Exists false, not an error.
func ReadFileAtCommit(ctx context.Context, dir, commit, path string, maxBytes int64) (FileAt, error) {
	if !ValidObjectName(commit) {
		return FileAt{}, fmt.Errorf("invalid commit %q", commit)
	}
	if !ValidSnapshotPath(path) {
		return FileAt{}, fmt.Errorf("invalid path %q", path)
	}
	info, err := gitIn(ctx, dir, nil, strings.NewReader(commit+":"+path+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize)")
	if err != nil {
		return FileAt{}, err
	}
	parts := strings.Fields(info)
	if len(parts) != 3 || parts[1] != "blob" {
		return FileAt{}, nil // missing, or a directory or submodule there
	}
	f := FileAt{Exists: true, Blob: parts[0]}
	if f.Size, err = strconv.ParseInt(parts[2], 10, 64); err != nil {
		return FileAt{}, fmt.Errorf("read the size of %s: %w", path, err)
	}
	cmd := executil.CommandContext(ctx, "git", "-C", dir, "cat-file", "blob", f.Blob)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return FileAt{}, err
	}
	if err := cmd.Start(); err != nil {
		return FileAt{}, err
	}
	limit := f.Size
	if maxBytes > 0 && limit > maxBytes {
		limit, f.Truncated = maxBytes, true
	}
	f.Data = make([]byte, limit)
	_, rerr := io.ReadFull(stdout, f.Data)
	if f.Truncated {
		_ = cmd.Process.Kill() // the rest is not wanted
	}
	werr := cmd.Wait()
	if rerr != nil {
		return FileAt{}, fmt.Errorf("read %s: %w", path, rerr)
	}
	if werr != nil && !f.Truncated {
		return FileAt{}, fmt.Errorf("read %s: %w", path, werr)
	}
	f.Binary = bytes.IndexByte(f.Data[:min(len(f.Data), 8000)], 0) >= 0
	return f, nil
}

// --- revert ---------------------------------------------------------------------------

// RevertToSnapshot puts dir's working tree, index and HEAD back to a snapshot: target is
// a ref under refs/syre/ or a commit. For a snapshot commit HEAD goes back to its parent
// (the HEAD it was taken on), the working tree to its tree, and the index to HEAD (the
// changes are uncommitted again, as they were); for a clean snapshot HEAD and the tree go
// back to that commit. Untracked files that are not ignored are removed first. It
// refuses when the current branch is already merged into the default branch
// (checkCheckpointNotMerged): a merged branch is not rewritten.
func RevertToSnapshot(ctx context.Context, dir, target string) error {
	target = strings.TrimSpace(target)
	if !ValidObjectName(target) && !(strings.HasPrefix(target, "refs/syre/") && ValidRef(strings.TrimPrefix(target, "refs/"))) {
		return fmt.Errorf("invalid snapshot %q", target)
	}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return fmt.Errorf("directory is not a git repository: %s", dir)
	}
	targetSHA, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", target+"^{commit}")
	if err != nil || targetSHA == "" {
		return fmt.Errorf("%w: snapshot %s", ErrSnapshotMissing, target)
	}
	msg, err := runGit(ctx, dir, "log", "-1", "--format=%B", targetSHA)
	if err != nil {
		// Without the message a snapshot reads as a plain commit, and HEAD would be reset
		// onto the synthetic snapshot commit.
		return fmt.Errorf("read snapshot %s: %w", target, err)
	}
	snapshot := isSnapshotMessage(msg)
	baseHead := targetSHA
	if snapshot {
		if baseHead, err = runGit(ctx, dir, "rev-parse", "--verify", "--quiet", targetSHA+"^"); err != nil || baseHead == "" {
			return fmt.Errorf("snapshot %s has no parent", target)
		}
	}
	if err := checkCheckpointNotMerged(ctx, dir, baseHead); err != nil {
		return err
	}
	// The snapshot has no copy of the files it skipped: they stay as they are now
	// rather than be reset to HEAD's version or cleaned away.
	var kept *keptFiles
	if skipped := snapshotSkipped(msg); len(skipped) > 0 {
		if kept, err = setAside(ctx, dir, skipped); err != nil {
			return err
		}
	}
	err = revertTo(ctx, dir, targetSHA, baseHead, snapshot)
	if kept != nil {
		err = errors.Join(err, kept.restore())
	}
	return err
}

func revertTo(ctx context.Context, dir, targetSHA, baseHead string, snapshot bool) error {
	if _, err := runGit(ctx, dir, "reset", "--hard", baseHead); err != nil {
		return fmt.Errorf("reset to the snapshot's HEAD: %w", err)
	}
	if _, err := runGit(ctx, dir, "clean", "-fd"); err != nil {
		return fmt.Errorf("remove later untracked files: %w", err)
	}
	if !snapshot {
		return nil
	}
	// Apply the snapshot's tree to the working tree and keep HEAD and the index clean.
	if _, err := runGit(ctx, dir, "read-tree", "--reset", "-u", targetSHA); err != nil {
		return fmt.Errorf("restore the snapshot's tree: %w", err)
	}
	if _, err := runGit(ctx, dir, "reset", "--mixed", "--quiet", baseHead); err != nil {
		return fmt.Errorf("restore the index to the snapshot's HEAD: %w", err)
	}
	return nil
}

// snapshotSkipped are the paths a snapshot commit's message names as skipped; a line
// that is not a quoted local path is ignored (a bundle may come from another machine).
func snapshotSkipped(msg string) []string {
	var paths []string
	for line := range strings.SplitSeq(msg, "\n") {
		q, ok := strings.CutPrefix(line, skippedTrailer)
		if !ok {
			continue
		}
		p, err := strconv.Unquote(q)
		if err != nil || p == "" || !filepath.IsLocal(filepath.FromSlash(p)) {
			continue
		}
		paths = append(paths, p)
	}
	return paths
}

// keptFiles are files moved out of a checkout's working tree for a revert, to be put
// back after it.
type keptFiles struct {
	root, stash string
	paths       []string // relative to root, slash-separated; each one moved into stash
}

// setAside moves the files at paths (relative to dir's top level) that exist into a
// directory in the repository's git dir, on the same filesystem, so a reset and a clean
// cannot touch them.
func setAside(ctx context.Context, dir string, paths []string) (*keptFiles, error) {
	root, err := runGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	gitDir, err := runGit(ctx, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	stash, err := os.MkdirTemp(gitDir, "syre-revert-keep-")
	if err != nil {
		return nil, fmt.Errorf("make room for the files the snapshot skipped: %w", err)
	}
	k := &keptFiles{root: root, stash: stash}
	for i, p := range paths {
		src := filepath.Join(root, filepath.FromSlash(p))
		if st, err := os.Lstat(src); err != nil || !st.Mode().IsRegular() {
			continue
		}
		if err := os.Rename(src, filepath.Join(stash, strconv.Itoa(i))); err != nil {
			return nil, errors.Join(fmt.Errorf("set aside %s: %w", p, err), k.restore())
		}
		k.paths = append(k.paths, p)
	}
	return k, nil
}

// restore puts the set-aside files back over whatever the revert left at their paths.
func (k *keptFiles) restore() error {
	var errs []error
	for i, p := range k.paths {
		dst := filepath.Join(k.root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.Rename(filepath.Join(k.stash, strconv.Itoa(i)), dst); err != nil {
			errs = append(errs, fmt.Errorf("put back %s (it is in %s): %w", p, k.stash, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return os.RemoveAll(k.stash)
}

// ErrSnapshotMissing: the repository does not have the snapshot's commit.
var ErrSnapshotMissing = errors.New("the snapshot is not in this repository")

// IsSnapshotCommit reports whether commit is a snapshot commit (of a dirty tree) rather
// than a real one.
func IsSnapshotCommit(ctx context.Context, dir, commit string) (bool, error) {
	msg, err := runGit(ctx, dir, "log", "-1", "--format=%B", commit)
	if err != nil {
		return false, err
	}
	return isSnapshotMessage(msg), nil
}

func isSnapshotMessage(msg string) bool {
	return strings.HasPrefix(strings.TrimSpace(msg), snapshotCommitPrefix)
}

// CheckoutSnapshot makes a new checkout of the repository repoRoot at path
// (CreateCheckout), on a new branch at the snapshot's HEAD, with the snapshot's working
// tree: a snapshot commit's changes are uncommitted in it, as they were where it was
// taken. The snapshot's objects must be in repoRoot already.
func CheckoutSnapshot(ctx context.Context, repoRoot, path, branch, target string) error {
	if !ValidObjectName(target) {
		return fmt.Errorf("invalid snapshot %q", target)
	}
	if !ValidRef("heads/" + branch) {
		return fmt.Errorf("invalid branch %q", branch)
	}
	if _, err := runGit(ctx, repoRoot, "cat-file", "-e", target+"^{commit}"); err != nil {
		return fmt.Errorf("%w: %s", ErrSnapshotMissing, target)
	}
	snapshot, err := IsSnapshotCommit(ctx, repoRoot, target)
	if err != nil {
		return err
	}
	base := target
	if snapshot {
		if base, err = runGit(ctx, repoRoot, "rev-parse", "--verify", target+"^"); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s exists already", path)
	}
	if _, err := CreateCheckout(ctx, CheckoutSpec{Source: repoRoot, Path: path, Branch: branch, Commit: base}); err != nil {
		return err
	}
	if !snapshot {
		return nil
	}
	// The clone has every object of repoRoot (its object store is copied whole).
	if _, err := runGit(ctx, path, "read-tree", "--reset", "-u", target); err != nil {
		return errors.Join(fmt.Errorf("restore the snapshot's tree: %w", err), removeTree(path))
	}
	if _, err := runGit(ctx, path, "reset", "--mixed", "--quiet", base); err != nil {
		return errors.Join(fmt.Errorf("restore the index to the snapshot's HEAD: %w", err), removeTree(path))
	}
	return nil
}

// ErrCheckoutInTheWay: a folder where a snapshot's checkout should go cannot take it (not a
// checkout Syre made of the same repository, on another branch, or its branch has commits
// the snapshot lacks).
var ErrCheckoutInTheWay = errors.New("the checkout's place is taken")

// ReuseCheckoutForSnapshot moves Syre's checkout at path (a clone of repoRoot, made by an
// earlier run of the same work on this machine) to the snapshot target on branch, as
// CheckoutSnapshot would have made it: what the checkout had uncommitted is stashed first
// with stashMsg (returned when there was any), the snapshot's commits are fetched from
// repoRoot through syre-local, the branch is moved to the snapshot's HEAD (never over
// commits it lacks) and the snapshot's uncommitted work is restored.
func ReuseCheckoutForSnapshot(ctx context.Context, repoRoot, path, branch, target, stashMsg string) (string, error) {
	if !ValidObjectName(target) {
		return "", fmt.Errorf("invalid snapshot %q", target)
	}
	if !ValidRef("heads/" + branch) {
		return "", fmt.Errorf("invalid branch %q", branch)
	}
	top, ok := IsGitRepo(ctx, path)
	if !ok || !sameDir(top, path) {
		return "", fmt.Errorf("%w: %s is not a checkout", ErrCheckoutInTheWay, path)
	}
	if src := CheckoutSource(ctx, path); src == "" || !sameDir(src, repoRoot) {
		return "", fmt.Errorf("%w: %s is a checkout of another repository", ErrCheckoutInTheWay, path)
	}
	if on, _ := runGit(ctx, path, "symbolic-ref", "-q", "--short", "HEAD"); on != "" && on != branch { //nolint:errcheck // detached: no branch
		return "", fmt.Errorf("%w: %s is on branch %s, not %s", ErrCheckoutInTheWay, path, on, branch)
	}
	snapshot, err := IsSnapshotCommit(ctx, repoRoot, target)
	if err != nil {
		return "", err
	}
	base := target
	if snapshot {
		if base, err = runGit(ctx, repoRoot, "rev-parse", "--verify", target+"^"); err != nil {
			return "", err
		}
	}
	stashed := ""
	status, err := runGit(ctx, path, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	if status != "" {
		if _, err := runGit(ctx, path, "stash", "push", "-q", "--include-untracked", "-m", stashMsg); err != nil {
			return "", fmt.Errorf("stash what %s had uncommitted: %w", path, err)
		}
		stashed = stashMsg
	}
	// The snapshot is fetched by a ref (a commit no ref of repoRoot names is not served),
	// which goes again on both sides.
	ref := "refs/syre/reuse/" + target
	if err := setRef(ctx, repoRoot, ref, target); err != nil {
		return stashed, err
	}
	_, ferr := runGit(ctx, path, "fetch", "-q", "--no-tags", "--no-write-fetch-head", LocalRemote, "+"+ref+":"+ref)
	cleanup := context.WithoutCancel(ctx)
	_, _ = runGit(cleanup, repoRoot, "update-ref", "-d", ref) //nolint:errcheck // a leftover private ref is harmless
	_, _ = runGit(cleanup, path, "update-ref", "-d", ref)     //nolint:errcheck // a leftover private ref is harmless
	if ferr != nil {
		return stashed, fmt.Errorf("fetch the snapshot into %s: %w", path, ferr)
	}
	if cur, _ := runGit(ctx, path, "rev-parse", "--verify", "-q", "refs/heads/"+branch); cur != "" && cur != base { //nolint:errcheck // no such branch yet
		if _, err := runGit(ctx, path, "merge-base", "--is-ancestor", cur, base); err != nil {
			return stashed, fmt.Errorf("%w: branch %s in %s has commits the snapshot lacks; it was left alone", ErrCheckoutInTheWay, branch, path)
		}
	}
	if _, err := runGit(ctx, path, "checkout", "-q", "--no-track", "-B", branch, base); err != nil {
		return stashed, err
	}
	if _, err := runGit(ctx, path, "reset", "-q", "--hard", base); err != nil {
		return stashed, err
	}
	if !snapshot {
		return stashed, nil
	}
	if _, err := runGit(ctx, path, "read-tree", "--reset", "-u", target); err != nil {
		return stashed, fmt.Errorf("restore the snapshot's tree: %w", err)
	}
	if _, err := runGit(ctx, path, "reset", "--mixed", "--quiet", base); err != nil {
		return stashed, fmt.Errorf("restore the index to the snapshot's HEAD: %w", err)
	}
	return stashed, nil
}

// --- bundles --------------------------------------------------------------------------

// ResolveRef is the object a ref under refs/syre/ names in the repository dir.
func ResolveRef(ctx context.Context, dir, ref string) (string, error) {
	if !strings.HasPrefix(ref, "refs/syre/") || !ValidRef(strings.TrimPrefix(ref, "refs/")) {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	return runGit(ctx, dir, "rev-parse", "--verify", "--quiet", ref)
}

// SetSnapshotRefs points refs under refs/syre/ at objects in one transaction (a shadow
// repo's turn refs, once their objects are in).
func SetSnapshotRefs(ctx context.Context, dir string, refs map[string]string) error {
	var script bytes.Buffer
	for ref, sha := range refs {
		if !strings.HasPrefix(ref, "refs/syre/") || !ValidRef(strings.TrimPrefix(ref, "refs/")) || !ValidObjectName(sha) {
			return fmt.Errorf("invalid ref %q %q", ref, sha)
		}
		script.WriteString("update " + ref + " " + sha + "\n")
	}
	if script.Len() == 0 {
		return nil
	}
	_, err := gitIn(ctx, dir, nil, &script, "update-ref", "--stdin")
	return err
}

// RecentTurnTips are the objects of the n most recently committed turn refs of the
// repository dir (what a shadow repo tells a machine it has).
func RecentTurnTips(ctx context.Context, dir string, n int) ([]string, error) {
	out, err := runGit(ctx, dir, "for-each-ref", "--sort=-committerdate", "--count="+strconv.Itoa(n), "--format=%(objectname)", TurnSnapshotRefPrefix)
	if err != nil {
		return nil, err
	}
	var tips []string
	for line := range strings.SplitSeq(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			tips = append(tips, line)
		}
	}
	return tips, nil
}

// GitDir reports whether dir is a repository (a checkout or a bare repo).
func GitDir(ctx context.Context, dir string) bool {
	_, err := runGit(ctx, dir, "rev-parse", "--git-dir")
	return err == nil
}

// InitRepo makes an empty repository at dir (a fork's checkout of a repo the machine has
// no copy of: the snapshot's bundle brings its history).
func InitRepo(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_, err := runGit(ctx, dir, "init", "-q")
	return err
}

// ErrBundlePrerequisite: the repository lacks a commit the bundle assumes.
var ErrBundlePrerequisite = errors.New("the repository lacks a commit the bundle needs")

// HaveObjects keeps the object names of shas that the repository dir has.
func HaveObjects(ctx context.Context, dir string, shas []string) ([]string, error) {
	var in bytes.Buffer
	for _, s := range shas {
		if ValidObjectName(s) {
			in.WriteString(s + "\n")
		}
	}
	if in.Len() == 0 {
		return nil, nil
	}
	out, err := gitIn(ctx, dir, nil, &in, "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	var have []string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasSuffix(line, " missing") {
			have = append(have, line)
		}
	}
	return have, nil
}

// WriteSnapshotBundle writes a bundle of refs (under refs/syre/) of the repository dir to
// file, without what is reachable from have (commits the receiver has; the ones dir
// lacks are ignored). It reports false, writing nothing, when the receiver has
// everything: it then only has to point its refs.
func WriteSnapshotBundle(ctx context.Context, dir, file string, refs, have []string) (bool, error) {
	if len(refs) == 0 {
		return false, nil
	}
	for _, r := range refs {
		if !strings.HasPrefix(r, "refs/syre/") || !ValidRef(strings.TrimPrefix(r, "refs/")) {
			return false, fmt.Errorf("invalid ref %q", r)
		}
	}
	have, err := HaveObjects(ctx, dir, have)
	if err != nil {
		return false, err
	}
	revs := func() *bytes.Buffer {
		var b bytes.Buffer
		for _, r := range refs {
			b.WriteString(r + "\n")
		}
		for _, h := range have {
			b.WriteString("^" + h + "\n")
		}
		return &b
	}
	out, err := gitIn(ctx, dir, nil, revs(), "rev-list", "--objects", "--max-count=1", "--stdin")
	if err != nil {
		return false, err
	}
	if out == "" {
		return false, nil
	}
	if _, err := gitIn(ctx, dir, nil, revs(), "bundle", "create", "--quiet", file, "--stdin"); err != nil {
		_ = os.Remove(file) // a half-written bundle is no bundle
		return false, err
	}
	return true, nil
}

// FetchSnapshotBundle checks the bundle file against the repository dir (ErrBundlePrerequisite
// when dir lacks a commit it assumes) and fetches its refs under refs/syre/ into dir.
func FetchSnapshotBundle(ctx context.Context, dir, file string) error {
	if _, err := gitIn(ctx, dir, nil, nil, "bundle", "verify", file); err != nil {
		if strings.Contains(err.Error(), "prerequisite") || strings.Contains(err.Error(), "lacks these") {
			return fmt.Errorf("%w: %w", ErrBundlePrerequisite, err)
		}
		return err
	}
	if _, err := gitIn(ctx, dir, nil, nil, "fetch", "--quiet", "--no-write-fetch-head", "--no-tags", file, "+refs/syre/*:refs/syre/*"); err != nil {
		return err
	}
	return nil
}
