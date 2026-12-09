package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// deliveryModePart is the Hub state of delivery modes & forge integration (SYR-H50YW).
// forge may be nil (no forge adapter available → PR modes push and show a compare URL).
type deliveryModePart struct {
	forge             forge.Resolver
	deliverySvc       *FleetService
	DeliveryPollEvery time.Duration
	deliveryNow       func() time.Time
}

// init sets the poll interval and clock.
func (p *deliveryModePart) init() {
	p.DeliveryPollEvery = deliveryPollEvery
	p.deliveryNow = time.Now
}

// start runs the loop that tracks open PR/MR state and review comment feedback.
func (*deliveryModePart) start(h *Hub) { h.goBackground(h.deliveryPollLoop) }

const (
	deliveryModeSetting = "default_delivery_mode"
	mergeStyleSetting   = "default_merge_style"
	deliveryPollEvery   = 60 * time.Second
	gitDeliveryTimeout  = 60 * time.Second
)

// DeliveryPlan describes what Approve will do for a task (GET /api/tasks/{id}/delivery).
type DeliveryPlan struct {
	Mode          store.DeliveryMode `json:"mode"`
	MergeStyle    string             `json:"merge_style"`
	HasRemote     bool               `json:"has_remote"`
	RemoteURL     string             `json:"remote_url,omitempty"`
	DefaultBranch string             `json:"default_branch"`
	Branch        string             `json:"branch,omitempty"`
	CanPush       bool               `json:"can_push"`
	Fork          string             `json:"fork,omitempty"`
	HasForge      bool               `json:"has_forge"`
	ApproveLabel  string             `json:"approve_label"`
	PRNumber      int                `json:"pr_number,omitzero"`
	PRURL         string             `json:"pr_url,omitempty"`
	PRState       string             `json:"pr_state,omitempty"`
	PRChecks      string             `json:"pr_checks,omitempty"`
	PRAutoMerge   bool               `json:"pr_auto_merge,omitzero"`
	CompareURL    string             `json:"compare_url,omitempty"`
}

type resolvedDelivery struct {
	mode store.DeliveryMode
	// hosted: the hub hosts the repo; delivery is direct (or keep_branch) and pushes to it.
	hosted        bool
	mergeStyle    string
	hasRemote     bool
	remoteURL     string
	remoteName    string
	defaultBranch string
	branch        string
	workdir       string
}

// taskHasGitChanges reports whether t left changes: commits, a diff or dirty files in
// its git summary, or, for a chat-backed task (which reports git only in its turn
// digests), a change line in its digest.
func taskHasGitChanges(t store.Task) bool {
	if strings.TrimSpace(t.GitSummaryJSON) == "" {
		var d protocol.RunDigest
		if strings.TrimSpace(t.DigestJSON) == "" || json.Unmarshal([]byte(t.DigestJSON), &d, protocol.JSONOptions) != nil {
			return false
		}
		return digestHasChanges(d)
	}
	var g protocol.GitSummary
	if err := json.Unmarshal([]byte(t.GitSummaryJSON), &g, protocol.JSONOptions); err != nil {
		return false
	}
	return len(g.Commits) > 0 || strings.TrimSpace(g.DiffStat) != "" || len(g.DirtyFiles) > 0
}

// digestHasChanges reports whether a run digest names changes (a non-empty git line).
func digestHasChanges(d protocol.RunDigest) bool {
	for _, line := range d.Git {
		if strings.TrimSpace(line) != "" {
			return true
		}
	}
	return false
}

func (h *Hub) deliveryClock() time.Time {
	if h.deliveryNow != nil {
		return h.deliveryNow().UTC()
	}
	return time.Now().UTC()
}

// resolveDelivery resolves the effective delivery mode, merge style, remote URL, and
// branch names for task t by consulting repo override -> project override -> global
// setting -> automatic default (pr_merge with remote, direct without).
func (h *Hub) resolveDelivery(ctx context.Context, t store.Task, queryWorker bool) resolvedDelivery {
	dir := textutil.FirstNonBlank(t.EffectiveDir, t.Workdir)
	out := resolvedDelivery{
		mergeStyle:    store.MergeStyleSquash,
		defaultBranch: "main",
		branch:        strings.TrimSpace(t.Branch),
		workdir:       dir,
	}

	var repo store.Repo
	var hasRepo bool
	if t.RepoID != "" {
		if r, err := h.store.GetRepo(ctx, t.RepoID); err == nil {
			repo, hasRepo = r, true
			if r.DefaultBranch != "" {
				out.defaultBranch = r.DefaultBranch
			}
		}
	}

	var proj store.Project
	projID := t.ProjectID
	if projID == "" && hasRepo && len(repo.ProjectIDs) > 0 {
		projID = repo.ProjectIDs[0]
	}
	if projID != "" {
		if p, err := h.store.GetProject(ctx, projID); err == nil {
			proj = p
		}
	}

	saved, _ := h.store.GetAllSettings(ctx)

	if hasRepo && repo.RemoteURL != "" {
		out.remoteURL = repo.RemoteURL
		out.hasRemote = true
	}
	if hasRepo && repo.Hosted() {
		// The checkout's origin is the hub: a direct merge pushes to it.
		out.hosted, out.hasRemote = true, true
		if t.WorkerID != "" {
			out.remoteURL = h.repoRemote(ctx, repo, t.WorkerID)
		}
	}

	if queryWorker && dir != "" && t.WorkerID != "" && h.IsWorkerConnected(t.WorkerID) {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		env, err := h.RequestWorker(rctx, t.WorkerID, protocol.MsgGitInfo, protocol.GitInfoRequest{Workdir: dir})
		cancel()
		if err == nil {
			if info, err := protocol.DecodePayload[protocol.GitInfoResult](env); err == nil && info.OK {
				if info.Branch != "" {
					out.branch = info.Branch
				}
				if info.DefaultBranch != "" {
					out.defaultBranch = info.DefaultBranch
				}
				if info.HasRemote && info.RemoteURL != "" {
					out.hasRemote = true
					out.remoteName = info.RemoteName
					if !out.hosted {
						out.remoteURL = info.RemoteURL
					}
				}
			}
		}
	}

	// Merge style: repo -> project -> global -> squash.
	out.mergeStyle = textutil.FirstNonBlank(repo.MergeStyle, proj.MergeStyle, saved[mergeStyleSetting], store.MergeStyleSquash)

	// Delivery mode: repo -> project -> global (if applicable) -> auto default.
	switch {
	case repo.DeliveryMode != "":
		out.mode = repo.DeliveryMode
	case proj.DeliveryMode != "":
		out.mode = proj.DeliveryMode
	case saved[deliveryModeSetting] != "":
		gm := store.DeliveryMode(saved[deliveryModeSetting])
		if out.hasRemote || gm == store.DeliveryModeDirect || gm == store.DeliveryModeKeepBranch {
			out.mode = gm
		} else {
			out.mode = store.DeliveryModeDirect
		}
	default:
		if out.hasRemote {
			out.mode = store.DeliveryModePRMerge
		} else {
			out.mode = store.DeliveryModeDirect
		}
	}
	if out.hosted && !hostedDeliveryMode(out.mode) {
		// Pull requests need a forge; a hosted repo's review is Syre's Review panel. A
		// project's or the fleet's PR mode does not apply to it (a repo's own is refused
		// when it is set).
		out.mode = store.DeliveryModeDirect
	}
	return out
}

