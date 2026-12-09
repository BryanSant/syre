// Package snapshot is the snapshot domain's syred side (docs/design/snapshots.md; the
// hub's side is internal/snapshot). The chat manager snapshots a chat's checkouts as each
// turn starts and ends (internal/worker/chat/snapshots.go) and hands the turn's record
// here: Record spools it to the hub as snapshot.turn. The hub then pulls each turn's
// objects (snapshot.pull: a bundle of the turn's refs, put into its blob store over the
// link), says when it stored them (snapshot.stored: the turn's local refs go), reaps a
// deleted chat's refs (snapshot.reap) and restores turns (snapshot.restore: a fork's new
// checkout, or a revert of the chat's own).
package snapshot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/checkout"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// Dir is the module's directory under syred's state directory (bundles in transit).
const Dir = "snapshots"

// Bounds of the work a hub message starts.
const (
	pullTimeout    = 10 * time.Minute
	restoreTimeout = 15 * time.Minute
)

// Host is what the module needs of the daemon.
type Host interface {
	// Send sends a message to the hub (snapshot.turn goes through the spool).
	Send(msgType string, payload any)
	// Upload puts file (its digest and size known) into the hub's blob store for scope.
	Upload(ctx context.Context, scope, name, file, digest string, size int64) error
	// Download fetches the hub's blob digest for scope into the file dst.
	Download(ctx context.Context, scope, digest, dst string) (int64, error)
	// StateDir is syred's state directory.
	StateDir() string
	// WorkdirRoot is the folder Syre's checkouts live under.
	WorkdirRoot() (string, error)
	// ValidateDir checks a folder the hub names is an existing one syred may work in, and
	// returns it resolved.
	ValidateDir(dir string) (string, error)
	// Clone clones remoteURL into dir (or brings a clone there up to date).
	Clone(ctx context.Context, remoteURL, dir string, hosted bool) error
}

// Module is the snapshot domain's syred side.
type Module struct {
	host   Host
	logger *slog.Logger
}

// NewModule registers the module with r.
func NewModule(r *hublink.Registry, host Host, logger *slog.Logger) *Module {
	m := &Module{host: host, logger: cmp.Or(logger, slog.Default())}
	r.Spool(protocol.MsgSnapshotTurn, spool.ClassFinalStatus)
	r.Handle(protocol.MsgSnapshotPull, m.onPull)
	r.Handle(protocol.MsgSnapshotStored, m.onStored)
	r.Handle(protocol.MsgSnapshotReap, m.onReap)
	r.Handle(protocol.MsgSnapshotRestore, m.onRestore)
	r.Handle(protocol.MsgSnapshotCapture, m.onCapture)
	return m
}

func (m *Module) onCapture(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotCapture](env)
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, pullTimeout) // syred's lifetime, as a pull
		defer cancel()
		res := protocol.SnapshotCaptured{OpID: p.OpID}
		for _, r := range p.Repos {
			res.Repos = append(res.Repos, m.capture(ctx, p.OpID, r))
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		m.host.Send(protocol.MsgSnapshotCaptured, res)
	}()
}

