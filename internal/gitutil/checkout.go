package gitutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Checkouts Syre makes (docs/design/checkouts.md). Every working checkout is a local
// clone of the machine's own repository of the repo, the source: the user's checkout
// when the machine has one, else the machine's clone under <root>/.syre/clones. The
// clone hardlinks the source's object packs (git copies them when the work root is on
// another filesystem), so it costs next to nothing, survives a gc in the source, and
// works on every OS. It is a repository of its own: no branch is locked to it (the user
// can have the same branch checked out), its refs (the task branch, refs/syre/*
// snapshots and decision checkpoints) live and die with it, and delivery reaches the
// source through the syre-local remote without the network.

// LocalRemote is the remote every checkout Syre makes has back to its source.
const LocalRemote = "syre-local"

// ErrNotManagedCheckout: a path is not a checkout Syre made, so Syre does not remove it.
var ErrNotManagedCheckout = errors.New("not a checkout Syre made")

// CheckoutSpec says what CreateCheckout makes.
type CheckoutSpec struct {
	// Source is the repository the checkout is cloned from.
	Source string
	// Path is where the checkout goes; it must not exist.
	Path string
	// Branch is the branch the checkout is on ("" for a detached HEAD). When the source
	// has the branch, the checkout continues it. Else the branch starts at BaseBranch
	// (the source's branch, else its primary remote's, else the source's HEAD), on the
	// blocker branches in StackOn not yet merged into it: on the one blocker's commit, or
	// with two or more merged in, in order.
	Branch     string
	BaseBranch string
	StackOn    []string
	// Commit, when set, is exactly where the checkout starts (Branch is put on it); the
	// source's branch, BaseBranch and StackOn are not looked at.
	Commit string
}

// Checkout is a checkout CreateCheckout made.
type Checkout struct {
	Path, Source, Branch string
	// BaseSHA is the commit the checkout starts from (after stacking): "" for a
	// repository with no commits yet.
	BaseSHA string
}

