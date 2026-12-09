package gitutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// beforeDirectPushHook is an optional test hook invoked immediately before each
// direct-merge push attempt so tests can deterministically simulate a concurrent
// non-fast-forward push race without sleeps.
var beforeDirectPushHook func(attempt int)

// RepoGitInfo inspects the git checkout at dir and returns its branch, default branch,
// primary remote URL, and dirty state.
func RepoGitInfo(ctx context.Context, dir string) protocol.GitInfoResult {
	res := protocol.GitInfoResult{}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		res.Error = "directory is not a git repository"
		return res
	}
	res.OK = true
	res.IsGitRepo = true

	if br, err := runGit(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD"); err == nil && br != "" {
		res.Branch = br
	} else if br, err := runGit(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && br != "" && br != "HEAD" {
		res.Branch = br
	}

	remoteName, remoteURL := primaryRemote(ctx, dir)
	res.RemoteName = remoteName
	res.RemoteURL = remoteURL
	res.HasRemote = remoteURL != ""

	res.DefaultBranch = detectDefaultBranch(ctx, dir, remoteName)

	if st, err := runGit(ctx, dir, "status", "--porcelain"); err == nil && st != "" {
		res.Dirty = true
	}
	return res
}

// primaryRemote returns "origin" if configured, else the first remote's name and URL.
// A checkout's LocalRemote (its source on this machine) is never the primary remote.
func primaryRemote(ctx context.Context, dir string) (name, url string) {
	if u, err := runGit(ctx, dir, "remote", "get-url", "origin"); err == nil && u != "" {
		return "origin", u
	}
	remotes, err := runGit(ctx, dir, "remote")
	if err != nil || remotes == "" {
		return "", ""
	}
	for line := range strings.SplitSeq(remotes, "\n") {
		r := strings.TrimSpace(line)
		if r == "" || r == LocalRemote {
			continue
		}
		if u, err := runGit(ctx, dir, "remote", "get-url", r); err == nil && u != "" {
			return r, u
		}
	}
	return "", ""
}

// detectDefaultBranch determines the repository's default branch.
func detectDefaultBranch(ctx context.Context, dir, remoteName string) string {
	if remoteName != "" {
		if ref, err := runGit(ctx, dir, "symbolic-ref", "--short", "-q", "refs/remotes/"+remoteName+"/HEAD"); err == nil && ref != "" {
			return strings.TrimPrefix(ref, remoteName+"/")
		}
	}
	for _, cand := range []string{"main", "master"} {
		for _, ref := range []string{"refs/heads/" + cand, "refs/remotes/" + LocalRemote + "/" + cand} {
			if _, err := runGit(ctx, dir, "show-ref", "--verify", "--quiet", ref); err == nil {
				return cand
			}
		}
	}
	// A checkout Syre made: its source's (its own HEAD is the task's branch).
	if src := CheckoutSource(ctx, dir); src != "" {
		if _, ok := IsGitRepo(ctx, src); ok {
			name, _ := primaryRemote(ctx, src)
			return detectDefaultBranch(ctx, src, name)
		}
	}
	if root := mainRepoRoot(ctx, dir); root != "" && root != dir {
		if br, err := runGit(ctx, root, "symbolic-ref", "--short", "-q", "HEAD"); err == nil && br != "" {
			return br
		}
	}
	if br, err := runGit(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD"); err == nil && br != "" {
		return br
	}
	return "main"
}