// hostedDeliveryMode reports whether a repo the hub hosts can deliver with mode ("" is
// the default): direct or keep_branch; pull request modes need a forge.
func hostedDeliveryMode(mode store.DeliveryMode) bool {
	switch mode {
	case "", store.DeliveryModeDirect, store.DeliveryModeKeepBranch:
		return true
	case store.DeliveryModePRMerge, store.DeliveryModePROpen, store.DeliveryModeEpic:
		return false
	}
	return false
}

// errHostedPRMode is the refusal of a PR delivery mode on a hosted repo.
var errHostedPRMode = errors.New("a repo Syre hosts delivers direct (or keeps the branch): pull request modes need a forge, and its review is Syre's Review panel")

// TaskDeliveryPlan computes the delivery preview shown in the Review panel.
func (h *Hub) TaskDeliveryPlan(ctx context.Context, t store.Task) DeliveryPlan {
	cfg := h.resolveDelivery(ctx, t, true)
	plan := DeliveryPlan{
		Mode:          cfg.mode,
		MergeStyle:    cfg.mergeStyle,
		HasRemote:     cfg.hasRemote,
		RemoteURL:     cfg.remoteURL,
		DefaultBranch: cfg.defaultBranch,
		Branch:        cfg.branch,
		CanPush:       true,
	}

	if rv, err := h.store.GetReview(ctx, t.ID, ""); err == nil {
		plan.PRNumber = rv.PRNumber
		plan.PRURL = rv.PRURL
		plan.PRState = rv.PRState
		plan.PRChecks = rv.PRChecks
		plan.PRAutoMerge = rv.PRAutoMerge
		plan.CompareURL = rv.CompareURL
	}

	if (cfg.mode == store.DeliveryModePRMerge || cfg.mode == store.DeliveryModePROpen) && cfg.hasRemote {
		if resolver := h.forgeResolver(); resolver != nil {
			if fRepo, err := resolver.Detect(ctx, cfg.remoteURL); err == nil {
				if client, err := resolver.Client(ctx, fRepo); err == nil {
					plan.HasForge = true
					if info, err := client.RepoInfo(ctx, fRepo); err == nil {
						if info.DefaultBranch != "" {
							plan.DefaultBranch = info.DefaultBranch
						}
						plan.CanPush = info.CanPush
						if info.Fork != nil {
							plan.Fork = info.Fork.FullName()
						}
					}
				}
			}
		}
		if !plan.HasForge && plan.CompareURL == "" && cfg.branch != "" {
			plan.CompareURL = compareURLFallback(cfg.remoteURL, cfg.branch, cfg.defaultBranch)
		}
	}

	plan.ApproveLabel = FormatApproveLabel(plan)
	return plan
}

// FormatApproveLabel renders the plain-English description of what Approve will do.
func FormatApproveLabel(p DeliveryPlan) string {
	base := textutil.FirstNonBlank(p.DefaultBranch, "main")
	style := textutil.FirstNonBlank(p.MergeStyle, store.MergeStyleSquash)
	switch p.Mode {
	case store.DeliveryModeDirect:
		verb := mergeStyleVerb(style)
		if p.HasRemote {
			return fmt.Sprintf("Approve → %s into %s and push", verb, base)
		}
		return fmt.Sprintf("Approve → %s into %s (local only)", verb, base)
	case store.DeliveryModePRMerge:
		if p.PRNumber > 0 {
			return fmt.Sprintf("Approve → merge PR #%d (%s) when checks pass", p.PRNumber, style)
		}
		if p.HasForge {
			return fmt.Sprintf("Approve → push branch, open PR and merge (%s) when checks pass", style)
		}
		return "Approve → push branch and show compare URL (no forge credential)"
	case store.DeliveryModePROpen:
		if !p.HasForge {
			return "Approve → push branch and show compare URL (no forge credential)"
		}
		if !p.CanPush {
			if p.Fork != "" {
				return fmt.Sprintf("Approve → push to fork (%s) and open a PR against upstream", p.Fork)
			}
			return "Approve → push to fork and open a PR against upstream"
		}
		return fmt.Sprintf("Approve → push branch and open a PR against %s", base)
	case store.DeliveryModeKeepBranch:
		if p.Branch != "" {
			return fmt.Sprintf("Approve → mark accepted and keep branch %s", p.Branch)
		}
		return "Approve → mark accepted and keep branch"
	case store.DeliveryModeEpic:
		return "Approve"
	default:
		return "Approve"
	}
}

func mergeStyleVerb(style string) string {
	switch style {
	case store.MergeStyleMerge:
		return "merge"
	case store.MergeStyleRebase:
		return "rebase-merge"
	default:
		return "squash-merge"
	}
}

func mergeStylePastTense(style string) string {
	switch style {
	case store.MergeStyleMerge:
		return "Merged"
	case store.MergeStyleRebase:
		return "Rebase-merged"
	default:
		return "Squash-merged"
	}
}

// deliveryOutcome is how one delivery attempt ended: what the task's review records, and
// what its log and the audit say.
type deliveryOutcome struct {
	mode   store.DeliveryMode
	status store.DeliveryStatus
	msg    string
	// meta is the audit's fields beyond mode and status.
	meta map[string]any
	// review sets the review's fields beyond the delivery mode, status and message.
	review func(*store.Review)
}

