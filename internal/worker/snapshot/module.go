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
	return m
}

// Record sends a turn's snapshots to the hub (spooled).
func (m *Module) Record(rec protocol.TurnSnapshot) {
	m.host.Send(protocol.MsgSnapshotTurn, rec)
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
		for _, r := range p.Repos {
			res.Repos = append(res.Repos, m.restore(ctx, p, r))
		}
		m.host.Send(protocol.MsgSnapshotRestored, res)
	}()
}

// restore restores one repo of p.
func (m *Module) restore(ctx context.Context, p protocol.SnapshotRestore, r protocol.SnapshotRestoreRepo) protocol.SnapshotRestoredRepo {
	out := protocol.SnapshotRestoredRepo{Repo: r.Repo}
	fail := func(err error) protocol.SnapshotRestoredRepo {
		out.Error, out.Missing = err.Error(), errors.Is(err, gitutil.ErrBundlePrerequisite)
		return out
	}
	if !gitutil.ValidObjectName(r.Target) || !gitutil.ValidRefSegment(p.ChatSID) {
		return fail(fmt.Errorf("invalid restore of %s", r.Repo))
	}
	var repoDir string
	switch p.Mode {
	case protocol.SnapshotRestoreRevert:
		dir, err := m.host.ValidateDir(r.Worktree)
		if err != nil {
			return fail(err)
		}
		repoDir = dir
	case protocol.SnapshotRestoreCheckout:
		dir, err := m.source(ctx, r)
		if err != nil {
			return fail(err)
		}
		repoDir = dir
	default:
		return fail(fmt.Errorf("unknown restore mode %q", p.Mode))
	}
	if r.Bundle != nil {
		if err := m.fetch(ctx, p.OpID, repoDir, *r.Bundle); err != nil {
			return fail(err)
		}
	}
	switch p.Mode {
	case protocol.SnapshotRestoreRevert:
		if err := gitutil.RevertToSnapshot(ctx, repoDir, r.Target); err != nil {
			return fail(err)
		}
		out.Path = repoDir
	case protocol.SnapshotRestoreCheckout:
		root, err := m.host.WorkdirRoot()
		if err != nil {
			return fail(err)
		}
		seg := gitutil.RefSegmentFor(r.Repo)
		path := gitutil.CheckoutPath(root, p.ChatSID, seg)
		branch := "syre/fork/" + p.ChatSID
		if err := gitutil.CheckoutSnapshot(ctx, repoDir, path, branch, r.Target); err != nil {
			return fail(err)
		}
		// A new checkout is prepared like any other (docs/design/checkouts.md), from its
		// HEAD: the snapshot's base commit.
		if err := m.prepare(ctx, r, repoDir, root, path, branch); err != nil {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			return fail(errors.Join(err, gitutil.RemoveCheckout(cctx, path, false)))
		}
		out.Path = path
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
		LinkedDir: gitutil.LinkedSourceDir(root, seg), Branch: branch})
	return err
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
	dir := gitutil.CloneDir(root, gitutil.RefSegmentFor(r.Repo))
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