// mainRepoRoot returns the main repository checkout directory for dir (which may be a
// linked worktree).
func mainRepoRoot(ctx context.Context, dir string) string {
	common, err := runGit(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil || common == "" {
		root, _ := IsGitRepo(ctx, dir)
		return root
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	common = filepath.Clean(common)
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	root, _ := IsGitRepo(ctx, dir)
	return root
}

// deliveryRepos are the repositories a merge works in. work holds the task's branch and
// makes the merge (in a temporary worktree of its own): a checkout Syre made, or the main
// repository of the user's own checkout. local is the user's repository whose target
// branch the merge advances: the checkout's source, or work itself.
type deliveryRepos struct {
	work, local string
	// managed: work is a checkout Syre made, and reaches local through LocalRemote.
	managed bool
}

func reposFor(ctx context.Context, dir string) (deliveryRepos, error) {
	if IsManagedCheckout(ctx, dir) {
		top, _ := IsGitRepo(ctx, dir)
		src := CheckoutSource(ctx, top)
		if _, ok := IsGitRepo(ctx, src); !ok {
			return deliveryRepos{}, fmt.Errorf("the repository %s the checkout %s was cloned from is gone", src, top)
		}
		return deliveryRepos{work: top, local: src, managed: true}, nil
	}
	root := mainRepoRoot(ctx, dir)
	if root == "" {
		root = dir
	}
	return deliveryRepos{work: root, local: root}, nil
}

// bring makes commit sha of work an object of local (a push to a transfer ref there),
// so local's refs can be pointed at it. done drops the transfer ref.
func (r deliveryRepos) bring(ctx context.Context, sha, sid string) (done func(), err error) {
	if !r.managed {
		return func() {}, nil
	}
	if !ValidRefSegment(sid) {
		sid = "merge"
	}
	ref := "refs/syre/delivery/" + sid
	if _, err := runGit(ctx, r.work, "push", "--quiet", LocalRemote, "+"+sha+":"+ref); err != nil {
		return func() {}, fmt.Errorf("bring the merge into %s: %w", r.local, err)
	}
	return func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = runGit(cctx, r.local, "update-ref", "-d", ref) // a leftover only keeps the merge's objects alive until the task's next delivery replaces it
	}, nil
}

// requireGitIdentity ensures git user.name and user.email are configured for dir. A
// commit Syre makes for a person (their work, a delivery's merge or rebase) is theirs:
// it needs their identity, never Syre's fallback. Only the merges that stack blocker
// branches into a new checkout (runGitAs) fall back.
func requireGitIdentity(ctx context.Context, dir string) error {
	name, _ := runGit(ctx, dir, "config", "user.name")
	email, _ := runGit(ctx, dir, "config", "user.email")
	if strings.TrimSpace(name) == "" || strings.TrimSpace(email) == "" {
		host, err := os.Hostname()
		if err != nil || strings.TrimSpace(host) == "" {
			host = "this machine"
		}
		return fmt.Errorf("git identity not configured: set git user.name and user.email on %s to let Syre commit", host)
	}
	return nil
}

// commitIfDirty stages and commits any uncommitted changes in dir when msg is non-empty.
// It refuses to auto-commit outside a checkout Syre made (IsManagedCheckout).
func commitIfDirty(ctx context.Context, dir, msg string) error {
	if strings.TrimSpace(msg) == "" {
		return nil
	}
	st, err := runGit(ctx, dir, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}
	if st == "" {
		return nil
	}
	if !IsManagedCheckout(ctx, dir) {
		return fmt.Errorf("refusing to auto-commit uncommitted changes outside a checkout Syre made (%s); commit your changes manually", dir)
	}
	if err := requireGitIdentity(ctx, dir); err != nil {
		return err
	}
	if _, err := runGit(ctx, dir, "add", "-A"); err != nil {
		return err
	}
	_, err = runGit(ctx, dir, "commit", "-m", msg)
	return err
}

// PushBranch pushes the checkout's branch to Remote (default "origin") or RemoteURL.
// If req.CommitMessage is non-empty and the working tree is dirty, it stages and commits
// the changes first (only inside a checkout Syre made).
func PushBranch(ctx context.Context, dir string, req protocol.GitPushRequest) protocol.GitPushResult {
	res := protocol.GitPushResult{}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		res.Error = "directory is not a git repository"
		return res
	}
	if err := commitIfDirty(ctx, dir, req.CommitMessage); err != nil {
		res.Error = fmt.Sprintf("commit uncommitted changes: %v", err)
		return res
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		var err error
		branch, err = runGit(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
		if err != nil || branch == "" {
			res.Error = "checkout is not on a branch (detached HEAD)"
			return res
		}
	}
	res.Branch = branch
	if sha, err := CurrentSHA(ctx, dir); err == nil {
		res.HeadSHA = sha
	}

	target := strings.TrimSpace(req.RemoteURL)
	remote := strings.TrimSpace(req.Remote)
	if remote == "" {
		remote, res.RemoteURL = primaryRemote(ctx, dir)
	} else {
		res.RemoteURL, _ = runGit(ctx, dir, "remote", "get-url", remote)
	}

	// When retargeting a stacked branch onto base after its blockers merged, rebase
	// commits after StackBaseSHA onto RebaseOnto before pushing with --force-with-lease.
	rebased := false
	rebaseOnto := strings.TrimSpace(req.RebaseOnto)
	stackBase := strings.TrimSpace(req.StackBaseSHA)
	if rebaseOnto != "" && stackBase != "" {
		if remote != "" {
			// A failed fetch would retarget onto a stale local copy of the branch.
			if _, err := runGit(ctx, dir, "fetch", remote, rebaseOnto); err != nil {
				res.Error = fmt.Sprintf("fetch %s from %s before retargeting %s: %v", rebaseOnto, remote, branch, err)
				return res
			}
		}
		var ontoSHA string
		for _, cand := range []string{
			"refs/remotes/" + remote + "/" + rebaseOnto,
			"refs/heads/" + rebaseOnto,
			rebaseOnto,
		} {
			if remote == "" && strings.HasPrefix(cand, "refs/remotes/") {
				continue
			}
			if s, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", cand+"^{commit}"); err == nil && s != "" {
				ontoSHA = s
				break
			}
		}
		if ontoSHA != "" && stackBase != ontoSHA {
			if _, ancErr := runGit(ctx, dir, "merge-base", "--is-ancestor", stackBase, "HEAD"); ancErr == nil {
				if err := requireGitIdentity(ctx, dir); err != nil {
					res.Error = err.Error()
					return res
				}
				if _, err := runGit(ctx, dir, "rebase", "--onto", ontoSHA, stackBase); err != nil {
					_, files := conflictFiles(ctx, dir)
					if len(files) > 0 {
						res.Error = fmt.Sprintf("rebase conflict retargeting %s onto %s (%s)", branch, rebaseOnto, strings.Join(files, ", "))
					} else {
						res.Error = fmt.Sprintf("rebase %s onto %s: %v", branch, rebaseOnto, err)
					}
					// This is the task's own checkout: one left mid-rebase fails every later step.
					if _, abortErr := runGit(ctx, dir, "rebase", "--abort"); abortErr != nil {
						res.Error += fmt.Sprintf("; the checkout is left mid-rebase (abort failed: %v)", abortErr)
					}
					return res
				}
				rebased = true
				if sha, err := CurrentSHA(ctx, dir); err == nil {
					res.HeadSHA = sha
				}
			}
		}
	}

	if target != "" {
		res.RemoteURL = target
		pushArgs := []string{"push"}
		if rebased {
			pushArgs = append(pushArgs, "--force-with-lease")
		}
		pushArgs = append(pushArgs, target, "HEAD:refs/heads/"+branch)
		if _, err := runGit(ctx, dir, pushArgs...); err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		return res
	}

	if remote == "" {
		res.Error = "no git remote configured"
		return res
	}
	pushArgs := []string{"push", "-u"}
	if rebased {
		pushArgs = append(pushArgs, "--force-with-lease")
	}
	pushArgs = append(pushArgs, remote, branch)
	if _, err := runGit(ctx, dir, pushArgs...); err != nil {
		res.Error = err.Error()
		return res
	}
	res.OK = true
	return res
}