// capture snapshots one checkout now and puts a bundle of it into the hub's blob store.
func (m *Module) capture(ctx context.Context, opID string, r protocol.SnapshotCaptureRepo) protocol.SnapshotCapturedRepo {
	out := protocol.SnapshotCapturedRepo{Repo: r.Repo}
	fail := func(err error) protocol.SnapshotCapturedRepo {
		out.Error = err.Error()
		return out
	}
	if err := validOpID(opID); err != nil {
		return fail(err)
	}
	dir, err := m.host.ValidateDir(r.Dir)
	if err != nil {
		return fail(err)
	}
	ref, err := gitutil.CaptureRef(opID, gitutil.RefSegmentFor(r.Repo))
	if err != nil {
		return fail(err)
	}
	snap, err := gitutil.CreateCheckoutSnapshot(ctx, dir, ref, gitutil.SnapshotOptions{Kind: gitutil.SnapshotCapture,
		Limits: gitutil.SnapshotLimits{MaxFileBytes: gitutil.CaptureMaxFileBytes, MaxTotalBytes: gitutil.CaptureMaxTotalBytes},
		Budget: gitutil.CaptureBudget})
	defer func() {
		if err := gitutil.DeleteRefsUnder(context.WithoutCancel(ctx), dir, gitutil.CaptureRefPrefix+opID+"/"); err != nil {
			m.logger.Debug("drop a capture's ref failed", "dir", dir, "err", err)
		}
	}()
	if err != nil {
		return fail(err)
	}
	out.Commit, out.Head = snap.Commit, snap.Head
	out.Branch = gitutil.CurrentBranch(ctx, dir)
	for _, sk := range snap.Skipped {
		out.Skipped = append(out.Skipped, protocol.SnapshotSkip{Path: sk.Path, Size: sk.Size, Reason: protocol.SnapshotSkipReason(sk.Reason)})
	}
	tmp, err := m.tmpDir()
	if err != nil {
		return fail(err)
	}
	file := filepath.Join(tmp, opID+"-"+gitutil.RefSegmentFor(r.Repo)+".bundle")
	defer func() { _ = os.Remove(file) }() // in the hub's blob store (or not wanted) by then
	ok, err := gitutil.WriteSnapshotBundle(ctx, dir, file, []string{ref}, r.Have)
	if err != nil {
		return fail(err)
	}
	if !ok {
		return out
	}
	digest, size, err := digestOf(file)
	if err != nil {
		return fail(err)
	}
	if err := m.host.Upload(ctx, opID, "capture bundle", file, digest, size); err != nil {
		return fail(err)
	}
	out.Bundle = &protocol.SnapshotBundle{Digest: digest, Size: size}
	return out
}

// Record sends a turn's snapshots to the hub (spooled).
func (m *Module) Record(rec protocol.TurnSnapshot) {
	m.host.Send(protocol.MsgSnapshotTurn, rec)
}

// validOpID checks a hub-sent pull or restore id, which names a bundle file in tmpDir.
func validOpID(id string) error {
	if err := gitutil.ValidatePathSegment(id); err != nil {
		return fmt.Errorf("operation id: %w", err)
	}
	return nil
}

// tmpDir is where bundles are written and downloaded.
func (m *Module) tmpDir() (string, error) {
	dir := filepath.Join(m.host.StateDir(), Dir, ".tmp")
	return dir, os.MkdirAll(dir, 0o700)
}

func (m *Module) onPull(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotPull](env)
	if err != nil {
		return
	}
	// ctx is syred's lifetime (not the link's): a pull outlives a dropped link, and ends
	// with syred, unanswered (the hub asks again when the machine is back).
	go func() {
		ctx, cancel := context.WithTimeout(ctx, pullTimeout)
		defer cancel()
		res := m.pull(ctx, p)
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		res.PullID = p.PullID
		m.host.Send(protocol.MsgSnapshotPushed, res)
	}()
}

