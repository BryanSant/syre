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
	checkouts        []protocol.TaskCheckout
	checkoutBaseSHAs map[string]string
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
// (<root>/.syre/checkouts/<sid>/<repo name>), clones (<root>/.syre/clones/<repo id>)
// and linked files (<root>/.syre/linked/<repo id>) live.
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
	// download fetches a blob of the hub's (a checkout start's bundle) into dst (nil: no
	// link to download over).
	download func(ctx context.Context, scope, digest, dst string) (int64, error)
}

// fetchStart brings a checkout start's commits (an epic's integration branch from the
// hub's shadow repo) into repoRoot: its bundle, downloaded over the link, fetched under
// refs/syre/place/ (dropped by the caller). A repository that lacks a commit the bundle
// assumes fetches its remote first.
func (c repoCloner) fetchStart(ctx context.Context, repoRoot string, s protocol.CheckoutStart) error {
	want := []string{s.Commit}
	if s.Merge != "" {
		want = append(want, s.Merge)
	}
	have, err := gitutil.HaveObjects(ctx, repoRoot, want)
	if err != nil {
		return err
	}
	if len(have) == len(want) || s.Bundle == nil {
		return nil
	}
	if c.download == nil {
		return errors.New("no link to download the checkout's start from the hub")
	}
	tmp, err := os.MkdirTemp("", "syre-start-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }() // fetched (or useless) by then
	file := filepath.Join(tmp, "start.bundle")
	if _, err := c.download(ctx, s.Scope, s.Bundle.Digest, file); err != nil {
		return fmt.Errorf("download the checkout's start: %w", err)
	}
	err = gitutil.FetchSnapshotBundle(ctx, repoRoot, file)
	if errors.Is(err, gitutil.ErrBundlePrerequisite) {
		if ferr := gitutil.FetchPrimaryRemote(ctx, repoRoot); ferr == nil {
			err = gitutil.FetchSnapshotBundle(ctx, repoRoot, file)
		}
	}
	return err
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
// linkedDir is the repo's shared folder for linked files, "" for a binding the hub has no
// repo for (a plain task in the person's own checkout, which is the files' only source).
func linkedDir(root, repoID string) string {
	key, err := gitutil.RepoDirKey(repoID)
	if err != nil {
		return ""
	}
	return gitutil.LinkedSourceDir(root, key)
}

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
		checkouts:        make([]protocol.TaskCheckout, 0, len(bindings)),
		checkoutBaseSHAs: make(map[string]string, len(bindings)),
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
			key, kErr := gitutil.RepoDirKey(b.RepoID)
			if kErr != nil {
				return fail(fmt.Errorf("binding %s: %w", repoName, kErr))
			}
			cloneDir := gitutil.CloneDir(workdirRoot, key)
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

		wt := protocol.TaskCheckout{RepoName: repoName, SourcePath: repoRoot, Path: path, Branch: targetBranch}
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
				wt.Path, wt.BaseSHA, reused = filepath.FromSlash(top), baseSHA, true
			}
		}
		if !reused {
			spec := gitutil.CheckoutSpec{Source: repoRoot, Path: path, BaseBranch: b.BaseBranch, Branch: targetBranch, StackOn: b.StackOn}
			if b.Start != nil {
				// An epic's child starts from the epic's integration branch.
				if err := cloner.fetchStart(ctx, repoRoot, *b.Start); err != nil {
					return fail(fmt.Errorf("checkout setup failed for %s: %w", repoName, err))
				}
				spec.BaseBranch, spec.StackOn, spec.Commit = "", nil, b.Start.Commit
			}
			co, err := gitutil.CreateCheckout(ctx, spec)
			if b.Start != nil {
				if derr := gitutil.DeleteRefsUnder(context.WithoutCancel(ctx), repoRoot, "refs/syre/place/"); derr != nil && logger != nil {
					logger.Debug("drop a checkout start's refs failed", "repo", repoName, "err", derr)
				}
			}
			if err != nil {
				var conflictErr *gitutil.StackConflictError
				if errors.As(err, &conflictErr) {
					conflictErr.RepoName = repoName
					return fail(conflictErr)
				}
				return fail(fmt.Errorf("checkout setup failed for %s: %w", repoName, err))
			}
			res.created = append(res.created, co.Path)
			wt.Path, wt.BaseSHA = co.Path, co.BaseSHA
			if b.Start != nil && b.Start.Merge != "" {
				// The merge the agent is to finish: its conflicts are left in the checkout.
				if err := gitutil.StartMerge(ctx, co.Path, b.Start.Merge); err != nil {
					return fail(fmt.Errorf("start the merge in %s: %w", repoName, err))
				}
			}
			prep, err := checkout.Prepare(ctx, checkout.Options{
				Checkout: co.Path, Base: co.BaseSHA, Repo: repoName, Source: repoRoot, UserCheckout: userCheckout,
				LinkedDir: linkedDir(workdirRoot, b.RepoID), Branch: targetBranch, Issue: issueSID,
			})
			if err != nil {
				return fail(err)
			}
			wt.Prep = prep
		}

		res.checkouts = append(res.checkouts, wt)
		res.checkoutBaseSHAs[repoName] = wt.BaseSHA
		if res.baseSHA == "" {
			res.baseSHA = wt.BaseSHA
		}
	}

	return res, nil
}
