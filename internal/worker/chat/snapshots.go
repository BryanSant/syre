package chat

import (
	"context"
	"errors"
	"strings"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// Turn snapshots (docs/design/snapshots.md): a chat whose open carries a snapshot spec
// (AgentChatOpen.Snapshots) has each checkout it works in snapshotted as a turn's prompt
// is sent (before) and as the turn ends or fails (after), under
// refs/syre/turns/<chat sid>/<seq>/<repo>/before|after. Each repo's snapshot is bounded
// (gitutil's caps and time budget): one that fails or runs out of time records no
// snapshot of that repo and the turn goes on. Once the turn ended the manager hands the
// turn's record to OnTurnSnapshot, which syred spools to the hub.

// snapTarget is one checkout a chat's turns snapshot.
type snapTarget struct {
	repoID, repo, seg  string
	checkout, worktree string
	base               string
}

// turnSnaps is the running turn's snapshots so far.
type turnSnaps struct {
	chatSID, turnID string
	seq             int
	targets         []snapTarget
	before          map[string]gitutil.Snapshot
	errs            map[string][]string
}

// snapshotTargets resolves the chat's spec against its worktrees. c.mu must be held.
func (c *chatState) snapshotTargets() (string, []snapTarget) {
	spec := c.opts.Snapshots
	if spec == nil || !gitutil.ValidRefSegment(spec.ChatSID) {
		return "", nil
	}
	var out []snapTarget
	for _, r := range spec.Repos {
		t := snapTarget{repoID: r.RepoID, repo: r.Repo, seg: gitutil.RefSegmentFor(r.Repo)}
		if r.Dir != "" {
			t.worktree, t.checkout = r.Dir, r.Dir
		} else {
			for _, wt := range c.worktrees {
				if wt.RepoName == r.Repo && wt.WorktreePath != "" {
					// A checkout Syre made is a repository of its own: the turn's refs live
					// in it (and go with it), not in the repository it was cloned from.
					t.worktree, t.checkout = wt.WorktreePath, wt.WorktreePath
					t.base = wt.BaseSHA
					if b := c.worktreeBaseSHAs[wt.RepoName]; b != "" {
						t.base = b
					}
				}
			}
			if t.worktree == "" {
				continue // the chat has no worktree of it (yet)
			}
		}
		if t.checkout == "" {
			t.checkout = t.worktree
		}
		out = append(out, t)
	}
	return spec.ChatSID, out
}

// snapshotPass snapshots every target as kind for turn seq, one repo at a time within
// the turn's total cap, and returns the snapshots and errors by repo segment.
func (m *Manager) snapshotPass(c *chatState, chatSID string, seq int, targets []snapTarget, kind gitutil.SnapshotKind) (map[string]gitutil.Snapshot, map[string]string) {
	snaps := map[string]gitutil.Snapshot{}
	errs := map[string]string{}
	total := m.opts.SnapshotLimits.MaxTotalBytes
	for _, t := range targets {
		ref, err := gitutil.TurnRef(chatSID, seq, t.seg, kind)
		if err != nil {
			errs[t.seg] = err.Error()
			continue
		}
		c.mu.Lock()
		var prev *gitutil.Snapshot
		if p, ok := c.lastSnap[t.seg]; ok {
			prev = &p
		}
		c.mu.Unlock()
		limits := gitutil.SnapshotLimits{MaxFileBytes: m.opts.SnapshotLimits.MaxFileBytes, MaxTotalBytes: total}
		if total <= 0 && m.opts.SnapshotLimits.MaxTotalBytes > 0 {
			limits.MaxTotalBytes = 1 // spent: every changed file is skipped
		}
		snap, err := gitutil.CreateWorktreeSnapshot(context.Background(), t.worktree, ref, gitutil.SnapshotOptions{
			Kind: kind, Label: chatSID + "/" + itoa(seq) + "/" + t.seg, Limits: limits, Budget: m.opts.SnapshotBudget, Prev: prev,
		})
		if err != nil {
			why := err.Error()
			if errors.Is(err, gitutil.ErrSnapshotBudget) {
				why = "no snapshot: " + why
			}
			errs[t.seg] = why
			m.log.Warn("turn snapshot failed", "chat_id", c.id, "repo", t.repo, "kind", kind, "err", err)
			continue
		}
		total -= snap.Bytes
		snaps[t.seg] = snap
		c.mu.Lock()
		if c.lastSnap == nil {
			c.lastSnap = map[string]gitutil.Snapshot{}
		}
		c.lastSnap[t.seg] = snap
		c.mu.Unlock()
	}
	return snaps, errs
}

// beginTurnSnapshots takes the before snapshots of turn p (on the chat's goroutine,
// before the prompt goes to the engine). A turn still unfinished is finished first.
func (m *Manager) beginTurnSnapshots(c *chatState, p protocol.AgentChatPrompt) {
	m.finishTurnSnapshots(c, "")
	if m.opts.OnTurnSnapshot == nil || p.TurnSeq <= 0 {
		return
	}
	c.mu.Lock()
	chatSID, targets := c.snapshotTargets()
	c.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	snaps, errs := m.snapshotPass(c, chatSID, p.TurnSeq, targets, gitutil.SnapshotTurnBefore)
	ts := &turnSnaps{chatSID: chatSID, turnID: p.TurnID, seq: p.TurnSeq, targets: targets, before: snaps, errs: map[string][]string{}}
	for seg, e := range errs {
		ts.errs[seg] = append(ts.errs[seg], "before: "+e)
	}
	c.mu.Lock()
	c.snap = ts
	c.mu.Unlock()
}

// finishTurnSnapshots takes the after snapshots of the chat's running turn (turnID, or
// whichever it is when ""), and hands the turn's record to OnTurnSnapshot. A turn that
// took no before snapshots records nothing.
func (m *Manager) finishTurnSnapshots(c *chatState, turnID string) {
	c.mu.Lock()
	ts := c.snap
	if ts == nil || (turnID != "" && ts.turnID != turnID) {
		c.mu.Unlock()
		return
	}
	c.snap = nil
	c.mu.Unlock()
	after, errs := m.snapshotPass(c, ts.chatSID, ts.seq, ts.targets, gitutil.SnapshotTurnAfter)
	for seg, e := range errs {
		ts.errs[seg] = append(ts.errs[seg], "after: "+e)
	}
	rec := protocol.TurnSnapshot{ChatID: c.id, ChatSID: ts.chatSID, TurnID: ts.turnID, Seq: ts.seq, At: m.opts.Now().UTC()}
	for _, t := range ts.targets {
		r := protocol.RepoTurnSnapshot{RepoID: t.repoID, Repo: t.repo, Checkout: t.checkout, Worktree: t.worktree, Base: t.base,
			Error: strings.Join(ts.errs[t.seg], "; ")}
		skipped := []gitutil.SkippedFile(nil)
		if b, ok := ts.before[t.seg]; ok {
			r.BeforeRef, r.Before, r.BeforeHead = b.Ref, b.Commit, b.Head
			skipped = b.Skipped
		}
		if a, ok := after[t.seg]; ok {
			r.AfterRef, r.After, r.AfterHead = a.Ref, a.Commit, a.Head
			skipped = a.Skipped
		}
		for _, s := range skipped {
			r.Skipped = append(r.Skipped, protocol.SnapshotSkip{Path: s.Path, Size: s.Size, Reason: skipReason(s.Reason)})
		}
		rec.Repos = append(rec.Repos, r)
	}
	m.opts.OnTurnSnapshot(rec)
}

func skipReason(r gitutil.SkipReason) protocol.SnapshotSkipReason {
	switch r {
	case gitutil.SkipFileTooLarge:
		return protocol.SnapshotSkipFileTooLarge
	case gitutil.SkipTurnTooLarge:
		return protocol.SnapshotSkipTurnTooLarge
	}
	return protocol.SnapshotSkipReason(r)
}
