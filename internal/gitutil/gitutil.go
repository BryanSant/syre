package gitutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"path/filepath"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

var (
	ErrWorkdirNotAllowed = errors.New("workdir is outside allowed roots")
	ErrWorkdirInvalid    = errors.New("workdir does not exist or is not a directory")
)

// ValidateWorkdir verifies that workdir exists and is a directory.
// If allowedRoots is non-empty (opt-in sandboxing), it verifies using symlink-resolved paths
// that workdir is contained within at least one allowed root.
// EnsureHomeWorkdir creates a missing home-relative workdir ("~/src", "~/a/b") when it
// lies inside the allowed roots (any root when there are none). Anything else (absolute,
// "..", not under home) is left for ValidateWorkdir to judge (SYR-W3SVZ).
func EnsureHomeWorkdir(workdir string, allowedRoots []string) error {
	workdir = strings.TrimSpace(workdir)
	if !strings.HasPrefix(workdir, "~/") {
		return nil
	}
	rel := filepath.Clean(filepath.FromSlash(workdir[2:]))
	if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.VolumeName(rel) != "" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil //nolint:nilerr // no home directory: nothing to create
	}
	target := filepath.Join(home, rel)
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	if len(allowedRoots) > 0 {
		inside := false
		for _, root := range allowedRoots {
			root = strings.TrimSpace(root)
			if root == "" {
				continue
			}
			absRoot, err := filepath.Abs(ExpandHome(root))
			if err != nil {
				continue
			}
			if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
				absRoot = resolved
			}
			resolvedHome := home
			if r, err := filepath.EvalSymlinks(home); err == nil {
				resolvedHome = r
			}
			if r, err := filepath.Rel(absRoot, filepath.Join(resolvedHome, rel)); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator)) {
				inside = true
				break
			}
		}
		if !inside {
			return nil
		}
	}
	return os.MkdirAll(target, 0o755)
}

func ValidateWorkdir(workdir string, allowedRoots []string) (string, error) {
	workdir = strings.TrimSpace(workdir)
	if workdir == "" {
		return "", fmt.Errorf("%w: empty path", ErrWorkdirInvalid)
	}
	if workdir == "~" || strings.HasPrefix(workdir, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if workdir == "~" {
				workdir = home
			} else {
				workdir = filepath.Join(home, workdir[2:])
			}
		}
	}
	absDir, err := filepath.Abs(workdir)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrWorkdirInvalid, err)
	}
	info, err := os.Stat(absDir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrWorkdirInvalid, absDir)
	}
	resolved, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrWorkdirInvalid, err)
	}
	if isWSL() && isWSLWindowsMount(resolved) {
		return "", fmt.Errorf("%w: %w: %s (use a native Linux filesystem path on WSL, e.g. ~/src)", ErrWorkdirInvalid, ErrWSLWindowsMount, resolved)
	}

	if len(allowedRoots) == 0 {
		return resolved, nil
	}

	for _, root := range allowedRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		resolvedRoot, err := filepath.EvalSymlinks(absRoot)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(resolvedRoot, resolved)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
			return resolved, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrWorkdirNotAllowed, resolved)
}

// quietGit keeps git from starting its own maintenance (gc, repack, prune) in the
// background after a command: a detached job rewriting objects/ while Syre clones
// or reads the same repository makes those fail at random. Syre's repositories are
// short-lived or kept by the hub, and nothing needs git to tidy them on its own.
var quietGit = []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}

func runGitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := executil.CommandContext(ctx, "git", slices.Concat(quietGit, []string{"-C", dir}, args)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGitRaw(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Fallback identity for commits Syre makes itself (stack merges, delivery rebases and
// merges) on machines where git has no user.name/user.email configured.
const (
	fallbackGitName  = "Syre"
	fallbackGitEmail = "syre@localhost"
)

// runGitAs runs a git command that may create commits. When dir's git has no identity
// configured it supplies Syre's fallback, so a missing global identity can't make a
// merge or rebase fail (or hide a real conflict behind an identity error).
func runGitAs(ctx context.Context, dir string, args ...string) (string, error) {
	var pre []string
	if v, err := runGit(ctx, dir, "config", "--get", "user.name"); err != nil || v == "" {
		pre = append(pre, "-c", "user.name="+fallbackGitName)
	}
	if v, err := runGit(ctx, dir, "config", "--get", "user.email"); err != nil || v == "" {
		pre = append(pre, "-c", "user.email="+fallbackGitEmail)
	}
	return runGit(ctx, dir, append(pre, args...)...)
}

// IsGitRepo checks if dir is inside a git repository and returns the repository top-level root.
func IsGitRepo(ctx context.Context, dir string) (string, bool) {
	out, err := runGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || out == "" {
		return "", false
	}
	return out, true
}

// CurrentBranch is the branch checked out in dir ("" when HEAD is detached, or dir is no
// repository).
func CurrentBranch(ctx context.Context, dir string) string {
	br, err := runGit(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return br
}

// ErrNoCommits is CurrentSHA's error for a repository whose HEAD has no commit yet.
var ErrNoCommits = errors.New("the repository has no commits yet")

// CurrentSHA returns HEAD's full commit hash. Its error is ErrNoCommits for a repository
// with no commits yet; any other failure (not a repository, git missing, a broken
// repository) is returned as it is.
func CurrentSHA(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err == nil {
		return out, nil
	}
	// rev-parse fails the same way for an unborn HEAD and for a broken one: an unborn
	// HEAD is a symbolic ref to a branch that does not exist yet.
	if _, gdErr := runGit(ctx, dir, "rev-parse", "--git-dir"); gdErr == nil {
		if ref, symErr := runGit(ctx, dir, "symbolic-ref", "-q", "HEAD"); symErr == nil && ref != "" {
			if _, refErr := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", ref); refErr != nil {
				return "", ErrNoCommits
			}
		}
	}
	return "", fmt.Errorf("read HEAD of %s: %w", dir, err)
}

// baseSHAOf is CurrentSHA for a checkout's base: "" for a repository with no commits.
func baseSHAOf(ctx context.Context, dir string) (string, error) {
	sha, err := CurrentSHA(ctx, dir)
	if errors.Is(err, ErrNoCommits) {
		return "", nil
	}
	return sha, err
}

// ErrInvalidPathSegment is returned when a name (an issue or task sid, a repo name) cannot
// be one directory of a path.
var ErrInvalidPathSegment = errors.New("invalid path segment")

// ValidatePathSegment verifies that name is a single plain directory name (no slashes,
// colons, or "." / "..") safe to join under a parent directory.
func ValidatePathSegment(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:`) || filepath.Base(name) != name {
		return fmt.Errorf("%w: %q", ErrInvalidPathSegment, name)
	}
	return nil
}

// CloneOptions tune CloneRepoWith.
type CloneOptions struct {
	// CredentialHelper, when set, is the clone's only credential helper (its own
	// credential.helper, after an empty one that drops the user's), for the clone and
	// every fetch and push in it: `syred git-credential` for a repo the hub hosts.
	CredentialHelper string
}

// CloneRepoWith clones remoteURL into destDir like CloneRepo, configured by o. A clone
// already there gets remoteURL as its origin (the hub's address or the repo's name
// changed since) and o's helper, then a best-effort fetch.
func CloneRepoWith(ctx context.Context, remoteURL, destDir string, o CloneOptions) error {
	if strings.TrimSpace(remoteURL) == "" {
		return fmt.Errorf("remote_url is required to clone")
	}
	configure := func() error {
		if h := o.CredentialHelper; h != "" {
			// Unset fails when there is none to unset: that is the state wanted.
			_, _ = runGit(ctx, destDir, "config", "--local", "--unset-all", "credential.helper") //nolint:errcheck // nothing to unset is fine
			for _, v := range []string{"", h} {
				if _, err := runGit(ctx, destDir, "config", "--local", "--add", "credential.helper", v); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if _, ok := IsGitRepo(ctx, destDir); ok {
		if cur, err := runGit(ctx, destDir, "remote", "get-url", "origin"); err != nil || cur != remoteURL {
			if _, err := runGit(ctx, destDir, "remote", "set-url", "origin", remoteURL); err != nil {
				return err
			}
		}
		if err := configure(); err != nil {
			return err
		}
		_, _ = runGit(ctx, destDir, "fetch", "--all", "--prune") //nolint:errcheck // best effort, as CloneRepo: work at the commit fetches what it needs
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destDir), 0o755); err != nil {
		return fmt.Errorf("create clone parent: %w", err)
	}
	var args []string
	if h := o.CredentialHelper; h != "" {
		// For the clone itself; configure keeps it in the clone after.
		args = append(args, "-c", "credential.helper=", "-c", "credential.helper="+h)
	}
	cmd := executil.CommandContext(ctx, "git", append(args, "clone", "--", remoteURL, destDir)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git clone %s: %s", remoteURL, msg)
	}
	return configure()
}

// CloneRepo clones remoteURL into destDir (creating parent directories as needed).
// If destDir is already a git repository, it performs a best-effort fetch instead.
func CloneRepo(ctx context.Context, remoteURL, destDir string) error {
	if strings.TrimSpace(remoteURL) == "" {
		return fmt.Errorf("remote_url is required to clone")
	}
	if _, ok := IsGitRepo(ctx, destDir); ok {
		// Best effort, as CloneRepoWith: work at a commit fetches what it needs, and says
		// so when it cannot.
		_, _ = runGit(ctx, destDir, "fetch", "--all", "--prune")
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destDir), 0o755); err != nil {
		return fmt.Errorf("create clone parent: %w", err)
	}
	cmd := executil.CommandContext(ctx, "git", "clone", remoteURL, destDir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git clone %s: %s", remoteURL, msg)
	}
	return nil
}

// StackConflictError is returned when stacking multiple blocker branches onto a
// dependent issue's checkout hits a git merge conflict.
type StackConflictError struct {
	RepoName string
	Branch   string
	Files    []string
}

func (e *StackConflictError) Error() string {
	repo := strings.TrimSpace(e.RepoName)
	if repo == "" {
		repo = "repo"
	}
	if len(e.Files) > 0 {
		return fmt.Sprintf("merge conflict stacking %s in %s: %s", e.Branch, repo, strings.Join(e.Files, ", "))
	}
	return fmt.Sprintf("merge conflict stacking %s in %s", e.Branch, repo)
}

// QuestionText formats the conflict as an actionable awaiting_decision digest question.
func (e *StackConflictError) QuestionText() string {
	repo := strings.TrimSpace(e.RepoName)
	if repo == "" {
		repo = "the repository"
	}
	if len(e.Files) > 0 {
		return fmt.Sprintf("Merge conflict while stacking blocker branch %s in %s. Conflicting files: %s. Resolve the conflict or merge the blocker branch into base before requeuing.", e.Branch, repo, strings.Join(e.Files, ", "))
	}
	return fmt.Sprintf("Merge conflict while stacking blocker branch %s in %s. Resolve the conflict or merge the blocker branch into base before requeuing.", e.Branch, repo)
}

// CaptureSummary inspects git status, diff --stat, and commits since baseSHA.
func CaptureSummary(ctx context.Context, dir, baseSHA string) (*protocol.GitSummary, error) {
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return nil, nil
	}

	summary := &protocol.GitSummary{
		BaseSHA: baseSHA,
	}

	headSHA, err := baseSHAOf(ctx, dir)
	if err != nil {
		return nil, err
	}
	summary.HeadSHA = headSHA

	if statusOut, err := runGit(ctx, dir, "status", "--short"); err == nil && statusOut != "" {
		for _, line := range strings.Split(statusOut, "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				summary.DirtyFiles = append(summary.DirtyFiles, trimmed)
			}
		}
	}

	if baseSHA != "" {
		if diffStat, err := runGit(ctx, dir, "diff", "--stat", baseSHA); err == nil {
			summary.DiffStat = diffStat
		}
		if commitsOut, err := runGit(ctx, dir, "log", "--oneline", baseSHA+"..HEAD"); err == nil && commitsOut != "" {
			for _, line := range strings.Split(commitsOut, "\n") {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					summary.Commits = append(summary.Commits, trimmed)
				}
			}
		}
	} else {
		if diffStat, err := runGit(ctx, dir, "diff", "--stat"); err == nil {
			summary.DiffStat = diffStat
		}
	}

	return summary, nil
}

// InspectWorkingTree returns live branch, uncommitted files (+N/-M), per-file unified diffs,
// and recent commits for a working directory on a worker node.
func InspectWorkingTree(ctx context.Context, dir string) (*protocol.GitInspectResult, error) {
	res := &protocol.GitInspectResult{
		EffectiveDir:      dir,
		Files:             []protocol.GitChangedFile{},
		IsManagedCheckout: IsManagedCheckout(ctx, dir),
	}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return res, nil
	}
	res.IsGitRepo = true

	if br, err := runGit(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		res.Branch = br
	}

	// Collect numstat for unstaged + staged changes. -z keeps paths verbatim (no C-quoting)
	// and reports renames as separate old/new fields instead of "a => b".
	stats := make(map[string]numstat)
	if out, err := runGitRaw(ctx, dir, "--literal-pathspecs", "diff", "--numstat", "-z"); err == nil {
		addNumstats(stats, ParseNumstatZ(out))
	}
	if out, err := runGitRaw(ctx, dir, "--literal-pathspecs", "diff", "--cached", "--numstat", "-z"); err == nil {
		addNumstats(stats, ParseNumstatZ(out))
	}

	rootResolved, rootErr := filepath.EvalSymlinks(dir)
	if rootErr != nil {
		rootResolved = dir
	}

	statusOut, err := runGitRaw(ctx, dir, "status", "--porcelain=v1", "-z", "-uall")
	if err == nil {
		const maxFiles = 60
		for _, entry := range ParsePorcelainZ(statusOut) {
			if len(res.Files) >= maxFiles {
				break
			}
			stCode := strings.TrimSpace(entry.Code)
			filePath := entry.Path

			s := stats[filePath]
			var diffText string
			if stCode == "??" {
				// Preview untracked regular text files as added lines (capped at 12 KB).
				// Symlinks and anything else that is not a regular file inside the repo are
				// never read, so a repo symlink to ~/.ssh/id_ed25519 cannot leak its target.
				if raw, ok := readUntrackedPreview(rootResolved, dir, filePath, 12*1024); ok && !bytes.ContainsRune(raw, 0) {
					fileLines := strings.Split(string(raw), "\n")
					s.add = len(fileLines)
					var b strings.Builder
					b.WriteString(fmt.Sprintf("--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", filePath, len(fileLines)))
					for _, fl := range fileLines {
						b.WriteString("+" + fl + "\n")
					}
					diffText = b.String()
				}
			} else {
				if dOut, dErr := runGit(ctx, dir, "--literal-pathspecs", "diff", "HEAD", "--", filePath); dErr == nil && dOut != "" {
					diffText = dOut
				} else if dOut, dErr := runGit(ctx, dir, "--literal-pathspecs", "diff", "--", filePath); dErr == nil {
					diffText = dOut
				}
				if len(diffText) > 16*1024 {
					diffText = diffText[:16*1024] + "\n... (diff truncated)"
				}
			}

			res.Added += s.add
			res.Deleted += s.del
			res.Files = append(res.Files, protocol.GitChangedFile{
				Path:    filePath,
				Status:  stCode,
				Added:   s.add,
				Deleted: s.del,
				Diff:    diffText,
			})
		}
	}

	if commitsOut, err := runGit(ctx, dir, "log", "-n", "8", "--oneline"); err == nil && commitsOut != "" {
		for _, line := range strings.Split(commitsOut, "\n") {
			if t := strings.TrimSpace(line); t != "" {
				res.Commits = append(res.Commits, t)
			}
		}
	}

	return res, nil
}

// PorcelainEntry is one record of `git status --porcelain=v1 -z`.
type PorcelainEntry struct {
	Code     string // two-character XY status
	Path     string // current path (the destination for renames/copies)
	OrigPath string // source path for renames/copies
}

// ParsePorcelainZ parses NUL-separated `git status --porcelain=v1 -z` output. Paths are
// verbatim (never C-quoted) and a rename/copy record is followed by its original path.
func ParsePorcelainZ(out string) []PorcelainEntry {
	fields := strings.Split(out, "\x00")
	var entries []PorcelainEntry
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 || f[2] != ' ' {
			// Empty trailing field or malformed record: skip it, never abort the rest.
			continue
		}
		e := PorcelainEntry{Code: f[:2], Path: f[3:]}
		if e.Code[0] == 'R' || e.Code[0] == 'C' || e.Code[1] == 'R' || e.Code[1] == 'C' {
			if i+1 < len(fields) {
				e.OrigPath = fields[i+1]
				i++
			}
		}
		entries = append(entries, e)
	}
	return entries
}

// NumstatEntry is one record of `git diff --numstat -z`.
type NumstatEntry struct {
	Added, Deleted int
	Path           string // destination path for renames
	OrigPath       string // source path for renames
	Binary         bool
}

// ParseNumstatZ parses `git diff --numstat -z` output. Ordinary records are
// "A\tD\tpath\0"; renames are "A\tD\t\0old\0new\0".
func ParseNumstatZ(out string) []NumstatEntry {
	fields := strings.Split(out, "\x00")
	var entries []NumstatEntry
	for i := 0; i < len(fields); i++ {
		parts := strings.SplitN(fields[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		e := NumstatEntry{}
		if parts[0] == "-" && parts[1] == "-" {
			e.Binary = true
		} else {
			e.Added, _ = strconv.Atoi(parts[0])
			e.Deleted, _ = strconv.Atoi(parts[1])
		}
		if parts[2] == "" {
			if i+2 >= len(fields) {
				break
			}
			e.OrigPath, e.Path = fields[i+1], fields[i+2]
			i += 2
		} else {
			e.Path = parts[2]
		}
		entries = append(entries, e)
	}
	return entries
}

type numstat struct{ add, del int }

func addNumstats(stats map[string]numstat, entries []NumstatEntry) {
	for _, e := range entries {
		cur := stats[e.Path]
		cur.add += e.Added
		cur.del += e.Deleted
		stats[e.Path] = cur
	}
}

// readUntrackedPreview returns up to limit bytes of an untracked file, but only when the
// path is a regular file (Lstat, so symlinks are never followed) whose parent directory
// resolves inside the repository root.
func readUntrackedPreview(rootResolved, dir, rel string, limit int64) ([]byte, bool) {
	full := filepath.Join(dir, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(full))
	if err != nil {
		return nil, false
	}
	if r, err := filepath.Rel(rootResolved, parent); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(os.PathSeparator)) {
		return nil, false
	}
	f, err := os.OpenFile(full, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	// Re-check the opened file is the same regular file (guards against a swap after Lstat).
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || !os.SameFile(st, info) {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, false
	}
	return raw, true
}

// OpenInside opens a regular file at rel under root. Absolute paths, ".." and
// symlinks (including a symlink directory that would leave root) are refused.
// The caller closes the file.
func OpenInside(root, rel string) (*os.File, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("path must be a relative file path")
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("path escapes the checkout")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	full := filepath.Join(rootAbs, rel)
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrWorkdirInvalid, rootAbs)
	}
	parentResolved, err := filepath.EvalSymlinks(filepath.Dir(full))
	if err != nil {
		return nil, fmt.Errorf("file not found")
	}
	relParent, err := filepath.Rel(rootResolved, parentResolved)
	if err != nil || relParent == ".." || strings.HasPrefix(relParent, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("path escapes the checkout")
	}
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file not found")
	}
	f, err := os.OpenFile(full, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return nil, fmt.Errorf("file not found")
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(st, info) {
		f.Close()
		return nil, fmt.Errorf("file not found")
	}
	return f, nil
}

// CommitChanges stages (if stageAll) and commits changes in dir with message.
func CommitChanges(ctx context.Context, dir, message string, stageAll bool) (*protocol.GitCommitResult, error) {
	if strings.TrimSpace(message) == "" {
		return &protocol.GitCommitResult{OK: false, Error: "commit message is required"}, nil
	}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return &protocol.GitCommitResult{OK: false, Error: "directory is not a git repository"}, nil
	}
	if stageAll {
		if _, err := runGit(ctx, dir, "add", "-A"); err != nil {
			return &protocol.GitCommitResult{OK: false, Error: err.Error()}, nil //nolint:nilerr // the failure is reported in the result
		}
	}
	out, err := runGitAs(ctx, dir, "commit", "-m", message)
	if err != nil {
		return &protocol.GitCommitResult{OK: false, Error: err.Error()}, nil //nolint:nilerr // the failure is reported in the result
	}
	sha, _ := runGit(ctx, dir, "rev-parse", "--short", "HEAD")
	return &protocol.GitCommitResult{
		OK:        true,
		CommitSHA: sha,
		Summary:   out,
	}, nil
}