// pull bundles the pull's refs and puts the bundle into the hub's blob store.
func (m *Module) pull(ctx context.Context, p protocol.SnapshotPull) protocol.SnapshotPushed {
	if err := validOpID(p.PullID); err != nil {
		return protocol.SnapshotPushed{Error: err.Error()}
	}
	dir, err := m.host.ValidateDir(p.Checkout)
	if err != nil {
		return protocol.SnapshotPushed{Gone: true, Error: err.Error()}
	}
	have, err := gitutil.HaveObjects(ctx, dir, refsOf(ctx, dir, p.Refs))
	if err != nil || len(have) < len(p.Refs) {
		return protocol.SnapshotPushed{Gone: true, Error: "the turn's refs are not in " + dir}
	}
	refs := p.Refs
	if len(p.Commits) > 0 {
		pinned, err := m.pinCommits(ctx, dir, p)
		defer func() {
			if err := gitutil.DeleteRefsUnder(context.WithoutCancel(ctx), dir, protocol.SnapshotFetchRefPrefix(p.PullID)); err != nil {
				m.logger.Warn("drop a pull's commit refs failed", "dir", dir, "err", err)
			}
		}()
		if err != nil {
			return protocol.SnapshotPushed{Gone: true, Error: err.Error()}
		}
		refs = append(slices.Clone(refs), pinned...)
	}
	tmp, err := m.tmpDir()
	if err != nil {
		return protocol.SnapshotPushed{Error: err.Error()}
	}
	file := filepath.Join(tmp, p.PullID+".bundle")
	defer func() { _ = os.Remove(file) }() // in the hub's blob store (or not wanted) by then
	ok, err := gitutil.WriteSnapshotBundle(ctx, dir, file, refs, p.Have)
	if err != nil {
		return protocol.SnapshotPushed{Error: err.Error()}
	}
	if !ok {
		return protocol.SnapshotPushed{}
	}
	digest, size, err := digestOf(file)
	if err != nil {
		return protocol.SnapshotPushed{Error: err.Error()}
	}
	if err := m.host.Upload(ctx, p.PullID, "turn bundle", file, digest, size); err != nil {
		return protocol.SnapshotPushed{Error: err.Error()}
	}
	return protocol.SnapshotPushed{Bundle: &protocol.SnapshotBundle{Digest: digest, Size: size}}
}

// pinCommits names a pull's commits under its fetch prefix in dir, fetching its branch
// from the checkout's remote first when one is missing (a merge a forge made).
func (m *Module) pinCommits(ctx context.Context, dir string, p protocol.SnapshotPull) ([]string, error) {
	for _, c := range p.Commits {
		if !gitutil.ValidObjectName(c) {
			return nil, fmt.Errorf("invalid commit %q", c)
		}
	}
	have, err := gitutil.HaveObjects(ctx, dir, p.Commits)
	if err != nil {
		return nil, err
	}
	if len(have) < len(p.Commits) && p.Branch != "" {
		if err := gitutil.FetchBranch(ctx, dir, p.Branch); err != nil {
			m.logger.Debug("fetch a delivered branch failed", "dir", dir, "branch", p.Branch, "err", err)
		}
		if have, err = gitutil.HaveObjects(ctx, dir, p.Commits); err != nil {
			return nil, err
		}
	}
	if len(have) < len(p.Commits) {
		return nil, fmt.Errorf("the commits are not in %s", dir)
	}
	refs := map[string]string{}
	var out []string
	for _, c := range p.Commits {
		ref := protocol.SnapshotFetchRefPrefix(p.PullID) + c
		refs[ref] = c
		out = append(out, ref)
	}
	return out, gitutil.SetSnapshotRefs(ctx, dir, refs)
}

// refsOf resolves refs to the objects they name ("" for a missing one).
func refsOf(ctx context.Context, dir string, refs []string) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if sha, err := gitutil.ResolveRef(ctx, dir, r); err == nil {
			out = append(out, sha)
		}
	}
	return out
}

func digestOf(file string) (string, int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }() // read-only
	d, size, err := blob.DigestReader(f)
	return string(d), size, err
}

func (m *Module) onStored(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotStored](env)
	if err != nil {
		return
	}
	go func() {
		dir, err := m.host.ValidateDir(p.Checkout)
		if err != nil {
			return // the checkout is gone, and its refs with it
		}
		if err := gitutil.DeleteTurnSnapshots(context.WithoutCancel(ctx), dir, p.ChatSID, p.Seq, gitutil.RefSegmentFor(p.Repo)); err != nil {
			m.logger.Warn("drop a stored turn's snapshot refs failed", "chat", p.ChatSID, "seq", p.Seq, "repo", p.Repo, "err", err)
		}
	}()
}

