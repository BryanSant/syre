package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"sort"
	"strings"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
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

// PacketOptions tunes dispatch packet compilation (placement context and worktrees).
type PacketOptions struct {
	// WorkerID, when set, is used to resolve the worker's WorkdirRoot from its
	// reported machine facts so repo paths are filled as
	// <root>/.syre/issues/<issue sid>/<repo>.
	WorkerID string
	// WorkdirRoot overrides the worker's reported WorkdirRoot when non-empty.
	WorkdirRoot string
	// Worktrees, when non-empty, supplies already-provisioned worktree paths by repo name.
	Worktrees []store.TaskWorktree
}

// FormatDispatchPrompt combines a compiled dispatch packet with the standing worker instruction.
func FormatDispatchPrompt(pkt protocol.DispatchPacket) string {
	return pkt.Text() + "\n\n" + DispatchStandingInstruction
}

// CompileDispatchPacket builds a protocol.DispatchPacket for issueID from store state
// (project, bound repos, unchecked acceptance items, done blocker interface digests,
// verify command precedence, and tool list).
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

	// Resolve already-provisioned worktree paths if available (explicit opts or active leased task).
	wtByRepo := make(map[string]string)
	for _, wt := range opts.Worktrees {
		if wt.RepoName != "" && wt.WorktreePath != "" {
			wtByRepo[wt.RepoName] = wt.WorktreePath
		}
	}
	if len(wtByRepo) == 0 && tk.Lease != nil && tk.Lease.TaskID != "" {
		if t, err := h.store.GetTask(ctx, tk.Lease.TaskID); err == nil {
			for _, wt := range t.Worktrees {
				if wt.RepoName != "" && wt.WorktreePath != "" {
					wtByRepo[wt.RepoName] = wt.WorktreePath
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
	verifyRepos := make([]verifyRepo, 0, len(bound))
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
			repoPath = joinWorktreePath(workdirRoot, tk.SID, br.repo.Name)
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
		verifyRepos = append(verifyRepos, verifyRepo{Name: br.repo.Name, Cmd: br.repo.VerifyCmd})
	}

	// Acceptance: unchecked items only.
	var acceptance []string
	for _, item := range tk.Acceptance {
		if item.Done {
			continue
		}
		if text := singleLine(item.Text); text != "" {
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

	// Each binding verifies in its own worktree. An issue-level command is one step:
	// that worktree when the issue has exactly one binding, otherwise the issue root.
	verifyCmd := formatVerifyLine(resolveVerifySteps(tk.VerifyCmd, proj.VerifyCmd, verifyRepos))

	return protocol.DispatchPacket{
		IssueRef:     store.IssueRef(tk),
		Project:      strings.TrimSpace(proj.Name),
		Repos:        repos,
		Stacked:      stacked,
		Objective:    buildPacketObjective(tk.Title, tk.Body),
		SteeringNote: singleLine(tk.SteeringNote),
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
	return oneLine(cmpOr(last.Detail, "it stalled: no progress through Syre's notes"), 240)
}

func (h *Hub) workerWorkdirRoot(ctx context.Context, workerID string) string {
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return ""
	}
	if f := decodeWorkerFacts(w.FactsJSON); f != nil && strings.TrimSpace(f.WorkdirRoot) != "" {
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
		if iface := singleLine(d.Interface); iface != "" {
			return iface
		}
		// Latest task with a digest had no interface; don't fall back to stale attempts.
		return ""
	}
	return ""
}

func buildPacketObjective(title, body string) string {
	t := singleLine(title)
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
	return singleLine(strings.Join(parts, " "))
}

// verifyRepo is one bound repo's name and its own verify_cmd (maybe empty).
type verifyRepo struct {
	Name string
	Cmd  string
}

// resolveVerifySteps chooses the commands syred runs for an issue.
// A non-empty issue command is a single step: the one binding's worktree when the
// issue has exactly one repo, otherwise the issue workdir (empty RepoName).
// With no issue command, each repo runs its verify_cmd, or the project command when
// the repo has none. Empty commands are skipped. repos is already sorted by name.
func resolveVerifySteps(issueCmd, projectCmd string, repos []verifyRepo) []protocol.AgentChatVerify {
	issueCmd = singleLine(issueCmd)
	projectCmd = singleLine(projectCmd)
	if issueCmd != "" {
		if len(repos) == 1 {
			return []protocol.AgentChatVerify{{RepoName: repos[0].Name, Cmd: issueCmd}}
		}
		return []protocol.AgentChatVerify{{Cmd: issueCmd}}
	}
	var steps []protocol.AgentChatVerify
	for _, r := range repos {
		cmd := singleLine(r.Cmd)
		if cmd == "" {
			cmd = projectCmd
		}
		if cmd == "" {
			continue
		}
		steps = append(steps, protocol.AgentChatVerify{RepoName: r.Name, Cmd: cmd})
	}
	return steps
}

// formatVerifyLine is the packet's verify line. An issue-root command stays bare.
// Every other step is "repo: cmd", joined with "; ".
func formatVerifyLine(steps []protocol.AgentChatVerify) string {
	if len(steps) == 0 {
		return ""
	}
	if len(steps) == 1 && strings.TrimSpace(steps[0].RepoName) == "" {
		return steps[0].Cmd
	}
	parts := make([]string, 0, len(steps))
	for _, s := range steps {
		if name := strings.TrimSpace(s.RepoName); name != "" {
			parts = append(parts, name+": "+s.Cmd)
		} else if s.Cmd != "" {
			parts = append(parts, s.Cmd)
		}
	}
	return strings.Join(parts, "; ")
}

// issueVerifies resolves the verification steps for issueID. The packet line and
// the commands syred runs come from the same steps.
func (h *Hub) issueVerifies(ctx context.Context, issueID string) []protocol.AgentChatVerify {
	if issueID == "" {
		return nil
	}
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return nil
	}
	var repos []verifyRepo
	if bindings, err := h.store.ListIssueRepoBindings(ctx, tk.ID); err == nil && len(bindings) > 0 {
		loaded := make([]store.Repo, 0, len(bindings))
		for _, b := range bindings {
			if r, rErr := h.store.GetRepo(ctx, b.RepoID); rErr == nil {
				loaded = append(loaded, r)
			}
		}
		sort.Slice(loaded, func(i, j int) bool {
			if loaded[i].Name != loaded[j].Name {
				return loaded[i].Name < loaded[j].Name
			}
			return loaded[i].ID < loaded[j].ID
		})
		for _, r := range loaded {
			repos = append(repos, verifyRepo{Name: r.Name, Cmd: r.VerifyCmd})
		}
	}
	var projCmd string
	if tk.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			projCmd = p.VerifyCmd
		}
	}
	return resolveVerifySteps(tk.VerifyCmd, projCmd, repos)
}

func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func joinWorktreePath(root, issueSID, repoName string) string {
	sep := "/"
	if strings.Contains(root, `\`) {
		sep = `\`
	}
	root = strings.TrimRight(root, `/\`)
	return root + sep + gitutil.MetaDir + sep + gitutil.IssuesDir + sep + issueSID + sep + repoName
}