// settleDelivery records o on t's review, t's log and the audit.
func (h *Hub) settleDelivery(ctx context.Context, t store.Task, o deliveryOutcome) (ReviewResult, error) {
	rv, err := h.saveReview(ctx, t.ID, "", func(r *store.Review) {
		r.DeliveryMode, r.DeliveryStatus, r.DeliveryMessage = o.mode, o.status, o.msg
		if o.review != nil {
			o.review(r)
		}
	})
	h.recordDeliveryOutcome(ctx, t, o.mode, o.status, o.msg, o.meta)
	return ReviewResult{Review: rv}, err
}

// prFields sets a review's PR fields from pr, in state, opened on remoteURL.
func prFields(pr forge.PR, state forge.PRState, remoteURL string) func(*store.Review) {
	return func(r *store.Review) {
		r.PRNumber = pr.Number
		r.PRBase = pr.Base
		r.PRURL = pr.URL
		r.PRState = string(state)
		r.PRChecks = string(pr.Checks)
		r.PRAutoMerge = pr.AutoMerge
		r.PRRemoteURL = remoteURL
	}
}

// remoteField sets a review's PR remote.
func remoteField(remoteURL string) func(*store.Review) {
	return func(r *store.Review) { r.PRRemoteURL = remoteURL }
}

// pushBranch pushes t's branch to its remote, without a forge; it returns the branch
// pushed.
func (h *Hub) pushBranch(ctx context.Context, t store.Task, cfg resolvedDelivery, remoteURL, title string) (string, error) {
	pushRes, err := h.workerGitPush(ctx, t.WorkerID, protocol.GitPushRequest{
		Workdir:       cfg.workdir,
		Branch:        cfg.branch,
		Remote:        cfg.remoteName,
		CommitMessage: h.commitMessage(ctx, t, remoteURL, title),
	})
	if err != nil {
		return "", err
	}
	if !pushRes.OK {
		return "", errors.New(textutil.FirstNonBlank(pushRes.Error, "git push failed"))
	}
	return textutil.FirstNonBlank(pushRes.Branch, cfg.branch), nil
}

// manualPROutcome is a branch pushed with no forge to open its PR/MR: the review shows
// the compare URL.
func manualPROutcome(mode store.DeliveryMode, msg, cmpURL, remoteURL string) deliveryOutcome {
	return deliveryOutcome{mode: mode, status: store.DeliveryStatusManual, msg: msg,
		meta: map[string]any{"compare_url": cmpURL},
		review: func(r *store.Review) {
			r.CompareURL = cmpURL
			r.PRRemoteURL = remoteURL
		}}
}

// onTaskEnteredReview is called when a task completes with git changes. In pr_merge mode,
// it pushes the task branch and opens the PR/MR in the background so CI can run before
// the user approves.
func (h *Hub) onTaskEnteredReview(t store.Task) {
	h.goBackground(func(ctx context.Context) {
		pctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		h.prepareReviewPR(pctx, t)
	})
}

// prepareReviewPR pushes the task branch and opens a PR/MR when the repo's mode is pr_merge.
// The push can take a while: its outcome is kept only if the review is still undecided
// and has no PR, so a decision made meanwhile (whose delivery opens or finds the PR
// itself) is never overwritten.
func (h *Hub) prepareReviewPR(ctx context.Context, t store.Task) {
	cfg := h.resolveDelivery(ctx, t, true)
	if cfg.mode != store.DeliveryModePRMerge || !cfg.hasRemote {
		return
	}
	if cur, err := h.store.GetReview(ctx, t.ID, ""); err == nil {
		if cur.PRNumber > 0 || cur.Decision != "" {
			return
		}
	}
	if cfg.workdir == "" || t.WorkerID == "" || !h.IsWorkerConnected(t.WorkerID) {
		return
	}

	prTitle := textutil.FirstNonBlank(t.Title, textutil.EllipsizeBytes(textutil.FirstLine(t.Prompt), 200), "Task "+t.SID)
	settle := func(o deliveryOutcome) {
		review := o.review
		_, saved, _ := h.saveReviewIf(ctx, t.ID, "", func(r *store.Review) bool {
			if r.Decision != "" || r.PRNumber > 0 {
				return false
			}
			r.DeliveryMode, r.DeliveryStatus, r.DeliveryMessage = o.mode, o.status, o.msg
			if review != nil {
				review(r)
			}
			return true
		})
		if saved {
			h.recordDeliveryOutcome(ctx, t, o.mode, o.status, o.msg, o.meta)
		}
	}
	fRepo, client, forgeErr := h.resolveForgeClient(ctx, cfg.remoteURL)
	if client == nil {
		// No forge or no credential: push branch and show CompareURL.
		branch, err := h.pushBranch(ctx, t, cfg, cfg.remoteURL, prTitle)
		if err != nil {
			settle(deliveryOutcome{mode: store.DeliveryModePRMerge, status: store.DeliveryStatusFailed,
				msg: "Could not push branch for review: " + err.Error(), review: remoteField(cfg.remoteURL)})
			return
		}
		msg := "Branch pushed; open a PR/MR by hand (no forge credential)."
		if forgeErr != nil && !errors.Is(forgeErr, forge.ErrNoCredential) && !errors.Is(forgeErr, forge.ErrUnknownForge) {
			msg = fmt.Sprintf("Branch pushed; open a PR/MR by hand (%v).", forgeErr)
		}
		settle(manualPROutcome(store.DeliveryModePRMerge, msg, compareURLFallback(cfg.remoteURL, branch, cfg.defaultBranch), cfg.remoteURL))
		return
	}

	pr, err := h.pushAndOpenPR(ctx, t, cfg, fRepo, client, prTitle)
	if err != nil {
		settle(deliveryOutcome{mode: store.DeliveryModePRMerge, status: store.DeliveryStatusFailed,
			msg: "Could not open PR/MR: " + err.Error(), review: remoteField(cfg.remoteURL)})
		return
	}
	settle(deliveryOutcome{mode: store.DeliveryModePRMerge, status: store.DeliveryStatusPROpen,
		msg:    fmt.Sprintf("Opened PR #%d for review (%s).", pr.Number, pr.URL),
		meta:   map[string]any{"pr_number": pr.Number, "pr_url": pr.URL},
		review: prFields(pr, pr.State, cfg.remoteURL)})
}

