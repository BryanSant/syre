package worker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/stage"
	"github.com/BryanSant/syre/internal/transferkey"
)

// Task migration on the daemon (SYR-M7HZ5; the message flow is in
// internal/protocol/migrate.go). As machine A it describes a task's work tree; as
// machine B it provides a checkout of the repo and sets up the moved work in a new
// worktree from the bundle (or the fetched refs) and the tarball the transfer channel
// staged.

// migrateGitTimeout bounds one migration step's git commands (a clone may be slow).
const migrateGitTimeout = 10 * time.Minute

// handleMigrateMessage handles the migration messages; it reports whether env was one.
func (d *Daemon) handleMigrateMessage(ctx context.Context, env protocol.Envelope) bool {
	reply := func(msgType string, v any) { d.sendJSONWithID(msgType, env.ID, v) }
	switch env.Type {
	case protocol.MsgMigrateInspect:
		p, err := protocol.DecodePayload[protocol.MigrateInspectPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgMigrateInspectResult, protocol.MigrateInspectResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgMigrateInspectResult, migrateInspect(ctx, d.cfg.AllowedRoots, p))
		}()
	case protocol.MsgMigrateCheckout:
		p, err := protocol.DecodePayload[protocol.MigrateCheckoutPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgMigrateCheckoutResult, protocol.MigrateCheckoutResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgMigrateCheckoutResult, migrateCheckout(ctx, d.cfg.AllowedRoots, d.cfg.CheckoutRoots, p))
		}()
	case protocol.MsgMigrateApply:
		p, err := protocol.DecodePayload[protocol.MigrateApplyPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgMigrateApplyResult, protocol.MigrateApplyResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgMigrateApplyResult, migrateApply(ctx, d.stateDir(), d.cfg.AllowedRoots, p))
		}()
	case protocol.MsgMigrateUndo:
		p, err := protocol.DecodePayload[protocol.MigrateUndoPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgMigrateUndoResult, protocol.MigrateUndoResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgMigrateUndoResult, migrateUndo(ctx, d.cfg.AllowedRoots, p))
		}()
	default:
		return false
	}
	return true
}

// mgit runs git in dir and returns its trimmed output.
func mgit(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := mgitRaw(ctx, dir, args...)
	return strings.TrimSpace(out), err
}

// mgitRaw runs git in dir and returns its output as it is (for -z listings, whose
// leading spaces matter).
func mgitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := executil.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

// --- machine A: what the work tree holds ---------------------------------------------