func (m *Module) onReap(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotReap](env)
	if err != nil {
		return
	}
	go func() {
		for _, c := range p.Checkouts {
			dir, err := m.host.ValidateDir(c)
			if err != nil {
				continue
			}
			if err := gitutil.ReapTurnSnapshots(context.WithoutCancel(ctx), dir, p.ChatSID); err != nil {
				m.logger.Warn("reap a deleted chat's snapshot refs failed", "chat", p.ChatSID, "dir", dir, "err", err)
			}
		}
	}()
}

func (m *Module) onRestore(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotRestore](env)
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, restoreTimeout) // syred's lifetime, as a pull
		defer cancel()
		res := protocol.SnapshotRestored{OpID: p.OpID}
		switch p.Mode {
		case protocol.SnapshotRestoreCheckout:
			res.Repos = m.checkouts(ctx, p)
		case protocol.SnapshotRestoreRevert:
			for _, r := range p.Repos {
				res.Repos = append(res.Repos, m.revert(ctx, p, r))
			}
		case protocol.SnapshotRestoreRemove:
			for _, r := range p.Repos {
				res.Repos = append(res.Repos, m.remove(ctx, r))
			}
		default:
			for _, r := range p.Repos {
				res.Repos = append(res.Repos, protocol.SnapshotRestoredRepo{Repo: r.Repo, Error: fmt.Sprintf("unknown restore mode %q", p.Mode)})
			}
		}
		m.host.Send(protocol.MsgSnapshotRestored, res)
	}()
}

// restoreFailure is a repo's answer for err.
func restoreFailure(repo string, err error) protocol.SnapshotRestoredRepo {
	return protocol.SnapshotRestoredRepo{Repo: repo, Error: err.Error(), Missing: errors.Is(err, gitutil.ErrBundlePrerequisite)}
}

// revert puts a chat's checkout back to the snapshot.
func (m *Module) revert(ctx context.Context, p protocol.SnapshotRestore, r protocol.SnapshotRestoreRepo) protocol.SnapshotRestoredRepo {
	if !gitutil.ValidObjectName(r.Target) {
		return restoreFailure(r.Repo, fmt.Errorf("invalid restore of %s", r.Repo))
	}
	dir, err := m.host.ValidateDir(r.Checkout)
	if err != nil {
		return restoreFailure(r.Repo, err)
	}
	if r.Bundle != nil {
		if err := m.fetch(ctx, p.OpID, dir, *r.Bundle); err != nil {
			return restoreFailure(r.Repo, err)
		}
		defer func() {
			if err := gitutil.DeleteRefsUnder(context.WithoutCancel(ctx), dir, protocol.SnapshotPlaceRefPrefix(p.OpID)); err != nil {
				m.logger.Debug("drop a revert's refs failed", "dir", dir, "err", err)
			}
		}()
	}
	if err := gitutil.RevertToSnapshot(ctx, dir, r.Target); err != nil {
		return restoreFailure(r.Repo, err)
	}
	return protocol.SnapshotRestoredRepo{Repo: r.Repo, Path: dir}
}

// remove removes a checkout a restore made (only one in this machine's layout).
func (m *Module) remove(ctx context.Context, r protocol.SnapshotRestoreRepo) protocol.SnapshotRestoredRepo {
	root, err := m.host.WorkdirRoot()
	if err != nil {
		return restoreFailure(r.Repo, err)
	}
	l, ok := gitutil.SplitCheckoutPath(r.Checkout)
	if !ok || l.Kind != gitutil.CheckoutsDir || !sameDir(l.Root, root) {
		return restoreFailure(r.Repo, fmt.Errorf("%s is not a checkout a restore makes", r.Checkout))
	}
	if _, err := os.Lstat(r.Checkout); errors.Is(err, os.ErrNotExist) {
		return protocol.SnapshotRestoredRepo{Repo: r.Repo, Path: r.Checkout}
	}
	if err := gitutil.RemoveCheckout(ctx, r.Checkout, false); err != nil {
		return restoreFailure(r.Repo, err)
	}
	return protocol.SnapshotRestoredRepo{Repo: r.Repo, Path: r.Checkout}
}

