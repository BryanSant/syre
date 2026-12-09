package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/store"
)

// stackedBlocker identifies an unmerged blocker issue and the git branch it produced
// for a specific repository.
type stackedBlocker struct {
	IssueID  string
	IssueSID string
	IssueRef string // <ID>-<slug>, how the packet names the blocker
	Branch   string
}

// resolveRepoStack computes the ordered list of transitively relevant direct blockers for
// issueID on repoID/repoName that have not yet merged into baseBranch.
//
// A blocker contributes a branch only if:
//   - it is reachable via blocked_by edges from issueID,
//   - it has a repo binding for repoID and is in done or review status,
//   - it has a recorded checkout/task branch (from its latest task) different from baseBranch,
//   - its latest task has not been merged by delivery.
//
// If blocker X is an ancestor of blocker Y and both are unmerged on repoID, X is omitted
// because Y's branch already includes X's commits.
func (h *Hub) resolveRepoStack(ctx context.Context, issueID, repoID, repoName, baseBranch string) []stackedBlocker {
	if issueID == "" || repoID == "" {
		return nil
	}
	baseBranch = strings.TrimSpace(baseBranch)

	graph, ancestors := h.walkBlockers(ctx, issueID)
	if len(ancestors) == 0 {
		return nil
	}
	candidates := make(map[string]stackedBlocker)
	for _, ancID := range ancestors {
		if cand, ok := h.stackCandidate(ctx, ancID, repoID, repoName, baseBranch); ok {
			candidates[ancID] = cand
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	return graph.uncovered(candidates)
}

// blockerGraph is the blocked_by edges walked from an issue: each issue's blockers.
type blockerGraph map[string][]string

// walkBlockers walks blocked_by edges transitively from issueID: the edges, and every
// blocker reached, in the order reached.
func (h *Hub) walkBlockers(ctx context.Context, issueID string) (blockerGraph, []string) {
	edgesByIssue := make(blockerGraph)
	visited := map[string]bool{issueID: true}
	queue := []string{issueID}
	var ancestors []string

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		edges, err := h.store.ListIssueEdges(ctx, cur)
		if err != nil {
			continue
		}
		for _, e := range edges {
			if e.BlockedByID == "" {
				continue
			}
			edgesByIssue[cur] = append(edgesByIssue[cur], e.BlockedByID)
			if !visited[e.BlockedByID] {
				visited[e.BlockedByID] = true
				ancestors = append(ancestors, e.BlockedByID)
				queue = append(queue, e.BlockedByID)
			}
		}
	}
	return edgesByIssue, ancestors
}

// stackCandidate is blocker ancID's unmerged branch on the repo, when it is done or in
// review, bound to the repo, and its latest task left a branch other than baseBranch
// that delivery has not merged.
func (h *Hub) stackCandidate(ctx context.Context, ancID, repoID, repoName, baseBranch string) (stackedBlocker, bool) {
	blk, err := h.store.GetIssue(ctx, ancID)
	if err != nil {
		return stackedBlocker{}, false
	}
	if blk.Status != store.IssueStatusDone && blk.Status != store.IssueStatusReview {
		return stackedBlocker{}, false
	}
	blkBindings, err := h.store.ListIssueRepoBindings(ctx, ancID)
	if err != nil {
		return stackedBlocker{}, false
	}
	var matchedBinding *store.IssueRepoBinding
	for i := range blkBindings {
		if blkBindings[i].RepoID == repoID {
			matchedBinding = &blkBindings[i]
			break
		}
	}
	if matchedBinding == nil {
		return stackedBlocker{}, false
	}

	tasks, err := h.store.ListTasksByIssue(ctx, ancID)
	if err != nil || len(tasks) == 0 {
		return stackedBlocker{}, false
	}
	latest := tasks[0]
	if h.isTaskMergedByDelivery(ctx, latest) {
		return stackedBlocker{}, false
	}
	branch := recordedTaskRepoBranch(latest, repoID, repoName, matchedBinding.TargetBranch, h.issueBranch(ctx, blk))
	if branch == "" || (baseBranch != "" && branch == baseBranch) {
		return stackedBlocker{}, false
	}
	return stackedBlocker{
		IssueID:  ancID,
		IssueSID: blk.SID,
		IssueRef: store.IssueRef(blk),
		Branch:   branch,
	}, true
}

// reaches reports that wantAnc is a transitive blocker of start.
func (g blockerGraph) reaches(wantAnc, start string) bool {
	seen := map[string]bool{start: true}
	q := []string{start}
	for len(q) > 0 {
		cur := q[0]
		q = q[1:]
		for _, next := range g[cur] {
			if next == wantAnc {
				return true
			}
			if !seen[next] {
				seen[next] = true
				q = append(q, next)
			}
		}
	}
	return false
}

// uncovered is the candidates no other candidate stacks on (a downstream candidate's
// branch already includes its blockers' commits), sorted by SID then id, one per
// branch name.
func (g blockerGraph) uncovered(candidates map[string]stackedBlocker) []stackedBlocker {
	out := make([]stackedBlocker, 0, len(candidates))
	for id, cand := range candidates {
		covered := false
		for otherID := range candidates {
			if otherID == id {
				continue
			}
			if g.reaches(id, otherID) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, cand)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].IssueSID != out[j].IssueSID {
			return out[i].IssueSID < out[j].IssueSID
		}
		return out[i].IssueID < out[j].IssueID
	})

	// Deduplicate identical branch names while preserving order.
	seenBranch := make(map[string]bool, len(out))
	dedup := out[:0]
	for _, sb := range out {
		if seenBranch[sb.Branch] {
			continue
		}
		seenBranch[sb.Branch] = true
		dedup = append(dedup, sb)
	}
	return dedup
}