// CreateCheckout clones s.Source into s.Path and checks out what s says. The clone keeps
// the source's remotes (URLs, push URLs, remote-tracking branches and default branch),
// its credential helpers, identity and line-ending settings, and gets LocalRemote
// pointing back at the source.
// On error nothing is left at s.Path. A conflict merging blocker branches is a
// *StackConflictError.
func CreateCheckout(ctx context.Context, s CheckoutSpec) (Checkout, error) {
	src := strings.TrimSpace(s.Source)
	if src == "" {
		return Checkout{}, errors.New("no repository to clone the checkout from")
	}
	if abs, err := filepath.Abs(src); err == nil {
		src = abs
	}
	path, err := filepath.Abs(s.Path)
	if err != nil {
		return Checkout{}, err
	}
	if s.Branch != "" && !ValidRef(s.Branch) {
		return Checkout{}, fmt.Errorf("invalid branch %q", s.Branch)
	}
	if s.Commit != "" && !ValidSHA(s.Commit) {
		return Checkout{}, fmt.Errorf("%q is not a commit id", s.Commit)
	}
	if _, err := os.Lstat(path); err == nil {
		return Checkout{}, fmt.Errorf("checkout path already exists: %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Checkout{}, fmt.Errorf("create the checkout's parent: %w", err)
	}
	// A path (not a file:// URL) is a local clone: objects are hardlinked, or copied when
	// the two are on different filesystems. An explicit --local would fail there instead.
	if _, err := runGit(ctx, filepath.Dir(path), "clone", "--quiet", "--no-checkout", "--origin", LocalRemote, "--", src, path); err != nil {
		return Checkout{}, errors.Join(fmt.Errorf("clone %s: %w", src, err), removeTree(path))
	}
	fail := func(err error) (Checkout, error) { return Checkout{}, errors.Join(err, removeTree(path)) }
	if err := mirrorSource(ctx, src, path); err != nil {
		return fail(fmt.Errorf("copy the remotes of %s: %w", src, err))
	}
	start, merges, err := checkoutStart(ctx, s, src, path)
	if err != nil {
		return fail(err)
	}
	switch {
	case s.Branch == "" && start == "":
		return fail(fmt.Errorf("%s has no commits to check out", src))
	case s.Branch == "":
		_, err = runGit(ctx, path, "checkout", "--quiet", "--detach", start)
	case start == "":
		// A repository with no commits yet: the branch is born with the first commit.
		_, err = runGit(ctx, path, "symbolic-ref", "HEAD", "refs/heads/"+s.Branch)
	default:
		_, err = runGit(ctx, path, "checkout", "--quiet", "--no-track", "-B", s.Branch, start)
	}
	if err != nil {
		return fail(fmt.Errorf("check out %s: %w", cmpOr(s.Branch, start), err))
	}
	for _, m := range merges {
		if _, err := runGitAs(ctx, path, "merge", "--no-edit", m.sha); err != nil {
			isConflict, files := conflictFiles(ctx, path)
			if isConflict {
				return fail(&StackConflictError{Branch: m.branch, Files: files})
			}
			return fail(fmt.Errorf("merge stack branch %s: %w", m.branch, err))
		}
	}
	base, err := baseSHAOf(ctx, path)
	if err != nil {
		return fail(err)
	}
	return Checkout{Path: path, Source: src, Branch: s.Branch, BaseSHA: base}, nil
}

// mirrorSource gives the clone at path the source's remotes (but LocalRemote), their
// remote-tracking branches and default branch (copied from the source: no network), and
// the source's own credential helpers, identity and line-ending settings, so fetches,
// pushes, commits and the files checked out behave as in the source. It runs before the
// work tree is checked out.
func mirrorSource(ctx context.Context, src, path string) error {
	out, err := runGit(ctx, src, "remote")
	if err != nil {
		return err
	}
	var refspecs, names []string
	for name := range strings.FieldsSeq(out) {
		if name == LocalRemote || strings.HasPrefix(name, "-") {
			continue
		}
		url, err := runGit(ctx, src, "remote", "get-url", name)
		if err != nil || url == "" {
			continue
		}
		if _, err := runGit(ctx, path, "remote", "add", name, url); err != nil {
			return err
		}
		for _, pu := range configValues(ctx, src, "remote."+name+".pushurl") {
			if _, err := runGit(ctx, path, "config", "--local", "--add", "remote."+name+".pushurl", pu); err != nil {
				return err
			}
		}
		names = append(names, name)
		refspecs = append(refspecs, "+refs/remotes/"+name+"/*:refs/remotes/"+name+"/*")
	}
	if len(refspecs) > 0 {
		args := append([]string{"fetch", "--quiet", "--no-tags", LocalRemote}, refspecs...)
		if _, err := runGit(ctx, path, args...); err != nil {
			return err
		}
		for _, name := range names {
			if head, err := runGit(ctx, src, "symbolic-ref", "-q", "refs/remotes/"+name+"/HEAD"); err == nil && head != "" {
				if _, err := runGit(ctx, path, "symbolic-ref", "refs/remotes/"+name+"/HEAD", head); err != nil {
					return err
				}
			}
		}
	}
	for _, key := range []string{"credential.helper", "user.name", "user.email", "core.autocrlf", "core.eol"} {
		for _, v := range configValues(ctx, src, key) {
			if _, err := runGit(ctx, path, "config", "--local", "--add", key, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// configValues are key's values in dir's own (local) config, in order; empty values
// (a credential.helper reset) included.
func configValues(ctx context.Context, dir, key string) []string {
	out, err := runGitRaw(ctx, dir, "config", "--local", "--null", "--get-all", key)
	if err != nil {
		return nil
	}
	vals := strings.Split(out, "\x00")
	return vals[:len(vals)-1] // each value ends with a NUL
}

type stackMerge struct{ branch, sha string }

// checkoutStart resolves where the checkout at path starts and the blocker branches to
// merge in after.
func checkoutStart(ctx context.Context, s CheckoutSpec, src, path string) (string, []stackMerge, error) {
	verify := func(rev string) string {
		out, err := runGit(ctx, path, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
		if err != nil {
			return ""
		}
		return out
	}
	if s.Commit != "" {
		sha := verify(s.Commit)
		if sha == "" {
			return "", nil, fmt.Errorf("commit %s is not in %s", s.Commit, src)
		}
		return sha, nil, nil
	}
	if s.Branch != "" {
		if sha := verify("refs/remotes/" + LocalRemote + "/" + s.Branch); sha != "" {
			return sha, nil, nil
		}
	}
	remote, _ := primaryRemote(ctx, path)
	base := ""
	if b := strings.TrimSpace(s.BaseBranch); b != "" {
		cands := []string{"refs/remotes/" + LocalRemote + "/" + b}
		if remote != "" {
			cands = append(cands, "refs/remotes/"+remote+"/"+b)
		}
		for _, c := range append(cands, b) {
			if base = verify(c); base != "" {
				break
			}
		}
	}
	if base == "" {
		base = verify("HEAD") // "" in a repository with no commits
	}
	var unmerged []stackMerge
	for _, raw := range s.StackOn {
		br := strings.TrimSpace(raw)
		if br == "" {
			continue
		}
		if !ValidRef(br) {
			return "", nil, fmt.Errorf("invalid stack branch %q", br)
		}
		sha, err := stackBranchSHA(ctx, s.Path, src, path, remote, br)
		if err != nil {
			return "", nil, err
		}
		if base != "" {
			if _, err := runGit(ctx, path, "merge-base", "--is-ancestor", sha, base); err == nil {
				continue // merged into the base already
			}
		}
		unmerged = append(unmerged, stackMerge{branch: br, sha: sha})
	}
	switch len(unmerged) {
	case 0:
		return base, nil, nil
	case 1:
		return unmerged[0].sha, nil, nil
	}
	return base, unmerged, nil
}

// stackBranchSHA finds a blocker branch's commit and brings it into the clone at path:
// the source's branch, else the branch of another checkout of the same source next to
// this one (the blocker's own, its work not delivered yet), else the remote's.
func stackBranchSHA(ctx context.Context, specPath, src, path, remote, branch string) (string, error) {
	verify := func(rev string) string {
		out, err := runGit(ctx, path, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
		if err != nil {
			return ""
		}
		return out
	}
	if sha := verify("refs/remotes/" + LocalRemote + "/" + branch); sha != "" {
		return sha, nil
	}
	for _, sib := range siblingCheckouts(ctx, specPath, src) {
		if _, err := runGit(ctx, sib, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err != nil {
			continue
		}
		if _, err := runGit(ctx, path, "fetch", "--quiet", "--no-tags", sib, "refs/heads/"+branch); err == nil {
			if sha := verify("FETCH_HEAD"); sha != "" {
				return sha, nil
			}
		}
	}
	var fetchErr error
	if remote != "" {
		_, fetchErr = runGit(ctx, path, "fetch", "--quiet", "--no-tags", remote, branch)
		if sha := verify("FETCH_HEAD"); fetchErr == nil && sha != "" {
			return sha, nil
		}
		if sha := verify("refs/remotes/" + remote + "/" + branch); sha != "" {
			return sha, nil
		}
	}
	if sha := verify(branch); sha != "" {
		return sha, nil
	}
	if fetchErr != nil {
		return "", fmt.Errorf("stack branch %q not found locally, and fetching it failed: %w", branch, fetchErr)
	}
	return "", fmt.Errorf("stack branch %q not found locally or on remote", branch)
}

// siblingCheckouts are the other checkouts of src in the layout next to path
// (<root>/.syre/checkouts/*/<repo>).
func siblingCheckouts(ctx context.Context, path, src string) []string {
	l, ok := SplitCheckoutPath(path)
	if !ok || l.Kind != CheckoutsDir {
		return nil
	}
	parent := filepath.Join(l.Root, MetaDir, CheckoutsDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == l.SID {
			continue
		}
		cand := filepath.Join(parent, e.Name(), l.Repo)
		if u, err := runGit(ctx, cand, "remote", "get-url", LocalRemote); err == nil && sameDir(u, src) {
			out = append(out, cand)
		}
	}
	return out
}

// sameDir reports whether a and b name the same directory (symlinks resolved).
func sameDir(a, b string) bool {
	clean := func(p string) string {
		p = filepath.Clean(filepath.FromSlash(p))
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	ca, cb := clean(a), clean(b)
	if os.PathSeparator == '\\' {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// CheckoutSource is the repository a checkout Syre made was cloned from (its
// LocalRemote), or "" when dir is not one.
func CheckoutSource(ctx context.Context, dir string) string {
	top, ok := IsGitRepo(ctx, dir)
	if !ok {
		return ""
	}
	src, err := runGit(ctx, top, "remote", "get-url", LocalRemote)
	if err != nil {
		return ""
	}
	return filepath.FromSlash(src)
}

// IsManagedCheckout reports whether dir is inside a working checkout Syre made: a clone
// with LocalRemote whose top directory is <root>/.syre/checkouts/<sid>/<repo>. Only there
// does delivery commit uncommitted changes on its own.
func IsManagedCheckout(ctx context.Context, dir string) bool {
	top, ok := IsGitRepo(ctx, dir)
	if !ok {
		return false
	}
	l, ok := SplitCheckoutPath(top)
	if !ok || l.Kind != CheckoutsDir {
		return false
	}
	if fi, err := os.Lstat(filepath.Join(top, ".git")); err != nil || !fi.IsDir() {
		return false
	}
	return CheckoutSource(ctx, top) != ""
}

// RemoveCheckout removes the checkout at path (and its directory under the layout when
// that is left empty). path must be a checkout's directory in the layout
// (SplitCheckoutPath); anything else is ErrNotManagedCheckout. With keepBranch, the
// checkout's branch is first pushed to its source, so its commits outlive it as a
// worktree's branch did (another issue may stack on it); when the source cannot take it
// (it has the branch with other commits) the checkout is left and the error says so. Its
// refs/syre/* (snapshots, decision checkpoints) go with it. A missing path is not an
// error.
func RemoveCheckout(ctx context.Context, path string, keepBranch bool) error {
	path = filepath.Clean(path)
	if _, ok := SplitCheckoutPath(path); !ok {
		return fmt.Errorf("%w: %s is not under a work root's %s/%s or %s/%s", ErrNotManagedCheckout, path, MetaDir, CheckoutsDir, MetaDir, PipelinesDir)
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(filepath.Dir(path)) // the sid directory, when nothing else is in it
		return nil
	}
	if keepBranch {
		if err := keepCheckoutBranch(ctx, path); err != nil {
			return err
		}
	}
	if err := ReapSyreRefs(ctx, path); err != nil {
		return fmt.Errorf("reap the checkout's refs/syre: %w", err)
	}
	if err := removeTree(path); err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(path)) // the sid directory, when nothing else is in it
	return nil
}

// keepCheckoutBranch pushes the checkout's branch to its source, unless the source has
// its commits already.
func keepCheckoutBranch(ctx context.Context, path string) error {
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil {
		return nil //nolint:nilerr // not a repository (a clone that never finished): no branch to keep
	}
	branch, err := runGit(ctx, path, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil || branch == "" {
		return nil //nolint:nilerr // a detached HEAD has no branch to keep
	}
	if CheckoutSource(ctx, path) == "" {
		return nil
	}
	head, err := runGit(ctx, path, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || head == "" {
		return nil //nolint:nilerr // no commit yet: nothing to keep
	}
	ref := "refs/heads/" + branch
	_, pushErr := runGit(ctx, path, "push", "--quiet", LocalRemote, ref+":"+ref)
	if pushErr == nil {
		return nil
	}
	if _, err := runGit(ctx, path, "fetch", "--quiet", "--no-tags", LocalRemote, ref); err == nil {
		if _, err := runGit(ctx, path, "merge-base", "--is-ancestor", head, "FETCH_HEAD"); err == nil {
			return nil // the source's branch has these commits
		}
	}
	return fmt.Errorf("keep branch %s of %s in its source: %w; the checkout was left in place", branch, path, pushErr)
}

// ReapSyreRefs deletes every ref under refs/syre/ in the repository dir (snapshots,
// decision checkpoints, a migration's or a delivery's transfer refs). Idempotent.
func ReapSyreRefs(ctx context.Context, dir string) error {
	if _, err := runGit(ctx, dir, "rev-parse", "--git-dir"); err != nil {
		return nil //nolint:nilerr // not a repository (or gone): nothing to reap
	}
	out, err := runGit(ctx, dir, "for-each-ref", "--format=%(refname)", "refs/syre/")
	if err != nil {
		return err
	}
	var script bytes.Buffer
	for ref := range strings.SplitSeq(out, "\n") {
		if ref = strings.TrimSpace(ref); ref != "" {
			script.WriteString("delete " + ref + "\n")
		}
	}
	if script.Len() == 0 {
		return nil
	}
	_, err = gitIn(ctx, dir, nil, &script, "update-ref", "--stdin")
	return err
}

// removeTree removes dir and everything in it.
func removeTree(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove %s: %w", dir, err)
	}
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
