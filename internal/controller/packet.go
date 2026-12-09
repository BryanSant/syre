package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"sort"
	"strings"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/pipeline/spec"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// DispatchStandingInstruction is appended as one standing line after the compiled
// dispatch packet when dispatching an issue task.
const DispatchStandingInstruction = "Work only in the repos listed. Use issue_check as you complete acceptance items, issue_followup for out-of-scope findings, ask_user when blocked. To wait for something slow (CI, another issue, a job), call wait_for and end your turn; if you keep your own watcher, declare it with waiting_on."

// DefaultIssueTools is the agent-facing issue tool set advertised in a dispatch packet.
var DefaultIssueTools = []string{
	"issue_get",
	"issue_check",
	"issue_comment",
	"issue_followup",
	"ask_user",
}

// PacketOptions tunes dispatch packet compilation (placement context and checkouts).
type PacketOptions struct {
	// WorkerID, when set, is used to resolve the worker's WorkdirRoot from its
	// reported machine facts so repo paths are filled as
	// <root>/.syre/checkouts/<issue sid>/<repo>.
	WorkerID string
	// WorkdirRoot overrides the worker's reported WorkdirRoot when non-empty.
	WorkdirRoot string
	// Checkouts, when non-empty, supplies already-provisioned checkout paths by repo name.
	Checkouts []store.TaskCheckout
}

// FormatDispatchPrompt combines a compiled dispatch packet with the standing worker instruction.
func FormatDispatchPrompt(pkt protocol.DispatchPacket) string {
	return pkt.Text() + "\n\n" + DispatchStandingInstruction
}

// CompileDispatchPacket builds a protocol.DispatchPacket for issueID from store state
// (project, bound repos, unchecked acceptance items, done blocker interface digests,
// the issue gate, and tool list).
func (h *Hub) CompileDispatchPacket(ctx context.Context, issueID string, opts PacketOptions) (protocol.DispatchPacket, error) {
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return protocol.DispatchPacket{}, err
	}

	var proj store.Project
	if tk.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			proj = p
		}
	}
	bound, err := h.packetBoundRepos(ctx, tk.ID)
	if err != nil {
		return protocol.DispatchPacket{}, err
	}
	pr := h.packetRepos(ctx, tk, bound, packetPaths{
		checkouts:   h.packetCheckouts(ctx, tk, opts),
		workdirRoot: h.packetWorkdirRoot(ctx, tk, opts),
	})
	return protocol.DispatchPacket{
		IssueRef:     store.IssueRef(tk),
		Project:      strings.TrimSpace(proj.Name),
		Repos:        pr.repos,
		Stacked:      pr.stacked,
		Objective:    buildPacketObjective(tk.Title, tk.Body),
		SteeringNote: textutil.OneLine(tk.SteeringNote),
		Lesson:       h.previousAttemptLesson(ctx, tk.ID),
		Acceptance:   uncheckedAcceptance(tk),
		Contracts:    h.blockerContracts(ctx, tk.ID),
		Verify:       formatVerifyLine(tk.VerifyCmd, pr.gateRepos),
		Tools:        append([]string(nil), DefaultIssueTools...),
	}, nil
}

// packetBoundRepo is one repo an issue is bound to, with its binding.
type packetBoundRepo struct {
	binding store.IssueRepoBinding
	repo    store.Repo
}

// packetPaths is where a packet's repos are checked out: the provisioned checkouts by
// repo name, else under the workdir root.
type packetPaths struct {
	checkouts   map[string]string
	workdirRoot string
}

// packetRepoPlan is a packet's repos: their lines, the stacked-blocker lines, and the
// repos the verify gate runs in.
type packetRepoPlan struct {
	repos     []protocol.DispatchPacketRepo
	stacked   []string
	gateRepos []store.Repo
}

// packetCheckouts is the already-provisioned checkout paths by repo name: the options',
// else the active leased task's.
func (h *Hub) packetCheckouts(ctx context.Context, tk store.Issue, opts PacketOptions) map[string]string {
	wtByRepo := make(map[string]string)
	for _, wt := range opts.Checkouts {
		if wt.RepoName != "" && wt.Path != "" {
			wtByRepo[wt.RepoName] = wt.Path
		}
	}
	if len(wtByRepo) == 0 && tk.Lease != nil && tk.Lease.TaskID != "" {
		if t, err := h.store.GetTask(ctx, tk.Lease.TaskID); err == nil {
			for _, wt := range t.Checkouts {
				if wt.RepoName != "" && wt.Path != "" {
					wtByRepo[wt.RepoName] = wt.Path
				}
			}
		}
	}
	return wtByRepo
}