// deliverApproved runs the repo's delivery mode when the user clicks Approve.
func (h *Hub) deliverApproved(ctx context.Context, svc *FleetService, t store.Task, cur store.Review) (ReviewResult, error) {
	if res, ok, err := h.deliverConsolidated(ctx, t); ok {
		return res, err
	}
	if len(t.Checkouts) > 1 {
		return h.deliverMultiRepo(ctx, svc, t, cur)
	}
	if len(t.Checkouts) == 1 && t.Checkouts[0].Path != "" {
		// An issue run's directory holds its repos' checkouts; with one repo bound, its
		// checkout and branch are what is delivered (as each repo's is with several).
		wt := t.Checkouts[0]
		t.EffectiveDir, t.Workdir, t.Branch = wt.Path, wt.Path, cmp.Or(wt.Branch, t.Branch)
	}
	cfg := h.resolveDelivery(ctx, t, true)
	title := textutil.FirstNonBlank(t.Title, textutil.EllipsizeBytes(textutil.FirstLine(t.Prompt), 200), "Task "+t.SID)

	switch cfg.mode {
	case store.DeliveryModeKeepBranch:
		msg := "Accepted; branch kept."
		if cfg.branch != "" {
			msg = fmt.Sprintf("Accepted; branch %s kept.", cfg.branch)
		}
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: store.DeliveryModeKeepBranch, status: store.DeliveryStatusDelivered,
			msg: msg, meta: map[string]any{"branch": cfg.branch}})

	case store.DeliveryModeDirect:
		return h.deliverDirect(ctx, svc, t, cfg, title)

	case store.DeliveryModePRMerge:
		return h.deliverPRMerge(ctx, t, cur, cfg, title)

	case store.DeliveryModePROpen:
		return h.deliverPROpen(ctx, t, cur, cfg, title)

	case store.DeliveryModeEpic:
		// An epic child's mode lives on its review record, never in a setting, so
		// resolveDelivery cannot answer it.
		fallthrough
	default:
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: cfg.mode, status: store.DeliveryStatusFailed,
			msg: fmt.Sprintf("Unknown delivery mode %q", cfg.mode)})
	}
}

func (h *Hub) deliverDirect(ctx context.Context, svc *FleetService, t store.Task, cfg resolvedDelivery, title string) (ReviewResult, error) {
	failed := func(msg string) (ReviewResult, error) {
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: store.DeliveryModeDirect, status: store.DeliveryStatusFailed, msg: msg})
	}
	if cfg.workdir == "" || t.WorkerID == "" {
		return failed("The task has no checkout to merge.")
	}
	if !h.IsWorkerConnected(t.WorkerID) {
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: store.DeliveryModeDirect, status: store.DeliveryStatusOffline,
			msg: h.workerLabel(ctx, t.WorkerID) + " is offline; cannot merge right now."})
	}

	mRes, err := h.workerGitMerge(ctx, t.WorkerID, protocol.GitMergeRequest{
		Workdir:       cfg.workdir,
		SourceBranch:  cfg.branch,
		TargetBranch:  cfg.defaultBranch,
		Style:         cfg.mergeStyle,
		Push:          cfg.hasRemote,
		Remote:        cfg.remoteName,
		CommitMessage: h.commitMessage(ctx, t, cfg.remoteURL, title),
		TaskSID:       textutil.FirstNonBlank(t.SID, t.ID),
		StackBaseSHA:  h.issueStackRetargetBaseSHA(ctx, t, cfg.defaultBranch),
	})
	if err != nil {
		return failed("Asking " + h.workerLabel(ctx, t.WorkerID) + " to merge failed: " + err.Error())
	}

	if mRes.Conflict {
		conflictNote := fmt.Sprintf(
			"Merge conflict while delivering %s into %s (%s). Conflicting files: %s.\nPlease resolve the conflicts against %s and ensure tests pass.",
			textutil.FirstNonBlank(cfg.branch, "your branch"),
			textutil.FirstNonBlank(mRes.TargetBranch, cfg.defaultBranch),
			cfg.mergeStyle,
			strings.Join(mRes.ConflictFiles, ", "),
			textutil.FirstNonBlank(mRes.TargetBranch, cfg.defaultBranch),
		)
		var res ReviewResult
		res.Delivered, res.FollowUpTaskID, res.FollowUpTaskSID, err = h.deliverChanges(ctx, svc, t, conflictNote)
		msg := textutil.FirstNonBlank(mRes.Error, "Merge conflict; sent back to the agent to resolve.")
		if err != nil {
			h.logger.Warn("could not deliver conflict note to agent", "task_id", t.ID, "err", err)
			msg += " (Could not notify agent: " + err.Error() + ")"
		}
		settled, sErr := h.settleDelivery(ctx, t, deliveryOutcome{mode: store.DeliveryModeDirect, status: store.DeliveryStatusConflict, msg: msg,
			meta: map[string]any{
				"conflict_files":    mRes.ConflictFiles,
				"follow_up_task_id": res.FollowUpTaskID,
			},
			review: func(r *store.Review) {
				r.Decision = store.ReviewChangesRequested
				r.Note = conflictNote
				r.FollowUpTaskID = res.FollowUpTaskID
			}})
		res.Review = settled.Review
		return res, sErr
	}

	if !mRes.OK {
		return failed(textutil.FirstNonBlank(mRes.Error, "Direct merge failed."))
	}

	target := textutil.FirstNonBlank(mRes.TargetBranch, cfg.defaultBranch)
	verb := mergeStylePastTense(cfg.mergeStyle)
	msg := fmt.Sprintf("%s into %s (local only).", verb, target)
	if mRes.Pushed {
		msg = fmt.Sprintf("%s into %s and pushed.", verb, target)
	}
	if mRes.Message != "" {
		msg = mRes.Message
	}
	meta := map[string]any{
		"target_branch": target,
		"merge_method":  cfg.mergeStyle,
		"merge_sha":     mRes.MergeSHA,
		"pushed":        mRes.Pushed,
	}
	if mRes.MergedBranch != "" {
		meta["merged_branch"] = mRes.MergedBranch
	}
	if mRes.LocalBehind {
		meta["local_behind"] = true
	}
	res, sErr := h.settleDelivery(ctx, t, deliveryOutcome{mode: store.DeliveryModeDirect, status: store.DeliveryStatusDelivered, msg: msg, meta: meta,
		review: func(r *store.Review) {
			r.MergeMethod = cfg.mergeStyle
			r.MergeSHA = mRes.MergeSHA
		}})
	h.onMerged(ctx, t, h.repoOfRemote(ctx, t, cfg.remoteURL), target, cfg.defaultBranch, mRes.MergeSHA)
	return res, sErr
}

