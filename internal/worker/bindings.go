package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// provisionedBindings is the result of provisioning per-repo worktrees under
// <workdirRoot>/.syre/issues/<issueDirName>/<repoName>.
type provisionedBindings struct {
	workdir          string
	worktrees        []protocol.TaskWorktree
	worktreeBaseSHAs map[string]string
	baseSHA          string
	created          []gitutil.WorktreeInfo
}

// undo removes any worktrees newly created by provisionBindings (e.g. when launch fails).
func (p *provisionedBindings) undo(logger *slog.Logger, ownerID string) {
	if p == nil || (len(p.created) == 0 && p.workdir == "") {
		return
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer ccancel()
	for _, info := range p.created {
		// RemoveTaskWorktree reaps the decision checkpoints too, and reports it when it can't.
		if rmErr := gitutil.RemoveTaskWorktree(cctx, info); rmErr != nil && logger != nil {
			logger.Warn("failed to remove worktree after launch failure", "owner_id", ownerID, "path", info.Path, "err", rmErr)
		}
	}
	if len(p.created) > 0 && p.workdir != "" {
		_ = os.Remove(p.workdir) // only when empty: a worktree that could not be removed keeps it, and is logged above
	}
}

// resolveWorkdirRoot picks the base directory under which per-issue workdirs
// (<root>/.syre/issues/<issue sid>/<repo name>) and clones
// (<root>/.syre/clones/<repo name>) live.
// Under go test the ~/src default is refused so a test cannot create it.
func resolveWorkdirRoot(requested string, allowedRoots []string) (string, error) {
	return resolveWorkdirRootAllowHome(requested, allowedRoots, !testing.Testing())
}

// peekWorkdirRoot is resolveWorkdirRoot for reporting only: the default folder is named
// but not created, so ~/src exists only once something is first put there (SYR-F5AC0).
func peekWorkdirRoot(requested string, allowedRoots []string) (string, error) {
	return resolveWorkdirRootOpts(requested, allowedRoots, !testing.Testing(), false)
}

func resolveWorkdirRootAllowHome(requested string, allowedRoots []string, allowHome bool) (string, error) {
	return resolveWorkdirRootOpts(requested, allowedRoots, allowHome, true)
}

func resolveWorkdirRootOpts(requested string, allowedRoots []string, allowHome, create bool) (string, error) {
	if strings.TrimSpace(requested) != "" {
		return gitutil.ValidateWorkdir(requested, allowedRoots)
	}
	if len(allowedRoots) > 0 {
		root := gitutil.ExpandHome(allowedRoots[0])
		return ensureWorkdirRoot(root, allowedRoots, create)
	}
	if !allowHome {
		return "", fmt.Errorf("workdir root is unset; the ~/src default is disabled under test")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return os.TempDir(), nil //nolint:nilerr // no home directory: fall back to the temp dir
	}
	return ensureWorkdirRoot(filepath.Join(home, "src"), allowedRoots, create)
}

// ensureWorkdirRoot creates root (when create) and validates it. Without create a missing
// root is returned as it is.
func ensureWorkdirRoot(root string, allowedRoots []string, create bool) (string, error) {
	if !create {
		if _, err := os.Stat(root); err != nil {
			return root, nil //nolint:nilerr // a missing root is returned as it is
		}
		return gitutil.ValidateWorkdir(root, allowedRoots)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	return gitutil.ValidateWorkdir(root, allowedRoots)
}

// provisionBindings creates (or, when reuseExisting is true, reuses) per-repo worktrees
// under <root>/.syre/issues/<issueDirName>/<repoName> for every binding. On error it
// cleans up any worktrees created earlier in the same call.
// repoCloner clones the repos a binding or a pipeline run names when the machine has
// no checkout of them.
type repoCloner struct {
	// gitHelper is the credential helper of clones of the hub's hosted repos
	// (WorkerConfig.GitCredentialHelper; "" for none).
	gitHelper string
}

// clone clones remoteURL into dir (or brings a clone there up to date). A hosted repo's
// clone asks syred for the machine credential (`syred git-credential`), so the agent's
// fetches and the delivery's push authenticate as the machine.
func (c repoCloner) clone(ctx context.Context, remoteURL, dir string, hosted bool) error {
	if hosted {
		return gitutil.CloneRepoWith(ctx, remoteURL, dir, gitutil.CloneOptions{CredentialHelper: c.gitHelper})
	}
	return gitutil.CloneRepo(ctx, remoteURL, dir)
}

func provisionBindings(
	ctx context.Context,
	allowedRoots []string,
	requestedRoot string,
	issueDirName string,
	bindings []protocol.TaskRepoBinding,
	reuseExisting bool,
	cloner repoCloner,
	logger *slog.Logger,
) (*provisionedBindings, error) {
	workdirRoot, err := resolveWorkdirRoot(requestedRoot, allowedRoots)
	if err != nil {
		return nil, fmt.Errorf("workdir root resolution failed: %w", err)
	}
	issueDirName = strings.TrimSpace(issueDirName)
	if err := gitutil.ValidatePathSegment(issueDirName); err != nil {
		return nil, fmt.Errorf("invalid issue directory name %q: %w", issueDirName, err)
	}
	// An issue's chat reopened on this machine (a dormant chat resumed, a syred restarted)
	// asks for its own issue folder, its cwd since its first open: its worktrees are
	// provisioned again in the root that holds that folder, not nested inside it.
	if parent := filepath.Dir(filepath.Dir(filepath.Dir(workdirRoot))); gitutil.IssueWorkdir(parent, issueDirName) == workdirRoot {
		workdirRoot = parent
	}
	issueWorkdir := gitutil.IssueWorkdir(workdirRoot, issueDirName)
	if err := os.MkdirAll(issueWorkdir, 0o755); err != nil {
		return nil, fmt.Errorf("create issue workdir failed: %w", err)
	}

	res := &provisionedBindings{
		workdir:          issueWorkdir,
		worktrees:        make([]protocol.TaskWorktree, 0, len(bindings)),
		worktreeBaseSHAs: make(map[string]string, len(bindings)),
	}

	for _, b := range bindings {
		repoName := strings.TrimSpace(b.RepoName)
		if err := gitutil.ValidatePathSegment(repoName); err != nil {
			res.undo(logger, issueDirName)
			return nil, fmt.Errorf("invalid binding repo name %q: %w", b.RepoName, err)
		}
		checkoutPath := strings.TrimSpace(b.CheckoutPath)
		var repoRoot string
		if checkoutPath != "" {
			validCheckout, vErr := gitutil.ValidateWorkdir(checkoutPath, allowedRoots)
			if vErr != nil {
				res.undo(logger, issueDirName)
				return nil, fmt.Errorf("checkout validation failed for %s: %w", repoName, vErr)
			}
			top, isGit := gitutil.IsGitRepo(ctx, validCheckout)
			if !isGit {
				res.undo(logger, issueDirName)
				return nil, fmt.Errorf("checkout %s for repo %s is not a git repository", validCheckout, repoName)
			}
			repoRoot = top
		} else {
			if strings.TrimSpace(b.RemoteURL) == "" {
				res.undo(logger, issueDirName)
				return nil, fmt.Errorf("binding %s has neither checkout_path nor remote_url", repoName)
			}
			cloneDir := gitutil.CloneDir(workdirRoot, repoName)
			if cloneErr := cloner.clone(ctx, b.RemoteURL, cloneDir, b.Hosted); cloneErr != nil {
				res.undo(logger, issueDirName)
				return nil, fmt.Errorf("git clone failed for %s: %w", repoName, cloneErr)
			}
			top, isGit := gitutil.IsGitRepo(ctx, cloneDir)
			if !isGit {
				res.undo(logger, issueDirName)
				return nil, fmt.Errorf("cloned directory %s for repo %s is not a git repository", cloneDir, repoName)
			}
			repoRoot = top
		}

		targetBranch := strings.TrimSpace(b.TargetBranch)
		if targetBranch == "" {
			targetBranch = "syre/" + issueDirName
		}
		wtPath := filepath.Join(issueWorkdir, repoName)

		var info gitutil.WorktreeInfo
		if reuseExisting {
			if top, isGit := gitutil.IsGitRepo(ctx, wtPath); isGit {
				baseSHA, err := gitutil.CurrentSHA(ctx, repoRoot)
				if errors.Is(err, gitutil.ErrNoCommits) {
					baseSHA, err = gitutil.CurrentSHA(ctx, top)
				}
				if err != nil && !errors.Is(err, gitutil.ErrNoCommits) {
					res.undo(logger, issueDirName)
					return nil, fmt.Errorf("read the base commit of %s: %w", repoName, err)
				}
				info = gitutil.WorktreeInfo{
					Path:     top,
					BaseSHA:  baseSHA,
					RepoRoot: repoRoot,
					Branch:   targetBranch,
				}
			}
		}
		if info.Path == "" {
			var wtErr error
			info, wtErr = gitutil.CreateStackedWorktreeAt(ctx, repoRoot, wtPath, b.BaseBranch, targetBranch, b.StackOn)
			if wtErr != nil {
				res.undo(logger, issueDirName)
				var conflictErr *gitutil.StackConflictError
				if errors.As(wtErr, &conflictErr) {
					conflictErr.RepoName = repoName
					return nil, conflictErr
				}
				return nil, fmt.Errorf("git worktree setup failed for %s: %w", repoName, wtErr)
			}
			res.created = append(res.created, info)
		}

		res.worktrees = append(res.worktrees, protocol.TaskWorktree{
			RepoName:     repoName,
			CheckoutPath: repoRoot,
			WorktreePath: info.Path,
			Branch:       targetBranch,
			BaseSHA:      info.BaseSHA,
		})
		res.worktreeBaseSHAs[repoName] = info.BaseSHA
		if res.baseSHA == "" {
			res.baseSHA = info.BaseSHA
		}
	}

	return res, nil
}