// MergeBranch merges SourceBranch into TargetBranch using Style ("squash", "merge", or
// "rebase") and optionally pushes TargetBranch to Remote.
//
// Every merge runs inside an ephemeral detached worktree that is always removed afterwards.
// The user's primary checkout is never checked out, modified, or auto-committed. When dir
// is a checkout Syre made, the merge is made there and the user's repository (its
// source) takes it through LocalRemote: no network, and no branch of the user's is
// locked by Syre's checkout.
func MergeBranch(ctx context.Context, dir string, req protocol.GitMergeRequest) protocol.GitMergeResult {
	res := protocol.GitMergeResult{}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		res.Error = "directory is not a git repository"
		return res
	}
	style := strings.TrimSpace(req.Style)
	if style == "" {
		style = "squash"
	}
	if style != "squash" && style != "merge" && style != "rebase" {
		res.Error = fmt.Sprintf("unsupported merge style %q", style)
		return res
	}

	source := strings.TrimSpace(req.SourceBranch)
	if source == "" {
		var err error
		source, err = runGit(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
		if err != nil || source == "" {
			res.Error = "checkout is not on a branch (detached HEAD)"
			return res
		}
	}

	remote := strings.TrimSpace(req.Remote)
	var remoteURL string
	if remote == "" {
		remote, remoteURL = primaryRemote(ctx, dir)
	} else {
		remoteURL, _ = runGit(ctx, dir, "remote", "get-url", remote)
	}
	hasRemote := remote != "" && remoteURL != ""

	target := strings.TrimSpace(req.TargetBranch)
	if target == "" {
		target = detectDefaultBranch(ctx, dir, remote)
	}
	res.TargetBranch = target

	// Never auto-commit or push when a task ran directly in the user's own checkout on the
	// target branch: leave it untouched and tell the user to commit their changes manually.
	if source == target {
		if !IsManagedCheckout(ctx, dir) {
			res.Error = fmt.Sprintf("changes are in your checkout (%s) on %s and were not committed or pushed automatically; commit them manually", dir, target)
			return res
		}
		res.Error = fmt.Sprintf("source branch and target branch are both %s; nothing to merge", target)
		return res
	}

	msg := strings.TrimSpace(req.CommitMessage)
	if msg == "" {
		msg = "Merge task branch"
	}
	if err := commitIfDirty(ctx, dir, msg); err != nil {
		res.Error = fmt.Sprintf("commit uncommitted changes: %v", err)
		return res
	}

	repos, err := reposFor(ctx, dir)
	if err != nil {
		res.Error = err.Error()
		return res
	}

	sourceSHA, err := runGit(ctx, repos.work, "rev-parse", "--verify", "refs/heads/"+source)
	if err != nil || sourceSHA == "" {
		sourceSHA, err = runGit(ctx, dir, "rev-parse", "--verify", source)
		if err != nil || sourceSHA == "" {
			res.Error = fmt.Sprintf("resolve source branch %s: %v", source, err)
			return res
		}
	}

	stackBaseSHA := strings.TrimSpace(req.StackBaseSHA)
	sid := resolveMergeSID(req.TaskSID, dir, source)
	if req.Push && hasRemote {
		return mergeWithRemote(ctx, repos, source, sourceSHA, target, remote, style, msg, sid, stackBaseSHA)
	}
	return mergeLocalOnly(ctx, repos, source, sourceSHA, target, style, msg, sid, stackBaseSHA)
}