// sameDir reports whether a and b name the same folder (symlinks resolved).
func sameDir(a, b string) bool {
	clean := func(p string) string {
		p = filepath.Clean(filepath.FromSlash(p))
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	return clean(a) == clean(b)
}

// placed is one repo of a checkout restore once its snapshot is in its source repository.
type placed struct {
	r      protocol.SnapshotRestoreRepo
	source string
	path   string
	made   bool
}

// checkouts makes every repo's checkout of p, or none: first each repo's bundle goes into
// its source repository (nothing is checked out until every one is there), then each
// checkout is made (or a checkout Syre made there before is reused) and prepared; a
// failure removes the checkouts this restore made.
func (m *Module) checkouts(ctx context.Context, p protocol.SnapshotRestore) []protocol.SnapshotRestoredRepo {
	out := make([]protocol.SnapshotRestoredRepo, len(p.Repos))
	// abort answers the restore failed at repo failed (its error err; nil: recorded
	// already): every repo without an error of its own was not restored because of it.
	// A reused checkout stays where the restore moved it (only checkouts it made are
	// removed), so its answer keeps its path and the stash holding what it had.
	abort := func(failed int, err error) []protocol.SnapshotRestoredRepo {
		if err != nil {
			out[failed] = restoreFailure(p.Repos[failed].Repo, err)
		}
		for i, r := range p.Repos {
			if out[i].Error == "" {
				res := protocol.SnapshotRestoredRepo{Repo: r.Repo, Aborted: true, Error: "not restored: " + p.Repos[failed].Repo + " failed"}
				if out[i].Reused {
					res.Path, res.Source, res.Reused, res.Stashed = out[i].Path, out[i].Source, true, out[i].Stashed
				}
				out[i] = res
			}
		}
		return out
	}
	root, err := m.host.WorkdirRoot()
	if err != nil {
		return abort(0, err)
	}
	if !gitutil.ValidRefSegment(p.Dir) {
		return abort(0, fmt.Errorf("invalid checkout folder %q", p.Dir))
	}
	// 1. The snapshots, into each repo's source repository.
	var plan []placed
	failed := -1
	for i, r := range p.Repos {
		if !gitutil.ValidObjectName(r.Target) || !gitutil.ValidRef("heads/"+r.Branch) {
			out[i], failed = restoreFailure(r.Repo, fmt.Errorf("invalid restore of %s", r.Repo)), i
			continue
		}
		src, err := m.source(ctx, r)
		if err == nil && r.Bundle != nil {
			err = m.fetch(ctx, p.OpID, src, *r.Bundle)
		}
		if err != nil {
			out[i], failed = restoreFailure(r.Repo, err), i
			continue
		}
		plan = append(plan, placed{r: r, source: src, path: gitutil.CheckoutPath(root, p.Dir, gitutil.RefSegmentFor(r.Repo))})
	}
	// The bundles' refs (refs/syre/place/<op>/…) go from the source repositories once the
	// checkouts hold what they named.
	defer func() {
		cctx := context.WithoutCancel(ctx)
		for _, pl := range plan {
			if err := gitutil.DeleteRefsUnder(cctx, pl.source, protocol.SnapshotPlaceRefPrefix(p.OpID)); err != nil {
				m.logger.Debug("drop a restore's refs failed", "dir", pl.source, "err", err)
			}
		}
	}()
	if failed >= 0 {
		return abort(failed, nil)
	}
	// 2. The checkouts.
	undo := func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		for _, pl := range plan {
			if pl.made {
				if err := gitutil.RemoveCheckout(cctx, pl.path, false); err != nil {
					m.logger.Warn("remove a restored checkout failed", "path", pl.path, "err", err)
				}
			}
		}
	}
	for i := range plan {
		pl := &plan[i]
		res := protocol.SnapshotRestoredRepo{Repo: pl.r.Repo, Path: pl.path, Source: pl.source}
		if _, err := os.Lstat(pl.path); err == nil {
			msg := "syre: left in " + pl.path + " by an earlier run, before restore " + p.OpID
			stashed, err := gitutil.ReuseCheckoutForSnapshot(ctx, pl.source, pl.path, pl.r.Branch, pl.r.Target, msg)
			if err != nil {
				undo()
				return abort(i, err)
			}
			res.Reused, res.Stashed = true, stashed
		} else {
			if err := gitutil.CheckoutSnapshot(ctx, pl.source, pl.path, pl.r.Branch, pl.r.Target); err != nil {
				undo()
				return abort(i, err)
			}
			pl.made = true
			// A new checkout is prepared like any other (docs/design/checkouts.md), from its
			// HEAD: the snapshot's base commit.
			if err := m.prepare(ctx, pl.r, pl.source, root, pl.path, pl.r.Branch); err != nil {
				undo()
				return abort(i, err)
			}
		}
		out[i] = res
	}
	return out
}

