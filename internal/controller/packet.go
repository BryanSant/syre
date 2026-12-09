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

	// Resolve already-provisioned checkout paths if available (explicit opts or active leased task).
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

	// Resolve workdirRoot after placement (explicit override > worker facts > lease worker facts).
	workdirRoot := strings.TrimSpace(opts.WorkdirRoot)
	workerID := strings.TrimSpace(opts.WorkerID)
	if workerID == "" && tk.Lease != nil {
		workerID = strings.TrimSpace(tk.Lease.WorkerID)
	}
	if workdirRoot == "" && workerID != "" {
		workdirRoot = h.workerWorkdirRoot(ctx, workerID)
	}

	bindings, err := h.store.ListIssueRepoBindings(ctx, tk.ID)
	if err != nil {
		return protocol.DispatchPacket{}, err
	}
	type boundRepo struct {
		binding store.IssueRepoBinding
		repo    store.Repo
	}
	bound := make([]boundRepo, 0, len(bindings))
	for _, b := range bindings {
		repo, rErr := h.store.GetRepo(ctx, b.RepoID)
		if rErr != nil {
			continue
		}
		bound = append(bound, boundRepo{binding: b, repo: repo})
	}
	sort.Slice(bound, func(i, j int) bool {
		if bound[i].repo.Name != bound[j].repo.Name {
			return bound[i].repo.Name < bound[j].repo.Name
		}
		return bound[i].repo.ID < bound[j].repo.ID
	})

	repos := make([]protocol.DispatchPacketRepo, 0, len(bound))
	var stacked []string
	gateRepos := make([]store.Repo, 0, len(bound))
	for _, br := range bound {
		baseBranch := strings.TrimSpace(br.binding.BaseBranch)
		if baseBranch == "" {
			baseBranch = strings.TrimSpace(br.repo.DefaultBranch)
		}
		branch := strings.TrimSpace(br.binding.TargetBranch)
		if branch == "" {
			branch = h.issueBranch(ctx, tk)
		}
		repoPath := wtByRepo[br.repo.Name]
		if repoPath == "" && workdirRoot != "" {
			repoPath = joinCheckoutPath(workdirRoot, tk.SID, br.repo.Name)
		}
		repos = append(repos, protocol.DispatchPacketRepo{
			Name:   br.repo.Name,
			Path:   repoPath,
			Branch: branch,
		})
		if stack := h.resolveRepoStack(ctx, tk.ID, br.repo.ID, br.repo.Name, baseBranch); len(stack) > 0 {
			if line := formatStackedPacketLine(br.repo.Name, stack); line != "" {
				stacked = append(stacked, line)
			}
		}
		gateRepos = append(gateRepos, br.repo)
	}

	// Acceptance: unchecked items only.
	var acceptance []string
	for _, item := range tk.Acceptance {
		if item.Done {
			continue
		}
		if text := textutil.OneLine(item.Text); text != "" {
			acceptance = append(acceptance, text)
		}
	}

	// Contracts: for each blocked_by issue that is done, pull interface from its latest task digest.
	var contracts []string
	if edges, err := h.store.ListIssueEdges(ctx, tk.ID); err == nil {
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

	verifyCmd := formatVerifyLine(tk.VerifyCmd, gateRepos)

	return protocol.DispatchPacket{
		IssueRef:     store.IssueRef(tk),
		Project:      strings.TrimSpace(proj.Name),
		Repos:        repos,
		Stacked:      stacked,
		Objective:    buildPacketObjective(tk.Title, tk.Body),
		SteeringNote: textutil.OneLine(tk.SteeringNote),
		Lesson:       h.previousAttemptLesson(ctx, tk.ID),
		Acceptance:   acceptance,
		Contracts:    contracts,
		Verify:       verifyCmd,
		Tools:        append([]string(nil), DefaultIssueTools...),
	}, nil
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