// packetWorkdirRoot resolves the workdir root after placement: the explicit override,
// else the worker's facts, else the lease worker's.
func (h *Hub) packetWorkdirRoot(ctx context.Context, tk store.Issue, opts PacketOptions) string {
	workdirRoot := strings.TrimSpace(opts.WorkdirRoot)
	workerID := strings.TrimSpace(opts.WorkerID)
	if workerID == "" && tk.Lease != nil {
		workerID = strings.TrimSpace(tk.Lease.WorkerID)
	}
	if workdirRoot == "" && workerID != "" {
		workdirRoot = h.workerWorkdirRoot(ctx, workerID)
	}
	return workdirRoot
}

// packetBoundRepos is the issue's bound repos that exist, sorted by name then id.
func (h *Hub) packetBoundRepos(ctx context.Context, issueID string) ([]packetBoundRepo, error) {
	bindings, err := h.store.ListIssueRepoBindings(ctx, issueID)
	if err != nil {
		return nil, err
	}
	bound := make([]packetBoundRepo, 0, len(bindings))
	for _, b := range bindings {
		repo, rErr := h.store.GetRepo(ctx, b.RepoID)
		if rErr != nil {
			continue
		}
		bound = append(bound, packetBoundRepo{binding: b, repo: repo})
	}
	sort.Slice(bound, func(i, j int) bool {
		if bound[i].repo.Name != bound[j].repo.Name {
			return bound[i].repo.Name < bound[j].repo.Name
		}
		return bound[i].repo.ID < bound[j].repo.ID
	})
	return bound, nil
}

// packetRepos is each bound repo's packet line (path and branch), its stacked
// unmerged blockers, and the repos the gate runs in.
func (h *Hub) packetRepos(ctx context.Context, tk store.Issue, bound []packetBoundRepo, paths packetPaths) packetRepoPlan {
	plan := packetRepoPlan{
		repos:     make([]protocol.DispatchPacketRepo, 0, len(bound)),
		gateRepos: make([]store.Repo, 0, len(bound)),
	}
	for _, br := range bound {
		baseBranch := strings.TrimSpace(br.binding.BaseBranch)
		if baseBranch == "" {
			baseBranch = strings.TrimSpace(br.repo.DefaultBranch)
		}
		branch := strings.TrimSpace(br.binding.TargetBranch)
		if branch == "" {
			branch = h.issueBranch(ctx, tk)
		}
		repoPath := paths.checkouts[br.repo.Name]
		if repoPath == "" && paths.workdirRoot != "" {
			repoPath = joinCheckoutPath(paths.workdirRoot, tk.SID, br.repo.Name)
		}
		plan.repos = append(plan.repos, protocol.DispatchPacketRepo{
			Name:   br.repo.Name,
			Path:   repoPath,
			Branch: branch,
		})
		if stack := h.resolveRepoStack(ctx, tk.ID, br.repo.ID, br.repo.Name, baseBranch); len(stack) > 0 {
			if line := formatStackedPacketLine(br.repo.Name, stack); line != "" {
				plan.stacked = append(plan.stacked, line)
			}
		}
		plan.gateRepos = append(plan.gateRepos, br.repo)
	}
	return plan
}

// uncheckedAcceptance is the issue's unchecked acceptance items, one line each.
func uncheckedAcceptance(tk store.Issue) []string {
	var acceptance []string
	for _, item := range tk.Acceptance {
		if item.Done {
			continue
		}
		if text := textutil.OneLine(item.Text); text != "" {
			acceptance = append(acceptance, text)
		}
	}
	return acceptance
}

// blockerContracts is, for each blocked_by issue that is done, the interface from its
// latest task digest.
func (h *Hub) blockerContracts(ctx context.Context, issueID string) []string {
	var contracts []string
	if edges, err := h.store.ListIssueEdges(ctx, issueID); err == nil {
		for _, e := range edges {
			blocker, bErr := h.store.GetIssue(ctx, e.BlockedByID)
			if bErr != nil || blocker.Status != store.IssueStatusDone {
				continue
			}
			if iface := h.latestIssueInterfaceDigest(ctx, blocker.ID); iface != "" {
				contracts = append(contracts, fmt.Sprintf("%s (done): %s", store.IssueRef(blocker), iface))
			}
		}
	}
	return contracts
}