func migrateInspect(ctx context.Context, allowedRoots []string, p protocol.MigrateInspectPayload) protocol.MigrateInspectResult {
	fail := func(err error) protocol.MigrateInspectResult {
		return protocol.MigrateInspectResult{Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	dir, err := gitutil.ValidateWorkdir(p.Dir, allowedRoots)
	if err != nil {
		return fail(err)
	}
	top, err := mgit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return fail(fmt.Errorf("%s is not a git work tree: %w", dir, err))
	}
	top = filepath.FromSlash(top)
	res := protocol.MigrateInspectResult{OK: true, Worktree: top, Checkout: top}
	if common, err := mgit(ctx, top, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
		common = filepath.FromSlash(common)
		if filepath.Base(common) == ".git" {
			res.Checkout = filepath.Dir(common)
		}
	}
	res.RepoName = filepath.Base(res.Checkout)
	res.Branch, _ = mgit(ctx, top, "symbolic-ref", "-q", "--short", "HEAD")
	if res.Head, err = mgit(ctx, top, "rev-parse", "--verify", "-q", "HEAD^{commit}"); err != nil || res.Head == "" {
		return fail(fmt.Errorf("%s has no commits", top))
	}
	res.RemoteURL = rawPrimaryRemote(ctx, top)
	if base := strings.TrimSpace(p.BaseSHA); base != "" && !strings.HasPrefix(base, "-") {
		if _, err := mgit(ctx, top, "rev-parse", "--verify", "-q", base+"^{commit}"); err == nil {
			if out, err := mgitRaw(ctx, top, "diff", "--name-status", "-z", base, res.Head); err == nil {
				res.Committed = parseNameStatusZ(out)
			}
			if out, err := mgit(ctx, top, "rev-list", "--count", base+".."+res.Head); err == nil {
				res.Commits, _ = strconv.Atoi(out)
			}
		}
	}
	out, err := mgitRaw(ctx, top, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return fail(err)
	}
	res.Uncommitted = parsePorcelainZ(out)
	return res
}

// rawPrimaryRemote is origin's URL as configured, else the first remote's.
func rawPrimaryRemote(ctx context.Context, repo string) string {
	if u, err := mgit(ctx, repo, "remote", "get-url", "origin"); err == nil && u != "" {
		return u
	}
	out, err := mgit(ctx, repo, "remote")
	if err != nil {
		return ""
	}
	names := strings.Fields(out)
	sort.Strings(names)
	for _, n := range names {
		if u, err := mgit(ctx, repo, "remote", "get-url", n); err == nil && u != "" {
			return u
		}
	}
	return ""
}

// parsePorcelainZ parses `git status --porcelain=v1 -z`.
func parsePorcelainZ(out string) []protocol.MigrateFile {
	var files []protocol.MigrateFile
	parts := strings.Split(out, "\x00")
	for i := 0; i < len(parts); i++ {
		e := parts[i]
		if len(e) < 4 {
			continue
		}
		xy, path := e[:2], e[3:]
		if xy[0] == 'R' || xy[0] == 'C' {
			i++ // the original name follows
		}
		st := strings.TrimSpace(xy)
		if xy == "??" {
			st = "??"
		}
		files = append(files, protocol.MigrateFile{Path: path, Status: st})
	}
	return files
}

// parseNameStatusZ parses `git diff --name-status -z`.
func parseNameStatusZ(out string) []protocol.MigrateFile {
	var files []protocol.MigrateFile
	parts := strings.Split(out, "\x00")
	for i := 0; i < len(parts); i++ {
		st := parts[i]
		if st == "" || i+1 >= len(parts) {
			continue
		}
		path := parts[i+1]
		i++
		if (st[0] == 'R' || st[0] == 'C') && i+1 < len(parts) {
			path = parts[i+1] // the new name
			i++
		}
		files = append(files, protocol.MigrateFile{Path: path, Status: st[:1]})
	}
	return files
}

// --- machine B: a checkout of the repo ------------------------------------------------

func migrateCheckout(ctx context.Context, allowedRoots, checkoutRoots []string, p protocol.MigrateCheckoutPayload) protocol.MigrateCheckoutResult {
	fail := func(err error) protocol.MigrateCheckoutResult {
		return protocol.MigrateCheckoutResult{Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, migrateGitTimeout)
	defer cancel()
	if known := strings.TrimSpace(p.Path); known != "" {
		dir, err := gitutil.ValidateWorkdir(known, allowedRoots)
		if err != nil {
			return fail(err)
		}
		top, ok := gitutil.IsGitRepo(ctx, dir)
		if !ok {
			return fail(fmt.Errorf("%s is not a git repository", dir))
		}
		return protocol.MigrateCheckoutResult{OK: true, Path: filepath.FromSlash(top)}
	}
	name := strings.TrimSpace(p.RepoName)
	if err := gitutil.ValidatePathSegment(name); err != nil {
		return fail(err)
	}
	// Where new clones go: the first checkout root (so the hub learns of the checkout),
	// else the workdir root bindings use.
	var root string
	if len(checkoutRoots) > 0 {
		root = gitutil.ExpandHome(checkoutRoots[0])
		if err := os.MkdirAll(root, 0o755); err != nil {
			return fail(err)
		}
		if _, err := gitutil.ValidateWorkdir(root, allowedRoots); err != nil {
			root = ""
		}
	}
	dir := ""
	if root != "" {
		dir = filepath.Join(root, name)
	} else {
		wr, err := resolveWorkdirRoot("", allowedRoots)
		if err != nil {
			return fail(err)
		}
		dir = gitutil.CloneDir(wr, name)
	}
	want := gitutil.NormalizeRemoteURL(p.RemoteURL)
	if top, ok := gitutil.IsGitRepo(ctx, dir); ok {
		// A repository is already there: use it if it is this repo.
		if want != "" && !hasRemote(ctx, top, want) {
			return fail(fmt.Errorf("%s is a checkout of another repository", top))
		}
		return protocol.MigrateCheckoutResult{OK: true, Path: filepath.FromSlash(top)}
	}
	if _, err := os.Lstat(dir); err == nil {
		return fail(fmt.Errorf("%s exists and is not a git repository", dir))
	}
	res := protocol.MigrateCheckoutResult{OK: true, Path: dir}
	if p.RemoteURL != "" {
		err := gitutil.CloneRepo(ctx, p.RemoteURL, dir)
		if err == nil {
			res.Cloned = true
			if top, ok := gitutil.IsGitRepo(ctx, dir); ok {
				res.Path = filepath.FromSlash(top)
			}
			return res
		}
		res.CloneError = err.Error()
		_ = os.RemoveAll(dir)
	}
	// No shared remote: a new repository the bundle's commits go into. It keeps A's
	// remote URL so the work can still be pushed from here once that is reachable.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(err)
	}
	if _, err := mgit(ctx, dir, "init", "-q"); err != nil {
		_ = os.RemoveAll(dir)
		return fail(err)
	}
	if p.RemoteURL != "" {
		_, _ = mgit(ctx, dir, "remote", "add", "origin", p.RemoteURL)
	}
	_, _ = mgit(ctx, dir, "config", "--local", migrateCreatedKey, "true") // migrate.undo may remove it
	res.Created = true
	if top, ok := gitutil.IsGitRepo(ctx, dir); ok {
		res.Path = filepath.FromSlash(top)
	}
	return res
}

func hasRemote(ctx context.Context, repo, normalized string) bool {
	out, err := mgit(ctx, repo, "remote")
	if err != nil {
		return false
	}
	for _, n := range strings.Fields(out) {
		if u, err := mgit(ctx, repo, "remote", "get-url", n); err == nil && gitutil.NormalizeRemoteURL(u) == normalized {
			return true
		}
	}
	return false
}

// --- machine B: the moved work in a new worktree -------------------------------------

// stagedFile checks that path is a committed entry of this daemon's staging dir.
func stagedFile(stateDir, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	clean := filepath.Clean(path)
	if filepath.Dir(clean) != filepath.Clean(stage.Dir(stateDir)) || !transferkey.ValidDest(filepath.Base(clean)) {
		return "", fmt.Errorf("%s is not staged transfer data", path)
	}
	if fi, err := os.Lstat(clean); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("staged data %s is missing", path)
	}
	return clean, nil
}