func mergeWithRemote(ctx context.Context, repos deliveryRepos, source, sourceSHA, target, remote, style, msg, sid, stackBaseSHA string) protocol.GitMergeResult {
	res := protocol.GitMergeResult{TargetBranch: target}
	root := repos.work

	const maxAttempts = 2
	for attempt := range maxAttempts {
		if _, err := runGit(ctx, root, "fetch", remote, target); err != nil {
			res.Error = fmt.Sprintf("fetch %s/%s: %v", remote, target, err)
			return res
		}
		baseSHA, err := runGit(ctx, root, "rev-parse", "--verify", "refs/remotes/"+remote+"/"+target)
		if err != nil || baseSHA == "" {
			baseSHA, err = runGit(ctx, root, "rev-parse", "--verify", "FETCH_HEAD")
			if err != nil || baseSHA == "" {
				res.Error = fmt.Sprintf("resolve %s/%s: %v", remote, target, err)
				return res
			}
		}

		newSHA, mergeRes, pushErr := runMergeInTempWorktree(ctx, root, source, sourceSHA, target, baseSHA, style, msg, stackBaseSHA, func(tmpWT string) error {
			if beforeDirectPushHook != nil {
				beforeDirectPushHook(attempt)
			}
			_, err := runGit(ctx, tmpWT, "push", remote, "HEAD:refs/heads/"+target)
			return err
		})
		if mergeRes != nil {
			return *mergeRes
		}
		if pushErr != nil {
			if attempt+1 < maxAttempts && isNonFastForwardError(pushErr) {
				continue
			}
			res.Error = fmt.Sprintf("push %s to %s/%s failed: %v", source, remote, target, pushErr)
			return res
		}

		// Keep remote-tracking ref up to date. A failure leaves it behind until the next fetch,
		// which every delivery and stacked checkout does first.
		_, _ = runGit(ctx, root, "update-ref", "refs/remotes/"+remote+"/"+target, newSHA)

		res.MergeSHA = newSHA
		res.Merged = true
		res.Pushed = true

		// The user's repository: its copy of the remote's branch, then its local branch.
		local := repos.local
		done, err := repos.bring(ctx, newSHA, sid)
		if err != nil {
			res.LocalBehind = true
			res.Message = fmt.Sprintf("pushed to %s/%s; could not bring the merge into %s (%v) — pull when ready", remote, target, local, err)
			res.OK = true
			return res
		}
		if repos.managed {
			if _, err := runGit(ctx, local, "remote", "get-url", remote); err == nil {
				_, _ = runGit(ctx, local, "update-ref", "refs/remotes/"+remote+"/"+target, newSHA) // as above: the next fetch there catches up
			}
		}
		wtPath, _ := findBranchWorktree(ctx, local, target)
		if wtPath != "" {
			// Local target is checked out in a worktree (e.g. the user's primary checkout).
			// Never touch it.
			oldLocal, _ := runGit(ctx, local, "rev-parse", "--verify", "refs/heads/"+target)
			if oldLocal != newSHA {
				res.LocalBehind = true
				res.Message = fmt.Sprintf("pushed to %s/%s; your local %s is behind — pull when ready", remote, target, target)
			}
		} else if err := updateLocalRefIfNotCheckedOut(ctx, local, target, newSHA); err != nil {
			res.LocalBehind = true
			res.Message = fmt.Sprintf("pushed to %s/%s; could not advance your local %s (%v) — pull when ready", remote, target, target, err)
		}
		done()
		res.OK = true
		return res
	}

	res.Error = fmt.Sprintf("push to %s/%s failed after retry", remote, target)
	return res
}