func (h *Hub) deliverPRMerge(ctx context.Context, t store.Task, cur store.Review, cfg resolvedDelivery, title string) (ReviewResult, error) {
	const mode = store.DeliveryModePRMerge
	remoteURL := textutil.FirstNonBlank(cur.PRRemoteURL, cfg.remoteURL)
	if remoteURL == "" {
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusFailed,
			msg: "No git remote configured; cannot open or merge a PR/MR."})
	}
	connected := cfg.workdir != "" && t.WorkerID != "" && h.IsWorkerConnected(t.WorkerID)

	fRepo, client, _ := h.resolveForgeClient(ctx, remoteURL)
	if client == nil {
		// No forge / no credential: push branch (if connected) and show CompareURL.
		branch := cfg.branch
		if connected {
			pushed, err := h.pushBranch(ctx, t, cfg, remoteURL, title)
			if err != nil {
				return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusFailed,
					msg: "Push failed: " + err.Error(), review: remoteField(remoteURL)})
			}
			branch = pushed
		} else if cur.CompareURL == "" {
			return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusOffline,
				msg: h.workerLabel(ctx, t.WorkerID) + " is offline; cannot push branch."})
		}
		cmpURL := textutil.FirstNonBlank(cur.CompareURL, compareURLFallback(remoteURL, branch, cfg.defaultBranch))
		return h.settleDelivery(ctx, t, manualPROutcome(mode, "Branch pushed; open and merge the PR/MR by hand (no forge credential).", cmpURL, remoteURL))
	}

	pr := forge.PR{
		Number:    cur.PRNumber,
		Base:      cur.PRBase,
		URL:       cur.PRURL,
		State:     forge.PRState(cur.PRState),
		Checks:    forge.ChecksState(cur.PRChecks),
		AutoMerge: cur.PRAutoMerge,
	}
	if pr.Number == 0 {
		if !connected {
			return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusOffline,
				msg: h.workerLabel(ctx, t.WorkerID) + " is offline; cannot push branch to open PR."})
		}
		opened, err := h.pushAndOpenPR(ctx, t, cfg, fRepo, client, title)
		if err != nil {
			return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusFailed,
				msg: "Could not open PR/MR: " + err.Error(), review: remoteField(remoteURL)})
		}
		pr = opened
	}
	prMeta := map[string]any{"pr_number": pr.Number, "pr_url": pr.URL}

	mergeRes, fallbackNote, err := mergePRWithFallback(ctx, client, fRepo, pr.Number, forge.MergeMethod(cfg.mergeStyle), title)
	if err != nil {
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusFailed,
			msg: fmt.Sprintf("PR #%d could not be merged: %v", pr.Number, err), meta: prMeta,
			review: prFields(pr, firstPRState(pr.State, forge.PROpen), remoteURL)})
	}

	method := textutil.FirstNonBlank(string(mergeRes.Method), cfg.mergeStyle)
	var status store.DeliveryStatus
	var msg string
	var prState forge.PRState
	switch {
	case mergeRes.Merged:
		status, prState = store.DeliveryStatusDelivered, forge.PRMerged
		msg = cmp.Or(mergeRes.Message, fmt.Sprintf("Merged PR #%d (%s).", pr.Number, method))
	case mergeRes.AutoMergeSet:
		status, prState = store.DeliveryStatusAutoMerge, forge.PROpen
		msg = cmp.Or(mergeRes.Message, fmt.Sprintf("Auto-merge enabled on PR #%d (%s) when checks pass.", pr.Number, method))
	default:
		// The forge took the request but neither merged nor queued it: the PR is still
		// open, and the PR poll delivers it when it merges.
		status, prState = store.DeliveryStatusPROpen, forge.PROpen
		msg = fmt.Sprintf("PR #%d is still open: the forge neither merged it nor enabled auto-merge.", pr.Number)
		if mergeRes.Message != "" {
			msg += " (" + mergeRes.Message + ")"
		}
	}
	if fallbackNote != "" {
		msg = strings.TrimSpace(msg + " " + fallbackNote)
	}
	prMeta["merge_method"] = method
	prMeta["merge_sha"] = mergeRes.SHA
	prMeta["auto_merge"] = mergeRes.AutoMergeSet
	res, sErr := h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: status, msg: msg, meta: prMeta,
		review: func(r *store.Review) {
			prFields(pr, prState, remoteURL)(r)
			r.MergeMethod = method
			r.MergeSHA = mergeRes.SHA
			r.PRAutoMerge = mergeRes.AutoMergeSet
		}})
	if mergeRes.Merged {
		h.onMerged(ctx, t, h.repoOfRemote(ctx, t, remoteURL), cmp.Or(pr.Base, cfg.defaultBranch), cfg.defaultBranch, mergeRes.SHA)
	}
	return res, sErr
}

func (h *Hub) deliverPROpen(ctx context.Context, t store.Task, cur store.Review, cfg resolvedDelivery, title string) (ReviewResult, error) {
	const mode = store.DeliveryModePROpen
	remoteURL := textutil.FirstNonBlank(cur.PRRemoteURL, cfg.remoteURL)
	if remoteURL == "" {
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusFailed,
			msg: "No git remote configured; cannot open a PR/MR."})
	}
	if cfg.workdir == "" || t.WorkerID == "" || !h.IsWorkerConnected(t.WorkerID) {
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusOffline,
			msg: h.workerLabel(ctx, t.WorkerID) + " is offline; cannot push branch."})
	}

	fRepo, client, _ := h.resolveForgeClient(ctx, remoteURL)
	if client == nil {
		branch, err := h.pushBranch(ctx, t, cfg, remoteURL, title)
		if err != nil {
			return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusFailed,
				msg: "Push failed: " + err.Error(), review: remoteField(remoteURL)})
		}
		return h.settleDelivery(ctx, t, manualPROutcome(mode, "Branch pushed; open a PR/MR by hand (no forge credential).",
			compareURLFallback(remoteURL, branch, cfg.defaultBranch), remoteURL))
	}

	pr, err := h.pushAndOpenPR(ctx, t, cfg, fRepo, client, title)
	if err != nil {
		return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusFailed,
			msg: "Could not open PR/MR: " + err.Error(), review: remoteField(remoteURL)})
	}
	return h.settleDelivery(ctx, t, deliveryOutcome{mode: mode, status: store.DeliveryStatusPROpen,
		msg:    fmt.Sprintf("Delivered: PR #%d open (%s).", pr.Number, pr.URL),
		meta:   map[string]any{"pr_number": pr.Number, "pr_url": pr.URL},
		review: prFields(pr, firstPRState(pr.State, forge.PROpen), remoteURL)})
}