// previousAttemptLesson says what stalled the issue's last ended attempt ("" when it did
// not stall): its record's detail, written by the hub when it ended it.
func (h *Hub) previousAttemptLesson(ctx context.Context, issueID string) string {
	rows, err := h.store.ListAttempts(ctx, issueID, "")
	if err != nil {
		return ""
	}
	var last *store.Attempt
	for i := range rows {
		r := &rows[i]
		if r.EndedAt == nil {
			continue
		}
		if last == nil || r.EndedAt.After(*last.EndedAt) {
			last = r
		}
	}
	if last == nil || last.FailureCategory != protocol.ErrKindStalled {
		return ""
	}
	return textutil.Clip(cmp.Or(last.Detail, "it stalled: no progress through Syre's notes"), 240)
}

func (h *Hub) workerWorkdirRoot(ctx context.Context, workerID string) string {
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return ""
	}
	if f := protocol.DecodeMachineFacts(w.FactsJSON); f != nil && strings.TrimSpace(f.WorkdirRoot) != "" {
		return strings.TrimSpace(f.WorkdirRoot)
	}
	return ""
}

func (h *Hub) latestIssueInterfaceDigest(ctx context.Context, issueID string) string {
	tasks, err := h.store.ListTasksByIssue(ctx, issueID)
	if err != nil {
		return ""
	}
	for _, t := range tasks {
		if strings.TrimSpace(t.DigestJSON) == "" {
			continue
		}
		var d protocol.RunDigest
		if err := json.Unmarshal([]byte(t.DigestJSON), &d, protocol.JSONOptions); err != nil {
			continue
		}
		if iface := textutil.OneLine(d.Interface); iface != "" {
			return iface
		}
		// Latest task with a digest had no interface; don't fall back to stale attempts.
		return ""
	}
	return ""
}

func buildPacketObjective(title, body string) string {
	t := textutil.OneLine(title)
	p := firstParagraph(body)
	if p == "" {
		return t
	}
	if t == "" {
		return p
	}
	if strings.HasPrefix(strings.ToLower(p), strings.ToLower(t)) {
		return p
	}
	last := t[len(t)-1]
	if last == '.' || last == '!' || last == '?' {
		return t + " " + p
	}
	return t + ". " + p
}

func firstParagraph(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(body, "\n")
	var parts []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if len(parts) > 0 {
				break
			}
			continue
		}
		parts = append(parts, trimmed)
	}
	return textutil.OneLine(strings.Join(parts, " "))
}

// maxVerifyLine caps the packet's verify line (about 60 tokens).
const maxVerifyLine = 240

// formatVerifyLine is the packet's verify line: what the issue gate runs when the agent's
// turn ends, in order. The issue's verify_cmd comes first, bare. A repo with a
// hub-stored pipeline lists its gate steps as "repo/step: run". A repo without one is
// gated by its own .syre/pipeline.toml, which the hub cannot read, so the line points
// the agent at it. repos is sorted by name.
func formatVerifyLine(issueCmd string, repos []store.Repo) string {
	var parts []string
	if cmd := textutil.OneLine(issueCmd); cmd != "" {
		parts = append(parts, cmd)
	}
	for _, r := range repos {
		if strings.TrimSpace(r.Pipeline) == "" {
			parts = append(parts, r.Name+": "+spec.Path)
			continue
		}
		p, err := spec.Parse([]byte(r.Pipeline))
		if err != nil {
			continue
		}
		for _, s := range p.GateSteps() {
			parts = append(parts, r.Name+"/"+s.Name+": "+textutil.OneLine(s.Run))
		}
	}
	return textutil.Clip(strings.Join(parts, "; "), maxVerifyLine)
}

func joinCheckoutPath(root, issueSID, repoName string) string {
	sep := "/"
	if strings.Contains(root, `\`) {
		sep = `\`
	}
	root = strings.TrimRight(root, `/\`)
	return root + sep + gitutil.MetaDir + sep + gitutil.CheckoutsDir + sep + issueSID + sep + repoName
}