func mergeLocalOnly(ctx context.Context, repos deliveryRepos, source, sourceSHA, target, style, msg, sid, stackBaseSHA string) protocol.GitMergeResult {
	res := protocol.GitMergeResult{TargetBranch: target}
	root := repos.local

	oldTargetSHA, err := runGit(ctx, root, "rev-parse", "--verify", "refs/heads/"+target)
	if err != nil || oldTargetSHA == "" {
		res.Error = fmt.Sprintf("resolve local target branch %s: %v", target, err)
		return res
	}
	if repos.managed {
		// The checkout merges onto the user's target as it is now.
		if _, err := runGit(ctx, repos.work, "fetch", "--quiet", "--no-tags", LocalRemote, "refs/heads/"+target); err != nil {
			res.Error = fmt.Sprintf("fetch %s from %s: %v", target, root, err)
			return res
		}
	}

	newSHA, mergeRes, _ := runMergeInTempWorktree(ctx, repos.work, source, sourceSHA, target, oldTargetSHA, style, msg, stackBaseSHA, nil)
	if mergeRes != nil {
		return *mergeRes
	}
	done, err := repos.bring(ctx, newSHA, sid)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer done()

	wtPath, err := findBranchWorktree(ctx, root, target)
	if err != nil {
		res.Error = fmt.Sprintf("inspect worktrees: %v", err)
		return res
	}

	if wtPath == "" {
		// Target branch is not checked out anywhere: safely advance refs/heads/<target>
		// guarded by the old SHA.
		if _, err := runGit(ctx, root, "update-ref", "refs/heads/"+target, newSHA, oldTargetSHA); err != nil {
			res.Error = fmt.Sprintf("update %s: %v", target, err)
			return res
		}
		res.OK = true
		res.Merged = true
		res.MergeSHA = newSHA
		return res
	}

	// Target branch is checked out in wtPath. Check whether wtPath is clean.
	clean, err := isCheckoutClean(ctx, wtPath)
	if err != nil {
		res.Error = fmt.Sprintf("inspect %s checkout: %v", target, err)
		return res
	}
	if clean {
		// Clean checkout: fast-forward it in place.
		if _, err := runGit(ctx, wtPath, "merge", "--ff-only", newSHA); err != nil {
			res.Error = fmt.Sprintf("fast-forward %s: %v", target, err)
			return res
		}
		res.OK = true
		res.Merged = true
		res.MergeSHA = newSHA
		return res
	}

	// Dirty checkout: do NOT touch wtPath. Save the merge on syre/merged/<sid>.
	mergedBranch := "syre/merged/" + sid
	if _, err := runGit(ctx, root, "update-ref", "refs/heads/"+mergedBranch, newSHA); err != nil {
		res.Error = fmt.Sprintf("create %s: %v", mergedBranch, err)
		return res
	}
	res.OK = true
	res.Merged = true
	res.MergeSHA = newSHA
	res.MergedBranch = mergedBranch
	res.Message = fmt.Sprintf("%s is checked out with uncommitted changes; the merge is ready on branch %s — fast-forward %s when you're ready", target, mergedBranch, target)
	return res
}