// pushAndOpenPR pushes the task branch (to the user's fork when RepoInfo.CanPush is false)
// and finds or opens a PR/MR on the forge.
func (h *Hub) pushAndOpenPR(ctx context.Context, t store.Task, cfg resolvedDelivery, fRepo forge.Repo, client forge.Client, title string) (forge.PR, error) {
	info, infoErr := client.RepoInfo(ctx, fRepo)
	base := cfg.defaultBranch
	if infoErr == nil && info.DefaultBranch != "" {
		base = info.DefaultBranch
	}
	defaultBase := base
	// Stacked on exactly one unmerged blocker with an open PR: open against its branch
	// so the PR shows only this issue's change (retargeted when the blocker merges).
	if stack := h.stackedPRBase(ctx, t, base); stack != "" {
		base = stack
	}

	pushReq := protocol.GitPushRequest{
		Workdir:       cfg.workdir,
		Branch:        cfg.branch,
		Remote:        cfg.remoteName,
		CommitMessage: h.commitMessage(ctx, t, cfg.remoteURL, title),
	}
	if stackBase := h.issueStackRetargetBaseSHA(ctx, t, defaultBase); stackBase != "" {
		pushReq.RebaseOnto = defaultBase
		pushReq.StackBaseSHA = stackBase
	}
	var headOwner string
	if infoErr == nil && !info.CanPush {
		if info.Fork == nil {
			return forge.PR{}, fmt.Errorf("cannot push to %s and no fork is available", fRepo.FullName())
		}
		pushReq.RemoteURL = forkRemoteURL(cfg.remoteURL, *info.Fork)
		headOwner = info.Fork.Owner
	}

	pushRes, err := h.workerGitPush(ctx, t.WorkerID, pushReq)
	if err != nil {
		return forge.PR{}, fmt.Errorf("push branch: %w", err)
	}
	if !pushRes.OK {
		return forge.PR{}, fmt.Errorf("push branch: %s", textutil.FirstNonBlank(pushRes.Error, "git push failed"))
	}
	branch := textutil.FirstNonBlank(pushRes.Branch, cfg.branch)

	findHead := branch
	if headOwner != "" {
		findHead = headOwner + ":" + branch
	}
	if existing, err := client.FindPR(ctx, fRepo, findHead, base); err == nil && existing.Number > 0 {
		return existing, nil
	} else if err != nil && !errors.Is(err, forge.ErrNotFound) {
		return forge.PR{}, err
	}

	body := h.buildPRBody(ctx, t)
	return client.OpenPR(ctx, fRepo, forge.OpenPRRequest{
		Head:      branch,
		HeadOwner: headOwner,
		Base:      base,
		Title:     title,
		Body:      body,
	})
}

