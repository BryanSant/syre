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
	"github.com/BryanSant/syre/internal/worker/checkout"
)

// provisionedBindings is the result of provisioning per-repo checkouts under
// <workdirRoot>/.syre/checkouts/<sid>/<repoName> (docs/design/checkouts.md).
type provisionedBindings struct {
	workdir          string
	worktrees        []protocol.TaskWorktree
	worktreeBaseSHAs map[string]string
	baseSHA          string
	// created are the checkouts this provisioning made (a reused one is not).
	created []string
}

// undo removes the checkouts newly made by provisionBindings (e.g. when launch fails).
func (p *provisionedBindings) undo(logger *slog.Logger, ownerID string) {
	if p == nil || len(p.created) == 0 {
		return
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer ccancel()
	for _, path := range p.created {
		// Nothing ran in it: its branch is not kept.
		if err := gitutil.RemoveCheckout(cctx, path, false); err != nil && logger != nil {
			logger.Warn("failed to remove a checkout after launch failure", "owner_id", ownerID, "path", path, "err", err)
		}
	}
	p.created = nil
}

// resolveWorkdirRoot picks the base directory under which Syre's checkouts
// (<root>/.syre/checkouts/<sid>/<repo name>), clones (<root>/.syre/clones/<repo name>)
// and linked files (<root>/.syre/linked/<repo name>) live.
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

// provisionBindings makes (or, when reuseExisting is true, reuses) a checkout per binding
// at <root>/.syre/checkouts/<sid>/<repoName>: a local clone of the machine's checkout of
// the repo, else of its clone under <root>/.syre/clones. A new checkout is prepared from
// the repo's .syre/checkout.toml at its base commit before anything runs in it; a failed
// prep is a *checkout.Error. On error it removes the checkouts it made. sid names the
// checkouts' directory (the issue's, else the task's); issueSID is the issue they work
// for ("" for none).
func provisionBindings(
	ctx context.Context,
	allowedRoots []string,
	requestedRoot string,
	sid, issueSID string,
	bindings []protocol.TaskRepoBinding,
	reuseExisting bool,
	cloner repoCloner,
	logger *slog.Logger,
) (*provisionedBindings, error) {
	workdirRoot, err := resolveWorkdirRoot(requestedRoot, allowedRoots)
	if err != nil {
		return nil, fmt.Errorf("workdir root resolution failed: %w", err)
	}
	sid = strings.TrimSpace(sid)
	if err := gitutil.ValidatePathSegment(sid); err != nil {
		return nil, fmt.Errorf("invalid checkout directory name %q: %w", sid, err)
	}
	// An issue's chat reopened on this machine (a dormant chat resumed, a syred restarted)
	// asks for its own issue folder, its cwd since its first open: its checkouts are
	// provisioned again in the root that holds that folder, not nested inside it.
	if parent := filepath.Dir(filepath.Dir(filepath.Dir(workdirRoot))); gitutil.CheckoutWorkdir(parent, sid) == workdirRoot {
		workdirRoot = parent
	}
	workdir := gitutil.CheckoutWorkdir(workdirRoot, sid)
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return nil, fmt.Errorf("create the checkouts' directory failed: %w", err)
	}

	res := &provisionedBindings{
		workdir:          workdir,
		worktrees:        make([]protocol.TaskWorktree, 0, len(bindings)),
		worktreeBaseSHAs: make(map[string]string, len(bindings)),
	}
	fail := func(err error) (*provisionedBindings, error) {
		res.undo(logger, sid)
		_ = os.Remove(workdir) // only when empty: a reused checkout keeps it
		return nil, err
	}

	for _, b := range bindings {
		repoName := strings.TrimSpace(b.RepoName)
		if err := gitutil.ValidatePathSegment(repoName); err != nil {
			return fail(fmt.Errorf("invalid binding repo name %q: %w", b.RepoName, err))
		}
		var repoRoot, userCheckout string
		if checkoutPath := strings.TrimSpace(b.CheckoutPath); checkoutPath != "" {
			validCheckout, vErr := gitutil.ValidateWorkdir(checkoutPath, allowedRoots)
			if vErr != nil {
				return fail(fmt.Errorf("checkout validation failed for %s: %w", repoName, vErr))
			}
			top, isGit := gitutil.IsGitRepo(ctx, validCheckout)
			if !isGit {
				return fail(fmt.Errorf("checkout %s for repo %s is not a git repository", validCheckout, repoName))
			}
			repoRoot, userCheckout = filepath.FromSlash(top), filepath.FromSlash(top)
		} else {
			if strings.TrimSpace(b.RemoteURL) == "" {
				return fail(fmt.Errorf("binding %s has neither checkout_path nor remote_url", repoName))
			}
			cloneDir := gitutil.CloneDir(workdirRoot, repoName)
			if cloneErr := cloner.clone(ctx, b.RemoteURL, cloneDir, b.Hosted); cloneErr != nil {
				return fail(fmt.Errorf("git clone failed for %s: %w", repoName, cloneErr))
			}
			top, isGit := gitutil.IsGitRepo(ctx, cloneDir)
			if !isGit {
				return fail(fmt.Errorf("cloned directory %s for repo %s is not a git repository", cloneDir, repoName))
			}
			repoRoot = filepath.FromSlash(top)
		}

		targetBranch := strings.TrimSpace(b.TargetBranch)
		if targetBranch == "" {
			targetBranch = "syre/" + sid
		}
		path := gitutil.CheckoutPath(workdirRoot, sid, repoName)

		wt := protocol.TaskWorktree{RepoName: repoName, CheckoutPath: repoRoot, WorktreePath: path, Branch: targetBranch}
		reused := false
		if reuseExisting {
			if top, isGit := gitutil.IsGitRepo(ctx, path); isGit {
				baseSHA, err := gitutil.CurrentSHA(ctx, repoRoot)
				if errors.Is(err, gitutil.ErrNoCommits) {
					baseSHA, err = gitutil.CurrentSHA(ctx, top)
				}
				if err != nil && !errors.Is(err, gitutil.ErrNoCommits) {
					return fail(fmt.Errorf("read the base commit of %s: %w", repoName, err))
				}
				wt.WorktreePath, wt.BaseSHA, reused = filepath.FromSlash(top), baseSHA, true
			}
		}
		if !reused {
			co, err := gitutil.CreateCheckout(ctx, gitutil.CheckoutSpec{Source: repoRoot, Path: path, BaseBranch: b.BaseBranch, Branch: targetBranch, StackOn: b.StackOn})
			if err != nil {
				var conflictErr *gitutil.StackConflictError
				if errors.As(err, &conflictErr) {
					conflictErr.RepoName = repoName
					return fail(conflictErr)
				}
				return fail(fmt.Errorf("checkout setup failed for %s: %w", repoName, err))
			}
			res.created = append(res.created, co.Path)
			wt.WorktreePath, wt.BaseSHA = co.Path, co.BaseSHA
			prep, err := checkout.Prepare(ctx, checkout.Options{
				Checkout: co.Path, Base: co.BaseSHA, Repo: repoName, Source: repoRoot, UserCheckout: userCheckout,
				LinkedDir: gitutil.LinkedSourceDir(workdirRoot, repoName), Branch: targetBranch, Issue: issueSID,
			})
			if err != nil {
				return fail(err)
			}
			wt.Prep = prep
		}

		res.worktrees = append(res.worktrees, wt)
		res.worktreeBaseSHAs[repoName] = wt.BaseSHA
		if res.baseSHA == "" {
			res.baseSHA = wt.BaseSHA
		}
	}

	return res, nil
}