// runMergeInTempWorktree creates an ephemeral detached worktree, performs the requested
// merge style (squash/merge/rebase), runs optional afterMerge(tmpWT) (such as git push),
// and unconditionally removes the temp worktree before returning.
func runMergeInTempWorktree(
	ctx context.Context,
	root, source, sourceSHA, target, baseSHA, style, msg, stackBaseSHA string,
	afterMerge func(tmpWT string) error,
) (newSHA string, earlyRes *protocol.GitMergeResult, afterErr error) {
	tmpParent, err := os.MkdirTemp(TempDir(), "syre-merge-*")
	if err != nil {
		r := protocol.GitMergeResult{TargetBranch: target, Error: fmt.Sprintf("create temp merge dir: %v", err)}
		return "", &r, nil
	}
	tmpWT := filepath.Join(tmpParent, "wt")
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		// Best effort: a temp worktree git could not remove is pruned by the next
		// delivery's "worktree prune", and its files live under the OS temp dir.
		_, _ = runGit(cleanCtx, root, "worktree", "remove", "--force", tmpWT)
		_, _ = runGit(cleanCtx, root, "worktree", "prune")
		_ = os.RemoveAll(tmpParent)
	}()

	// When delivering a stacked branch whose blockers have already merged into target,
	// replay only the commits after stackBaseSHA onto baseSHA first so squash-merged
	// blocker commits do not conflict or duplicate.
	retarget := false
	if stackBaseSHA != "" && stackBaseSHA != baseSHA {
		if _, ancErr := runGit(ctx, root, "merge-base", "--is-ancestor", stackBaseSHA, sourceSHA); ancErr == nil {
			retarget = true
		}
	}

	startPoint := baseSHA
	if style == "rebase" || retarget {
		startPoint = sourceSHA
	}
	if _, err := runGit(ctx, root, "worktree", "add", "--detach", tmpWT, startPoint); err != nil {
		r := protocol.GitMergeResult{TargetBranch: target, Error: fmt.Sprintf("create temp merge worktree: %v", err)}
		return "", &r, nil
	}

	m := &tempMerge{tmpWT: tmpWT, source: source, sourceSHA: sourceSHA, target: target, baseSHA: baseSHA, style: style, msg: msg, stackBaseSHA: stackBaseSHA}
	if retarget {
		if res := m.retarget(ctx); res != nil {
			return "", res, nil
		}
	}
	if res := m.merge(ctx); res != nil {
		return "", res, nil
	}

	newSHA, err = CurrentSHA(ctx, tmpWT)
	if err != nil || newSHA == "" {
		r := protocol.GitMergeResult{TargetBranch: target, Error: "could not determine merge commit SHA"}
		return "", &r, nil
	}

	if afterMerge != nil {
		if err := afterMerge(tmpWT); err != nil {
			return newSHA, nil, err
		}
	}
	return newSHA, nil, nil
}