// dropStaged removes a staged entry and its receipt.
func dropStaged(stateDir, path string) {
	if path == "" {
		return
	}
	_ = os.Remove(path)
	stage.Discard(stateDir, filepath.Base(path))
}

// hexSHA reports whether s is a full SHA-1 or SHA-256 object name.
func hexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

func validRefName(ref string) bool {
	return strings.HasPrefix(ref, "refs/") && !strings.HasPrefix(ref, "-") && !strings.ContainsAny(ref, " \t\n:~^?*[\\")
}

func migrateApply(ctx context.Context, stateDir string, allowedRoots []string, p protocol.MigrateApplyPayload) (res protocol.MigrateApplyResult) {
	ctx, cancel := context.WithTimeout(ctx, migrateGitTimeout)
	defer cancel()
	fail := func(err error) protocol.MigrateApplyResult { return protocol.MigrateApplyResult{Error: err.Error()} }
	bundle, err := stagedFile(stateDir, p.BundlePath)
	if err != nil {
		return fail(err)
	}
	tarball, err := stagedFile(stateDir, p.TarballPath)
	if err != nil {
		return fail(err)
	}
	// The staged data is used once, whatever happens.
	defer dropStaged(stateDir, bundle)
	defer dropStaged(stateDir, tarball)

	checkoutDir, err := gitutil.ValidateWorkdir(p.Checkout, allowedRoots)
	if err != nil {
		return fail(err)
	}
	checkout, ok := gitutil.IsGitRepo(ctx, checkoutDir)
	if !ok {
		return fail(fmt.Errorf("%s is not a git repository", checkoutDir))
	}
	checkout = filepath.FromSlash(checkout)
	if err := gitutil.ValidatePathSegment(p.WorktreeName); err != nil {
		return fail(err)
	}
	if !hexSHA(p.Commit) {
		return fail(fmt.Errorf("invalid commit %q", p.Commit))
	}
	branch := strings.TrimSpace(p.Branch)
	if branch != "" {
		if _, err := mgit(ctx, checkout, "check-ref-format", "--branch", branch); err != nil || strings.HasPrefix(branch, "-") {
			return fail(fmt.Errorf("invalid branch %q", branch))
		}
	}

	// 1. The commits, under a ref of this move.
	tmpRef := "refs/syre/migrate/" + p.WorktreeName
	switch {
	case bundle != "":
		if !validRefName(p.BundleRef) {
			return fail(fmt.Errorf("invalid bundle ref %q", p.BundleRef))
		}
		if _, err := mgit(ctx, checkout, "fetch", "-q", "--no-tags", "--no-write-fetch-head", bundle, "+"+p.BundleRef+":"+tmpRef); err != nil {
			return fail(fmt.Errorf("fetch from the bundle: %w", err))
		}
	case p.FetchedRef != "":
		if !validRefName(p.FetchedRef) || !strings.HasPrefix(p.FetchedRef, protocol.TransferRemoteRefPrefix) {
			return fail(fmt.Errorf("invalid fetched ref %q", p.FetchedRef))
		}
		if _, err := mgit(ctx, checkout, "update-ref", tmpRef, p.FetchedRef); err != nil {
			return fail(err)
		}
		_, _ = mgit(ctx, checkout, "update-ref", "-d", p.FetchedRef)
	default:
		return fail(errors.New("neither a bundle nor fetched refs to apply"))
	}
	defer func() { _, _ = mgit(context.WithoutCancel(ctx), checkout, "update-ref", "-d", tmpRef) }()
	got, err := mgit(ctx, checkout, "rev-parse", "--verify", "-q", tmpRef+"^{commit}")
	if err != nil || got != p.Commit {
		return fail(fmt.Errorf("the moved commits end at %q, the sender has %s", got, p.Commit))
	}

	// 2. Where the worktree goes: <checkout>/.syre-worktrees/<name>, or the issue layout
	// (<workdir root>/.syre/issues/<issue>/<repo>) where an issue chat finds it. In the
	// issue layout a worktree of this checkout already there (an earlier run of the
	// issue on this machine) is reused.
	var wtPath string
	if td := strings.TrimSpace(p.IssueDir); td != "" {
		if branch == "" {
			return fail(errors.New("an issue worktree needs a branch"))
		}
		if err := gitutil.ValidatePathSegment(td); err != nil {
			return fail(err)
		}
		if err := gitutil.ValidatePathSegment(strings.TrimSpace(p.RepoName)); err != nil {
			return fail(err)
		}
		root, err := resolveWorkdirRoot("", allowedRoots)
		if err != nil {
			return fail(err)
		}
		wtPath = filepath.Join(gitutil.IssueWorkdir(root, td), strings.TrimSpace(p.RepoName))
	} else if wtPath, err = gitutil.WorktreePath(checkout, p.WorktreeName); err != nil {
		return fail(err)
	}
	reuse := false
	if p.IssueDir != "" {
		if _, err := os.Lstat(wtPath); err == nil {
			if err := reusableWorktree(ctx, checkout, wtPath, branch); err != nil {
				return fail(err)
			}
			reuse = true
		}
	}

	// 3. The branch on the commits: a new branch, or an existing one fast-forwarded. A
	// branch with commits the moved one doesn't have is never overwritten. A branch
	// checked out in another worktree is shared only with a stopped task's retained
	// worktree (under .syre-worktrees: the task moving back to a machine it left), or is
	// the reused issue worktree itself; the user's own worktrees keep their branch.
	inUse := ""
	if branch != "" {
		inUse = worktreeOfBranch(ctx, checkout, branch)
		if inUse != "" && !underSyreWorktrees(checkout, inUse) && !(reuse && migrateSameDir(inUse, wtPath)) {
			return fail(fmt.Errorf("branch %s is checked out in %s on this machine", branch, inUse))
		}
	}
	cur := ""
	if branch != "" {
		cur, _ = mgit(ctx, checkout, "rev-parse", "--verify", "-q", "refs/heads/"+branch)
		if cur != "" && cur != p.Commit {
			if _, err := mgit(ctx, checkout, "merge-base", "--is-ancestor", cur, p.Commit); err != nil {
				return fail(fmt.Errorf("branch %s on this machine has commits the moved work doesn't; it was left alone", branch))
			}
		}
	}
	stashed := ""
	if reuse {
		// What the earlier run left uncommitted is kept in a stash, not overwritten.
		out, err := mgit(ctx, wtPath, "status", "--porcelain=v1", "--untracked-files=all")
		if err != nil {
			return fail(err)
		}
		if out != "" {
			msg := "syre: left in " + wtPath + " by an earlier run, before migration " + p.WorktreeName
			if _, err := mgit(ctx, wtPath, "stash", "push", "-q", "--include-untracked", "-m", msg); err != nil {
				return fail(fmt.Errorf("stash what %s had uncommitted: %w", wtPath, err))
			}
			stashed = msg
		}
	}
	createdBranch := false
	if branch != "" {
		switch {
		case cur == "":
			if _, err := mgit(ctx, checkout, "branch", "--no-track", branch, p.Commit); err != nil {
				return fail(err)
			}
			createdBranch = true
		case cur != p.Commit:
			if _, err := mgit(ctx, checkout, "update-ref", "refs/heads/"+branch, p.Commit, cur); err != nil {
				return fail(err)
			}
		}
	}

	// 4. The worktree.
	info := gitutil.WorktreeInfo{Path: wtPath, RepoRoot: checkout, Branch: branch, CreatedBranch: createdBranch}
	switch {
	case reuse:
		if on, _ := mgit(ctx, wtPath, "symbolic-ref", "-q", "--short", "HEAD"); on != branch {
			if _, err := mgit(ctx, wtPath, "checkout", "-q", branch); err != nil {
				return fail(err)
			}
		}
		if _, err := mgit(ctx, wtPath, "reset", "-q", "--hard", p.Commit); err != nil {
			return fail(err)
		}
	case branch != "":
		var err error
		if inUse != "" {
			if err = os.MkdirAll(filepath.Dir(wtPath), 0o755); err == nil {
				_, err = mgit(ctx, checkout, "worktree", "add", "-q", "--force", wtPath, branch)
			}
		} else {
			_, err = gitutil.CreateWorktreeAt(ctx, checkout, wtPath, "", branch)
		}
		if err != nil {
			if createdBranch {
				_, _ = mgit(ctx, checkout, "branch", "-D", "--", branch)
			}
			return fail(err)
		}
	default:
		if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
			return fail(err)
		}
		if _, err := mgit(ctx, checkout, "worktree", "add", "-q", "--detach", wtPath, p.Commit); err != nil {
			return fail(err)
		}
	}
	undo := func(err error) protocol.MigrateApplyResult {
		if reuse {
			return fail(err) // it was there before: not ours to remove
		}
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer ccancel()
		_ = gitutil.RemoveTaskWorktree(cctx, info)
		return fail(err)
	}
	if head, err := gitutil.CurrentSHA(ctx, wtPath); err != nil {
		return undo(fmt.Errorf("read the new worktree's HEAD: %w", err))
	} else if head != p.Commit {
		return undo(fmt.Errorf("the new worktree is at %q, not %s", head, p.Commit))
	}
	if on, _ := mgit(ctx, wtPath, "symbolic-ref", "-q", "--short", "HEAD"); on != branch {
		return undo(fmt.Errorf("the new worktree is on %q, not on branch %s", on, branch))
	}

	// 5. The uncommitted files.
	res = protocol.MigrateApplyResult{OK: true, WorktreePath: wtPath, Head: p.Commit, CreatedBranch: createdBranch,
		Reused: reuse, Stashed: stashed}
	if tarball != "" {
		restored, removed, err := restoreTarball(ctx, wtPath, tarball)
		if err != nil {
			return undo(fmt.Errorf("restore the uncommitted files: %w", err))
		}
		res.Restored, res.Removed = restored, removed
	}
	if out, err := mgitRaw(ctx, wtPath, "status", "--porcelain=v1", "-z", "--untracked-files=all"); err == nil {
		res.Uncommitted = parsePorcelainZ(out)
	}
	return res
}