// prepare prepares a fork's new checkout from the repo's .syre/checkout.toml at its HEAD.
func (m *Module) prepare(ctx context.Context, r protocol.SnapshotRestoreRepo, source, root, path, branch string) error {
	base, err := gitutil.CurrentSHA(ctx, path)
	if err != nil {
		return err
	}
	user := ""
	if r.Source != nil && r.Source.CheckoutPath != "" {
		if dir, err := m.host.ValidateDir(r.Source.CheckoutPath); err == nil && gitutil.CheckoutSource(ctx, dir) == "" {
			user = dir
		}
	}
	seg := gitutil.RefSegmentFor(r.Repo)
	_, err = checkout.Prepare(ctx, checkout.Options{Checkout: path, Base: base, Repo: seg, Source: source, UserCheckout: user,
		LinkedDir: linkedDir(root, r.RepoID), Branch: branch})
	return err
}

// linkedDir is the repo's shared folder for linked files ("" without a repo id).
func linkedDir(root, repoID string) string {
	key, err := gitutil.RepoDirKey(repoID)
	if err != nil {
		return ""
	}
	return gitutil.LinkedSourceDir(root, key)
}

// source is a repository with r's history for a new checkout: the machine's checkout of
// the repo, else a clone of its remote, else an empty repository the bundle fills.
func (m *Module) source(ctx context.Context, r protocol.SnapshotRestoreRepo) (string, error) {
	if r.Source != nil && r.Source.CheckoutPath != "" {
		if dir, err := m.host.ValidateDir(r.Source.CheckoutPath); err == nil {
			if top, ok := gitutil.IsGitRepo(ctx, dir); ok {
				return top, nil
			}
		}
	}
	root, err := m.host.WorkdirRoot()
	if err != nil {
		return "", err
	}
	key, err := gitutil.RepoDirKey(r.RepoID)
	if err != nil {
		return "", fmt.Errorf("restore %s: %w", r.Repo, err)
	}
	dir := gitutil.CloneDir(root, key)
	if r.Source != nil && r.Source.RemoteURL != "" {
		if err := m.host.Clone(ctx, r.Source.RemoteURL, dir, r.Source.Hosted); err != nil {
			return "", fmt.Errorf("clone %s: %w", r.Repo, err)
		}
		return dir, nil
	}
	if _, ok := gitutil.IsGitRepo(ctx, dir); ok {
		return dir, nil
	}
	if err := gitutil.InitRepo(ctx, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// fetch downloads a bundle of the hub's and fetches it into dir.
func (m *Module) fetch(ctx context.Context, opID, dir string, b protocol.SnapshotBundle) error {
	if err := validOpID(opID); err != nil {
		return err
	}
	tmp, err := m.tmpDir()
	if err != nil {
		return err
	}
	file := filepath.Join(tmp, opID+"-"+filepath.Base(dir)+".bundle")
	defer func() { _ = os.Remove(file) }() // fetched (or useless) by then
	if _, err := m.host.Download(ctx, opID, b.Digest, file); err != nil {
		return fmt.Errorf("download the bundle: %w", err)
	}
	return gitutil.FetchSnapshotBundle(ctx, dir, file)
}