func (h *Hub) buildPRBody(ctx context.Context, t store.Task) string {
	var b strings.Builder
	if s := strings.TrimSpace(t.Summary); s != "" {
		b.WriteString("## Summary\n\n")
		b.WriteString(s)
		b.WriteString("\n")
	}
	acc := h.TaskAcceptance(ctx, t)
	if len(acc.Items) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("## Acceptance\n\n")
		for _, it := range acc.Items {
			box := "[ ]"
			if it.Done {
				box = "[x]"
			}
			fmt.Fprintf(&b, "- %s %s\n", box, it.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

// mergePRWithFallback merges prNumber with preferred method and WhenChecksPass=true.
// If the repo disallows the preferred method (either via RepoInfo.AllowedMethods or
// ErrMethodNotAllowed), it falls back to an allowed method and returns a note explaining it.
func mergePRWithFallback(ctx context.Context, client forge.Client, fRepo forge.Repo, prNumber int, preferred forge.MergeMethod, title string) (forge.MergeResult, string, error) {
	if preferred == "" {
		preferred = forge.Squash
	}
	method := preferred
	var fallbackNote string

	var allowed []forge.MergeMethod
	if info, err := client.RepoInfo(ctx, fRepo); err == nil && len(info.AllowedMethods) > 0 {
		allowed = info.AllowedMethods
		if !slices.Contains(allowed, method) {
			method = allowed[0]
			fallbackNote = fmt.Sprintf("(used %s because %s is not allowed by this repository)", method, preferred)
		}
	}

	res, err := client.MergePR(ctx, fRepo, prNumber, forge.MergeRequest{
		Method:         method,
		CommitTitle:    title,
		WhenChecksPass: true,
	})
	if !errors.Is(err, forge.ErrMethodNotAllowed) {
		return res, fallbackNote, err
	}

	// Retry with alternative allowed methods (or standard fallback order).
	candidates := allowed
	if len(candidates) == 0 {
		candidates = []forge.MergeMethod{forge.Squash, forge.Merge, forge.Rebase}
	}
	for _, cand := range candidates {
		if cand == method {
			continue
		}
		res2, err2 := client.MergePR(ctx, fRepo, prNumber, forge.MergeRequest{
			Method:         cand,
			CommitTitle:    title,
			WhenChecksPass: true,
		})
		if err2 == nil {
			note := fmt.Sprintf("(used %s because %s is not allowed by this repository)", cand, preferred)
			return res2, note, nil
		}
		if !errors.Is(err2, forge.ErrMethodNotAllowed) {
			return res2, "", err2
		}
	}
	return res, "", err
}

func (h *Hub) resolveForgeClient(ctx context.Context, remoteURL string) (forge.Repo, forge.Client, error) {
	resolver := h.forgeResolver()
	if resolver == nil || strings.TrimSpace(remoteURL) == "" {
		return forge.Repo{}, nil, forge.ErrNoCredential
	}
	fRepo, err := resolver.Detect(ctx, remoteURL)
	if err != nil {
		return forge.Repo{}, nil, err
	}
	client, err := resolver.Client(ctx, fRepo)
	if err != nil {
		return fRepo, nil, err
	}
	return fRepo, client, nil
}

func (h *Hub) workerGitPush(ctx context.Context, workerID string, req protocol.GitPushRequest) (protocol.GitPushResult, error) {
	rctx, cancel := context.WithTimeout(ctx, gitDeliveryTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, workerID, protocol.MsgGitPush, req)
	if err != nil {
		return protocol.GitPushResult{}, err
	}
	return protocol.DecodePayload[protocol.GitPushResult](env)
}

func (h *Hub) workerGitMerge(ctx context.Context, workerID string, req protocol.GitMergeRequest) (protocol.GitMergeResult, error) {
	rctx, cancel := context.WithTimeout(ctx, gitDeliveryTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, workerID, protocol.MsgGitMerge, req)
	if err != nil {
		return protocol.GitMergeResult{}, err
	}
	return protocol.DecodePayload[protocol.GitMergeResult](env)
}

func (h *Hub) recordDeliveryOutcome(ctx context.Context, t store.Task, mode store.DeliveryMode, status store.DeliveryStatus, msg string, extra map[string]any) {
	h.appendTaskEvent(ctx, t.ID, "delivery", msg)
	meta := map[string]any{"mode": mode, "status": status}
	for k, v := range extra {
		meta[k] = v
	}
	h.recordAudit(ctx, store.AuditEvent{
		Action:   audit.TaskDeliver,
		WorkerID: t.WorkerID,
		TaskID:   t.ID,
		Message:  msg,
		MetaJSON: audit.Meta(meta),
	})
}

// --- Periodic PR state tracking & review comment feedback -----------------------------

func (h *Hub) deliveryPollLoop(ctx context.Context) {
	every := h.DeliveryPollEvery
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			h.PollOpenPRs(pctx)
			cancel()
		}
	}
}

// PollOpenPRs checks every review with an open PR/MR: updates its state/checks (until
// merged or closed) and delivers any new change-request comments to the agent, deduped
// persistently by comment ID.
func (h *Hub) PollOpenPRs(ctx context.Context) {
	resolver := h.forgeResolver()
	if resolver == nil {
		return
	}
	reviews, err := h.store.ListTrackedPRReviews(ctx)
	if err != nil {
		return
	}
	for _, r := range reviews {
		if r.PRState != "" && r.PRState != string(forge.PROpen) && !hasOpenRepoPR(r) {
			continue
		}
		h.pollOnePR(ctx, resolver, r)
	}
}

func (h *Hub) pollOnePR(ctx context.Context, resolver forge.Resolver, r store.Review) {
	fRepo, err := resolver.Detect(ctx, r.PRRemoteURL)
	if err != nil {
		return
	}
	client, err := resolver.Client(ctx, fRepo)
	if err != nil {
		return
	}
	pr, err := client.GetPR(ctx, fRepo, r.PRNumber)
	if err != nil {
		return
	}

	p := prPoll{r: r, pr: pr, repoPRs: r.RepoPRs, allRepos: true}
	p.task, p.taskErr = h.store.GetTask(ctx, r.TaskID)

	stateChanged := string(pr.State) != r.PRState || string(pr.Checks) != r.PRChecks || pr.AutoMerge != r.PRAutoMerge
	// A multi-repo issue is delivered only when every repo's PR has merged.
	reposChanged := false
	if len(r.RepoPRs) > 0 {
		p.allRepos, p.anyRepoClosed, p.repoPRs, reposChanged = h.pollRepoPRs(ctx, resolver, r)
	}
	if stateChanged || reposChanged {
		h.recordPRState(ctx, p)
	}

	if pr.State != forge.PROpen || p.taskErr != nil {
		return
	}
	h.retargetStackedPR(ctx, client, fRepo, r, p.task)

	var since time.Time
	if r.PRLastCommentAt != nil {
		since = *r.PRLastCommentAt
	}
	comments, err := client.ReviewComments(ctx, fRepo, r.PRNumber, since)
	if err != nil || len(comments) == 0 {
		return
	}
	fresh, latest := h.freshReviewComments(ctx, r.TaskID, comments)
	if len(fresh) == 0 {
		return
	}
	h.deliverPRReviewComments(ctx, p, fresh, latest)
}

// prPoll is one tracked PR as pollOnePR read it: the review, the PR, the review's task
// (or why it could not be read), and the repos' PRs of a multi-repo issue.
type prPoll struct {
	r             store.Review
	pr            forge.PR
	task          store.Task
	taskErr       error
	repoPRs       []store.RepoPR
	allRepos      bool
	anyRepoClosed bool
}

// deliveryOutcome is the delivery status and message the PR's state gives ("" when it
// changes neither).
func (p prPoll) deliveryOutcome() (status store.DeliveryStatus, msg string) {
	pr := p.pr
	switch {
	case pr.State == forge.PRClosed:
		status = store.DeliveryStatusClosed
		msg = fmt.Sprintf("PR #%d closed without merging.", pr.Number)
	case p.anyRepoClosed:
		status = store.DeliveryStatusClosed
		msg = "A repo's PR was closed without merging."
	case pr.State == forge.PRMerged && p.allRepos:
		status = store.DeliveryStatusDelivered
		msg = fmt.Sprintf("PR #%d merged.", pr.Number)
		if len(p.r.RepoPRs) > 0 {
			msg = "All repos' PRs merged."
		}
	case pr.State == forge.PRMerged:
		status = store.DeliveryStatusPROpen
		msg = fmt.Sprintf("PR #%d merged; waiting for %s.", pr.Number, repoPRSummary(p.repoPRs))
	}
	return status, msg
}

// recordPRState saves the PR's changed state on the review with its delivery outcome,
// records the outcome, and runs the merge event of a PR merged outside Syre.
func (h *Hub) recordPRState(ctx context.Context, p prPoll) {
	pr, r := p.pr, p.r
	status, msg := p.deliveryOutcome()
	_, _ = h.saveReview(ctx, r.TaskID, "", func(rv *store.Review) {
		rv.PRState = string(pr.State)
		rv.PRChecks = string(pr.Checks)
		rv.PRAutoMerge = pr.AutoMerge
		if pr.URL != "" {
			rv.PRURL = pr.URL
		}
		if len(p.repoPRs) > 0 {
			rv.RepoPRs = p.repoPRs
		}
		if status != "" {
			rv.DeliveryStatus = status
			rv.DeliveryMessage = msg
		}
	})
	if msg != "" && p.taskErr == nil {
		h.recordDeliveryOutcome(ctx, p.task, r.DeliveryMode, status, msg, map[string]any{"pr_number": pr.Number, "pr_url": pr.URL})
	}
	// The delivery event of a PR merged outside Syre's own merge (by a person, or by
	// the forge's auto-merge): a merge into the default branch starts a pipeline run.
	if pr.State == forge.PRMerged && r.PRState != string(forge.PRMerged) && p.taskErr == nil {
		h.onMerged(ctx, p.task, h.repoOfRemote(ctx, p.task, r.PRRemoteURL), cmp.Or(pr.Base, r.PRBase), "", pr.MergeSHA)
	}
}

// freshReviewComments is the changes-requested comments the task has not seen yet, and
// the newest one's time. Comments are marked seen only once they reached the agent: a
// delivery that fails leaves them for the next poll.
func (h *Hub) freshReviewComments(ctx context.Context, taskID string, comments []forge.ReviewComment) ([]forge.ReviewComment, time.Time) {
	var fresh []forge.ReviewComment
	var latest time.Time
	for _, c := range comments {
		if !c.ChangesRequested || strings.TrimSpace(c.Body) == "" || c.ID == "" {
			continue
		}
		if seen, err := h.store.ReviewCommentSeen(ctx, taskID, c.ID); err != nil || seen {
			continue
		}
		fresh = append(fresh, c)
		if c.CreatedAt.After(latest) {
			latest = c.CreatedAt
		}
	}
	return fresh, latest
}

// deliverPRReviewComments delivers the fresh comments to the agent as requested
// changes, then marks them seen and records the review decision.
func (h *Hub) deliverPRReviewComments(ctx context.Context, p prPoll, fresh []forge.ReviewComment, latest time.Time) {
	r, task := p.r, p.task
	note := formatPRReviewComments(r.PRNumber, fresh)
	svc := h.deliveryService()
	_, followID, _, delErr := h.deliverChanges(ctx, svc, task, note)
	if delErr != nil {
		h.logger.Warn("could not deliver PR review comments to agent", "task_id", task.ID, "pr", r.PRNumber, "err", delErr)
		return
	}
	now := h.deliveryClock()
	for _, c := range fresh {
		if _, err := h.store.MarkReviewCommentSeen(ctx, r.TaskID, c.ID, now); err != nil {
			h.logger.Warn("mark PR review comment seen failed", "task_id", task.ID, "comment_id", c.ID, "err", err)
		}
	}
	h.appendTaskEvent(ctx, task.ID, "review", "PR review changes requested: "+textutil.Clip(note, 200))
	_, _ = h.saveReview(ctx, r.TaskID, "", func(rv *store.Review) {
		rv.Decision = store.ReviewChangesRequested
		rv.Note = note
		if followID != "" {
			rv.FollowUpTaskID = followID
		}
		if !latest.IsZero() {
			t := latest.UTC()
			rv.PRLastCommentAt = &t
		}
	})
}

func formatPRReviewComments(prNumber int, comments []forge.ReviewComment) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Review comments on PR #%d requesting changes:\n", prNumber)
	for _, c := range comments {
		loc := ""
		if c.Path != "" {
			loc = c.Path
			if c.Line > 0 {
				loc = fmt.Sprintf("%s:%d", c.Path, c.Line)
			}
			loc = " (" + loc + ")"
		}
		author := textutil.FirstNonBlank(c.Author, "reviewer")
		fmt.Fprintf(&b, "- %s%s: %s\n", author, loc, strings.TrimSpace(c.Body))
	}
	return strings.TrimSpace(b.String())
}