// reusableWorktree checks that path is a worktree of checkout on branch (or detached),
// so a migration may move it to the moved commits.
func reusableWorktree(ctx context.Context, checkout, path, branch string) error {
	common, err := mgit(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("%s exists and is not a git worktree", path)
	}
	want, err := mgit(ctx, checkout, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || !migrateSameDir(common, want) {
		return fmt.Errorf("%s exists and is a worktree of another repository", path)
	}
	if top, err := mgit(ctx, path, "rev-parse", "--show-toplevel"); err != nil || !migrateSameDir(top, path) {
		return fmt.Errorf("%s exists inside another work tree", path)
	}
	if on, _ := mgit(ctx, path, "symbolic-ref", "-q", "--short", "HEAD"); on != "" && on != branch {
		return fmt.Errorf("%s exists on branch %s, not %s", path, on, branch)
	}
	return nil
}

// migrateSameDir reports whether a and b name the same directory (symlinks resolved).
func migrateSameDir(a, b string) bool {
	clean := func(p string) string {
		p = filepath.FromSlash(p)
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return clean(a) == clean(b)
}

// migrateCreatedKey marks a repository migrate.checkout created (git init), which
// migrate.undo may remove.
const migrateCreatedKey = "syre.migrateCreated"

// migrateUndo removes what an apply set up (a later step of the migration failed).
func migrateUndo(ctx context.Context, allowedRoots []string, p protocol.MigrateUndoPayload) protocol.MigrateUndoResult {
	fail := func(err error) protocol.MigrateUndoResult { return protocol.MigrateUndoResult{Error: err.Error()} }
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	dir, err := gitutil.ValidateWorkdir(p.Checkout, allowedRoots)
	if err != nil {
		return fail(err)
	}
	checkout, ok := gitutil.IsGitRepo(ctx, dir)
	if !ok {
		return fail(fmt.Errorf("%s is not a git repository", dir))
	}
	checkout = filepath.FromSlash(checkout)
	if wt := strings.TrimSpace(p.WorktreePath); wt != "" {
		issueWT := false
		if root, err := peekWorkdirRoot("", allowedRoots); err == nil {
			rel, rerr := filepath.Rel(filepath.Join(root, gitutil.MetaDir, gitutil.IssuesDir), wt)
			issueWT = rerr == nil && !strings.HasPrefix(rel, "..") && strings.Count(filepath.ToSlash(rel), "/") == 1
		}
		if !underSyreWorktrees(checkout, wt) && !issueWT {
			return fail(fmt.Errorf("%s is not a worktree a migration sets up", wt))
		}
		branch := strings.TrimSpace(p.Branch)
		if branch != "" {
			if _, err := mgit(ctx, checkout, "check-ref-format", "--branch", branch); err != nil || strings.HasPrefix(branch, "-") {
				return fail(fmt.Errorf("invalid branch %q", branch))
			}
		}
		info := gitutil.WorktreeInfo{Path: wt, RepoRoot: checkout, Branch: branch, CreatedBranch: p.DeleteBranch && branch != ""}
		if err := gitutil.RemoveTaskWorktree(ctx, info); err != nil {
			return fail(err)
		}
		if issueWT {
			_ = os.Remove(filepath.Dir(wt)) // the issue dir, when nothing else is in it
		}
	}
	if p.RemoveCheckout {
		if v, _ := mgit(ctx, checkout, "config", "--local", "--get", migrateCreatedKey); v != "true" {
			return fail(fmt.Errorf("%s was not created by a migration; it was left alone", checkout))
		}
		if err := os.RemoveAll(checkout); err != nil {
			return fail(err)
		}
	}
	return protocol.MigrateUndoResult{OK: true}
}

// underSyreWorktrees reports whether path is a task worktree of checkout.
func underSyreWorktrees(checkout, path string) bool {
	rel, err := filepath.Rel(filepath.Join(checkout, ".syre-worktrees"), filepath.FromSlash(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// worktreeOfBranch is the worktree branch is checked out in ("" none).
func worktreeOfBranch(ctx context.Context, repo, branch string) string {
	out, err := mgit(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return ""
	}
	cur := ""
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			cur = p
		}
		if l == "branch refs/heads/"+branch {
			return cur
		}
	}
	return ""
}

// restoreTarball writes the sender's work tree files (a payload.Tarball) over dir,
// then removes the tracked files the sender had deleted (they are not in the tar). It
// refuses entries that would leave dir, go into .git, or pass through a symlink.
func restoreTarball(ctx context.Context, dir, file string) (restored, removed int, err error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	names := map[string]bool{}
	tr := tar.NewReader(bufio.NewReader(f))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return restored, removed, err
		}
		if err := stage.SafeTarEntry(h); err != nil {
			return restored, removed, err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if first, _, _ := strings.Cut(name, "/"); first == ".git" {
			return restored, removed, fmt.Errorf("entry %q is inside .git", h.Name)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := noSymlinkParents(dir, name); err != nil {
			return restored, removed, err
		}
		names[name] = true
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return restored, removed, err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return restored, removed, err
			}
			if err := removeForWrite(target); err != nil {
				return restored, removed, err
			}
			if err := os.Symlink(filepath.FromSlash(h.Linkname), target); err != nil {
				return restored, removed, err
			}
			restored++
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return restored, removed, err
			}
			if err := removeForWrite(target); err != nil {
				return restored, removed, err
			}
			mode := fs.FileMode(h.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return restored, removed, err
			}
			_, cerr := io.Copy(out, tr)
			if err := errors.Join(cerr, out.Close()); err != nil {
				return restored, removed, err
			}
			_ = os.Chmod(target, mode) // umask
			restored++
		}
	}
	tracked, err := mgitRaw(ctx, dir, "ls-files", "-z")
	if err != nil {
		return restored, removed, err
	}
	for _, n := range strings.Split(tracked, "\x00") {
		if n == "" || names[n] {
			continue
		}
		if err := noSymlinkParents(dir, n); err != nil {
			continue
		}
		if err := os.Remove(filepath.Join(dir, filepath.FromSlash(n))); err == nil {
			removed++
		}
	}
	return restored, removed, checkoutUnchanged(ctx, dir)
}