// isTaskMergedByDelivery reports whether delivery merged t's branch into its base branch.
// keep_branch delivery marks the review delivered without merging, so it returns false.
func (h *Hub) isTaskMergedByDelivery(ctx context.Context, t store.Task) bool {
	if t.ID == "" {
		return false
	}
	rv, err := h.store.GetReview(ctx, t.ID, "")
	if err != nil {
		return false
	}
	if rv.PRState == string(forge.PRMerged) {
		return true
	}
	return rv.DeliveryStatus == store.DeliveryStatusDelivered && rv.DeliveryMode != store.DeliveryModeKeepBranch
}

// recordedTaskRepoBranch extracts the branch recorded for repoName/repoID on task t;
// fallback (the issue's own branch, Hub.issueBranch) when nothing is recorded.
func recordedTaskRepoBranch(t store.Task, repoID, repoName, bindingTarget, fallback string) string {
	for _, wt := range t.Checkouts {
		if wt.RepoName == repoName && strings.TrimSpace(wt.Branch) != "" {
			return strings.TrimSpace(wt.Branch)
		}
	}
	if t.RepoID == repoID && strings.TrimSpace(t.Branch) != "" {
		return strings.TrimSpace(t.Branch)
	}
	if b := strings.TrimSpace(bindingTarget); b != "" {
		return b
	}
	return fallback
}

// formatStackedPacketLine renders one repo's stacked line for DispatchPacket,
// e.g. "demo: stacked on IFNWGH-fix-add (syre/ifnwgh)".
func formatStackedPacketLine(repoName string, stack []stackedBlocker) string {
	if len(stack) == 0 {
		return ""
	}
	parts := make([]string, 0, len(stack))
	for _, sb := range stack {
		parts = append(parts, fmt.Sprintf("%s (%s)", sb.IssueRef, sb.Branch))
	}
	return fmt.Sprintf("%s: stacked on %s", repoName, strings.Join(parts, ", "))
}

// issueStackRetargetBaseSHA returns the recorded checkout BaseSHA for an issue task when
// the issue depended on blocker(s) in the same repo that have since merged into baseBranch.
// Delivery uses this SHA to rebase --onto <base> <baseSHA> before merging or pushing so
// already-merged blocker commits are cleanly stripped.
func (h *Hub) issueStackRetargetBaseSHA(ctx context.Context, t store.Task, baseBranch string) string {
	if t.IssueID == "" || t.RepoID == "" || len(t.Checkouts) == 0 {
		return ""
	}
	repo, err := h.store.GetRepo(ctx, t.RepoID)
	if err != nil {
		return ""
	}
	var baseSHA string
	for _, wt := range t.Checkouts {
		if wt.RepoName == repo.Name && strings.TrimSpace(wt.BaseSHA) != "" {
			baseSHA = strings.TrimSpace(wt.BaseSHA)
			break
		}
	}
	if baseSHA == "" {
		return ""
	}
	// Only retarget if the issue actually had a blocker on this repo AND no unmerged
	// blockers remain on this repo (all blockers have merged into base).
	if !h.issueHasAnyRepoBlocker(ctx, t.IssueID, t.RepoID) {
		return ""
	}
	if remaining := h.resolveRepoStack(ctx, t.IssueID, t.RepoID, repo.Name, baseBranch); len(remaining) > 0 {
		return ""
	}
	return baseSHA
}

func (h *Hub) issueHasAnyRepoBlocker(ctx context.Context, issueID, repoID string) bool {
	visited := map[string]bool{issueID: true}
	queue := []string{issueID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		edges, err := h.store.ListIssueEdges(ctx, cur)
		if err != nil {
			continue
		}
		for _, e := range edges {
			if e.BlockedByID == "" || visited[e.BlockedByID] {
				continue
			}
			visited[e.BlockedByID] = true
			if bindings, err := h.store.ListIssueRepoBindings(ctx, e.BlockedByID); err == nil {
				for _, b := range bindings {
					if b.RepoID == repoID {
						return true
					}
				}
			}
			queue = append(queue, e.BlockedByID)
		}
	}
	return false
}