// tempMerge is one merge runMergeInTempWorktree performs in its temp worktree.
// Each phase answers the result to return early with, or nil to go on.
type tempMerge struct {
	tmpWT             string
	source, sourceSHA string
	target, baseSHA   string
	style, msg        string
	stackBaseSHA      string
	retargeted        bool // sourceSHA is the stack replayed onto baseSHA
}

// failed is an early result carrying errText.
func (m *tempMerge) failed(errText string) *protocol.GitMergeResult {
	return &protocol.GitMergeResult{TargetBranch: m.target, Error: errText}
}

// conflict is the early result of a failed git step: the conflicted files
// (described with format over source, target and the files) when there are
// any, else err; abort undoes the step (the temp worktree is removed on return).
func (m *tempMerge) conflict(ctx context.Context, err error, abort []string, format string) *protocol.GitMergeResult {
	res := protocol.GitMergeResult{TargetBranch: m.target}
	res.Conflict, res.ConflictFiles = conflictFiles(ctx, m.tmpWT)
	_, _ = runGit(ctx, m.tmpWT, abort...)
	if res.Conflict {
		res.Error = fmt.Sprintf(format, m.source, m.target, strings.Join(res.ConflictFiles, ", "))
	} else {
		res.Error = err.Error()
	}
	return &res
}

// retarget replays the commits after stackBaseSHA onto baseSHA, makes the
// result the source, and (unless rebasing) checks out baseSHA to merge it into.
func (m *tempMerge) retarget(ctx context.Context) *protocol.GitMergeResult {
	if err := requireGitIdentity(ctx, m.tmpWT); err != nil {
		return m.failed(err.Error())
	}
	if _, err := runGit(ctx, m.tmpWT, "rebase", "--onto", m.baseSHA, m.stackBaseSHA); err != nil {
		return m.conflict(ctx, err, []string{"rebase", "--abort"}, "rebase conflict retargeting %s onto %s (%s)")
	}
	rebasedSHA, err := CurrentSHA(ctx, m.tmpWT)
	if err != nil || rebasedSHA == "" {
		return m.failed("could not determine rebased commit SHA")
	}
	m.sourceSHA = rebasedSHA
	m.retargeted = true
	if m.style != "rebase" {
		if _, err := runGit(ctx, m.tmpWT, "checkout", "--detach", m.baseSHA); err != nil {
			return m.failed(fmt.Sprintf("checkout base after retarget: %v", err))
		}
	}
	return nil
}

// merge performs the merge style in the temp worktree.
func (m *tempMerge) merge(ctx context.Context) *protocol.GitMergeResult {
	switch m.style {
	case "squash":
		return m.squash(ctx)
	case "merge":
		return m.mergeCommit(ctx)
	case "rebase":
		return m.rebase(ctx)
	}
	return nil
}

// squash squash-merges the source and commits it when anything is staged.
func (m *tempMerge) squash(ctx context.Context) *protocol.GitMergeResult {
	if _, err := runGit(ctx, m.tmpWT, "merge", "--squash", m.sourceSHA); err != nil {
		return m.conflict(ctx, err, []string{"reset", "--merge"}, "squash-merge conflict merging %s into %s (%s)")
	}
	if st, _ := runGit(ctx, m.tmpWT, "diff", "--cached", "--name-only"); st != "" {
		if err := commitStaged(ctx, m.tmpWT, m.msg); err != nil {
			return m.failed(fmt.Sprintf("commit squash merge: %v", err))
		}
	}
	return nil
}

// mergeCommit merges the source with a merge commit.
func (m *tempMerge) mergeCommit(ctx context.Context) *protocol.GitMergeResult {
	if err := requireGitIdentity(ctx, m.tmpWT); err != nil {
		return m.failed(err.Error())
	}
	if _, err := runGit(ctx, m.tmpWT, "merge", "--no-ff", "-m", m.msg, m.sourceSHA); err != nil {
		return m.conflict(ctx, err, []string{"merge", "--abort"}, "merge conflict merging %s into %s (%s)")
	}
	return nil
}