// checkoutUnchanged checks out again the tracked files the tar rewrote with the same
// content. Their bytes are the sender's, which on a machine whose git converts line
// endings (core.autocrlf, the Git for Windows default) differ from what its own
// checkout wrote, so git would list every one of them as modified though none is.
func checkoutUnchanged(ctx context.Context, dir string) error {
	stat, err := mgitRaw(ctx, dir, "ls-files", "-z", "--modified")
	if err != nil || stat == "" {
		return err
	}
	changed, err := mgitRaw(ctx, dir, "diff", "--no-ext-diff", "--name-only", "-z")
	if err != nil {
		return err
	}
	real := map[string]bool{}
	for _, n := range strings.Split(changed, "\x00") {
		real[n] = true
	}
	var same []string
	size := 0
	flush := func() error {
		if len(same) == 0 {
			return nil
		}
		_, err := mgitRaw(ctx, dir, append([]string{"--literal-pathspecs", "checkout", "-q", "--"}, same...)...)
		same, size = same[:0], 0
		return err
	}
	for _, n := range strings.Split(stat, "\x00") {
		if n == "" || real[n] {
			continue
		}
		same = append(same, n)
		if size += len(n) + 1; size > 16<<10 { // well under Windows' command line limit
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// removeForWrite clears target so a file or link can be created there; a directory
// in the way is an error (the tar never replaces a directory with a file).
func removeForWrite(target string) error {
	fi, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%s is a directory", target)
	}
	return os.Remove(target)
}

// noSymlinkParents checks that no directory between dir and name is a symlink, so a
// write can't be redirected out of dir by a link the checkout already has.
func noSymlinkParents(dir, name string) error {
	parts := strings.Split(name, "/")
	cur := dir
	for _, p := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, p)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s goes through the symlink %s", name, cur)
		}
	}
	return nil
}