// --- URL helpers ----------------------------------------------------------------------

func firstPRState(s, fallback forge.PRState) forge.PRState {
	if s != "" {
		return s
	}
	return fallback
}

// forkRemoteURL builds a pushable remote URL for fork matching the scheme (SSH vs HTTPS)
// of upstreamURL.
func forkRemoteURL(upstreamURL string, fork forge.Repo) string {
	u := strings.TrimSpace(upstreamURL)
	if strings.HasPrefix(u, "git@") || strings.HasPrefix(u, "ssh://") {
		return fmt.Sprintf("git@%s:%s/%s.git", fork.Host, fork.Owner, fork.Name)
	}
	return fmt.Sprintf("https://%s/%s/%s.git", fork.Host, fork.Owner, fork.Name)
}

// compareURLFallback builds a best-effort web compare URL from a git remote URL when no
// forge Client is available.
func compareURLFallback(remoteURL, head, base string) string {
	host, path := parseRemoteHostPath(remoteURL)
	if host == "" || path == "" || head == "" {
		return ""
	}
	if base == "" {
		base = "main"
	}
	if strings.Contains(strings.ToLower(host), "gitlab") {
		return fmt.Sprintf("https://%s/%s/-/merge_requests/new?merge_request[source_branch]=%s&merge_request[target_branch]=%s",
			host, path, url.QueryEscape(head), url.QueryEscape(base))
	}
	if strings.EqualFold(host, "github.com") {
		return fmt.Sprintf("https://%s/%s/compare/%s...%s?expand=1",
			host, path, escapeBranchPath(base), escapeBranchPath(head))
	}
	return fmt.Sprintf("https://%s/%s/compare/%s...%s",
		host, path, escapeBranchPath(base), escapeBranchPath(head))
}

func escapeBranchPath(branch string) string {
	parts := strings.Split(branch, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func parseRemoteHostPath(remoteURL string) (host, repoPath string) {
	u := strings.TrimSpace(remoteURL)
	if u == "" {
		return "", ""
	}
	// SCP-like SSH: git@github.com:owner/repo.git
	if !strings.Contains(u, "://") {
		if at := strings.IndexByte(u, '@'); at >= 0 {
			u = u[at+1:]
		}
		colon := strings.IndexByte(u, ':')
		if colon <= 0 {
			return "", ""
		}
		host = u[:colon]
		repoPath = strings.TrimSuffix(strings.Trim(u[colon+1:], "/"), ".git")
		return host, repoPath
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return "", ""
	}
	if parsed.Scheme == "file" {
		return "", ""
	}
	host = parsed.Host
	repoPath = strings.TrimSuffix(strings.Trim(parsed.Path, "/"), ".git")
	return host, repoPath
}

// GET /api/tasks/{id}/delivery
func (s *Server) handleTaskDeliveryPlan(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTask(r.Context(), r.PathValue("id"))
	if err != nil {
		writeReviewError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, s.hub.TaskDeliveryPlan(r.Context(), t))
}