// rebase rebases the source onto baseSHA, unless retarget already did.
func (m *tempMerge) rebase(ctx context.Context) *protocol.GitMergeResult {
	if m.retargeted {
		return nil
	}
	if err := requireGitIdentity(ctx, m.tmpWT); err != nil {
		return m.failed(err.Error())
	}
	if _, err := runGit(ctx, m.tmpWT, "rebase", m.baseSHA); err != nil {
		return m.conflict(ctx, err, []string{"rebase", "--abort"}, "rebase conflict rebasing %s onto %s (%s)")
	}
	return nil
}

func updateLocalRefIfNotCheckedOut(ctx context.Context, root, target, newSHA string) error {
	oldLocal, err := runGit(ctx, root, "rev-parse", "--verify", "refs/heads/"+target)
	if err != nil || oldLocal == "" {
		// No local branch yet: create it at the merge.
		_, err := runGit(ctx, root, "update-ref", "refs/heads/"+target, newSHA, strings.Repeat("0", 40))
		return err
	}
	if oldLocal == newSHA {
		return nil
	}
	// Only advance if oldLocal is an ancestor of newSHA (never discard unpushed local commits).
	if _, err := runGit(ctx, root, "merge-base", "--is-ancestor", oldLocal, newSHA); err == nil {
		_, err := runGit(ctx, root, "update-ref", "refs/heads/"+target, newSHA, oldLocal)
		return err
	}
	return nil
}

// findBranchWorktree returns the worktree path where refs/heads/<branch> is currently
// checked out, or "" if it is not checked out in any worktree.
func findBranchWorktree(ctx context.Context, dir, branch string) (string, error) {
	out, err := runGitRaw(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	wantRef := "refs/heads/" + branch
	var curPath string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			curPath = ""
			continue
		}
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			curPath = p
		} else if br, ok := strings.CutPrefix(line, "branch "); ok {
			if br == wantRef && curPath != "" {
				return curPath, nil
			}
		}
	}
	return "", nil
}

// isCheckoutClean reports whether dir has no uncommitted changes.
func isCheckoutClean(ctx context.Context, dir string) (bool, error) {
	st, err := runGitRaw(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(st) == "", nil
}

func isNonFastForwardError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "non-fast-forward") ||
		strings.Contains(msg, "fetch first") ||
		strings.Contains(msg, "[rejected]")
}

func resolveMergeSID(taskSID, dir, source string) string {
	sid := strings.TrimSpace(taskSID)
	if sid == "" {
		sid = filepath.Base(filepath.Clean(dir))
	}
	if sid == "" || sid == "." || sid == string(filepath.Separator) {
		sid = source
	}
	sid = strings.ReplaceAll(sid, "/", "-")
	sid = strings.ReplaceAll(sid, "\\", "-")
	sid = strings.ReplaceAll(sid, " ", "-")
	return sid
}

// TempDir is where Syre puts scratch repositories, worktrees and bundles: /var/tmp on
// Unix (on disk; /tmp is often RAM-backed), else the OS's temp dir.
func TempDir() string {
	// /var/tmp only on Unix: on Windows "/var/tmp" resolves to a drive-relative path
	// (C:\var\tmp may even exist) that git cannot use.
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	if fi, err := os.Stat("/var/tmp"); err == nil && fi.IsDir() {
		return "/var/tmp"
	}
	return os.TempDir()
}

func commitStaged(ctx context.Context, dir, msg string) error {
	if err := requireGitIdentity(ctx, dir); err != nil {
		return err
	}
	_, err := runGit(ctx, dir, "commit", "-m", msg)
	return err
}

func conflictFiles(ctx context.Context, dir string) (bool, []string) {
	out, err := runGit(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil || out == "" {
		return false, nil
	}
	var files []string
	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.TrimSpace(line); f != "" {
			files = append(files, f)
		}
	}
	return len(files) > 0, files
}
