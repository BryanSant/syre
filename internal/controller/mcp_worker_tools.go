package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// forgeStatusMaxComments bounds the review comments one forge_status answer carries (the
// newest are kept): the answer is read by a model.
const forgeStatusMaxComments = 20

// ForgeStatusView selects which read-only forge/CI view forge_status returns.
type ForgeStatusView string

const (
	ForgeViewPR        ForgeStatusView = "pr"
	ForgeViewChecks    ForgeStatusView = "checks"
	ForgeViewPipelines ForgeStatusView = "pipelines"
)

type forgeStatusInput struct {
	View  ForgeStatusView `json:"view" jsonschema:"pr: PR/MR status and review comments; checks: commit CI checks + failure digest; pipelines: recent Syre pipeline runs or step tail"`
	Repo  string          `json:"repo,omitempty" jsonschema:"Repo name, id, or sid (within this session's project)"`
	SHA   string          `json:"sha,omitempty" jsonschema:"For view=checks: commit SHA"`
	RunID string          `json:"run_id,omitempty" jsonschema:"For view=pipelines: optional pipeline run id/sid to inspect"`
	Step  *int            `json:"step,omitzero" jsonschema:"For view=pipelines with run_id: optional 0-based step index to read output tail"`
	Limit int             `json:"limit,omitzero" jsonschema:"For view=pipelines: max runs to list (default 10, max 25)"`
}

// addWorkerServiceTools gives a worker chat forge_status: read-only pull request, CI and
// pipeline state from the hub's own records, so the agent spends no tokens driving a
// forge CLI (or asking the Orchestrator) to learn whether its change is green.
func (h *Hub) addWorkerServiceTools(srv *mcp.Server, cs store.ChatSession) {
	w := workerServiceTools{h: h, chatID: cs.ID}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "forge_status",
		Description: "Read-only pull request, CI check and pipeline state for this session's issue and its project's repos (view: pr, checks, pipelines).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, w.forgeStatus)
}

type workerServiceTools struct {
	h      *Hub
	chatID string
}

func (w workerServiceTools) scope(ctx context.Context) (cs store.ChatSession, projectID, issueID, taskID string, err error) {
	cs, err = w.h.store.GetChatSession(ctx, w.chatID)
	if err != nil {
		return store.ChatSession{}, "", "", "", fmt.Errorf("session not found")
	}
	projectID = strings.TrimSpace(cs.ProjectID)
	issueID = w.h.chatIssueID(ctx, cs)
	taskID = strings.TrimSpace(cs.TaskID)
	if projectID == "" && issueID != "" {
		if tk, iErr := w.h.store.GetIssue(ctx, issueID); iErr == nil {
			projectID = tk.ProjectID
		}
	}
	return cs, projectID, issueID, taskID, nil
}

func (w workerServiceTools) forgeStatus(ctx context.Context, _ *mcp.CallToolRequest, in forgeStatusInput) (*mcp.CallToolResult, any, error) {
	cs, projectID, issueID, taskID, err := w.scope(ctx)
	if err != nil {
		return nil, nil, err
	}
	// Checks and pipeline runs are read by project: a session with none reads nobody's.
	if in.View != ForgeViewPR && projectID == "" {
		return nil, nil, errors.New("this session has no project: checks and pipelines are read per project")
	}
	switch in.View {
	case ForgeViewPR:
		return w.forgeViewPR(ctx, cs, issueID, taskID)
	case ForgeViewChecks:
		return w.forgeViewChecks(ctx, projectID, strings.TrimSpace(in.Repo), strings.TrimSpace(in.SHA))
	case ForgeViewPipelines:
		return w.forgeViewPipelines(ctx, projectID, in)
	default:
		return nil, nil, fmt.Errorf("view must be pr, checks, or pipelines; got %q", in.View)
	}
}

func (w workerServiceTools) forgeViewPR(ctx context.Context, cs store.ChatSession, issueID, taskID string) (*mcp.CallToolResult, any, error) {
	if taskID == "" && issueID != "" {
		if tk, err := w.h.store.GetIssue(ctx, issueID); err == nil && tk.Lease != nil {
			taskID = tk.Lease.TaskID
		}
	}
	reviews, err := w.h.store.ListReviews(ctx)
	if err != nil {
		return nil, nil, err
	}
	var matched []store.Review
	for _, rev := range reviews {
		if (taskID != "" && rev.TaskID == taskID) ||
			(cs.ID != "" && rev.ChatID == cs.ID) {
			matched = append(matched, rev)
		}
	}
	if len(matched) == 0 {
		return fleetapi.JSONToolResult(map[string]any{"prs": []any{}, "message": "no PR or review record found for this session"})
	}
	out := make([]map[string]any, 0, len(matched))
	for _, rev := range matched {
		row := map[string]any{
			"review_id":  rev.ID,
			"pr_number":  rev.PRNumber,
			"pr_url":     rev.PRURL,
			"pr_state":   rev.PRState,
			"pr_checks":  rev.PRChecks,
			"pr_base":    rev.PRBase,
			"auto_merge": rev.PRAutoMerge,
		}
		if len(rev.RepoPRs) > 0 {
			row["repo_prs"] = rev.RepoPRs
		}
		// Fetch live inline review comments when forge client is configured.
		if rev.PRNumber > 0 && rev.PRRemoteURL != "" {
			if fRepo, client, fErr := w.h.resolveForgeClient(ctx, rev.PRRemoteURL); fErr == nil {
				if comments, cErr := client.ReviewComments(ctx, fRepo, rev.PRNumber, time.Time{}); cErr == nil && len(comments) > 0 {
					if over := len(comments) - forgeStatusMaxComments; over > 0 {
						comments = comments[over:]
						row["review_comments_omitted"] = over
					}
					row["review_comments"] = comments
				}
			}
		}
		out = append(out, row)
	}
	return fleetapi.JSONToolResult(map[string]any{"prs": out})
}

func (w workerServiceTools) forgeViewChecks(ctx context.Context, projectID, repoRef, sha string) (*mcp.CallToolResult, any, error) {
	if sha == "" {
		return nil, nil, errors.New("sha is required for view=checks")
	}
	repo, err := w.resolveScopedRepo(ctx, projectID, repoRef)
	if err != nil {
		return nil, nil, err
	}
	st, err := w.h.commitChecks(ctx, repo.ID, sha)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]any{
		"repo":   repo.Name,
		"sha":    st.SHA,
		"state":  st.State,
		"checks": st.Checks,
	}
	if st.Failure != nil {
		fail := map[string]any{"job": st.Failure.Job, "url": st.Failure.URL}
		if dig := st.Failure.Digest.Text(); dig != "" {
			fail["digest"] = dig
		}
		out["failure"] = fail
	}
	return fleetapi.JSONToolResult(out)
}

func (w workerServiceTools) forgeViewPipelines(ctx context.Context, projectID string, in forgeStatusInput) (*mcp.CallToolResult, any, error) {
	if w.h.mods.pipelines == nil {
		return nil, nil, errors.New("pipelines service is not enabled on this hub")
	}
	if runID := strings.TrimSpace(in.RunID); runID != "" {
		run, err := w.h.mods.pipelines.Get(ctx, runID)
		if err != nil {
			return nil, nil, err
		}
		if run.ProjectID != projectID {
			return nil, nil, errors.New("that pipeline run belongs to another project")
		}
		out := map[string]any{"run": run}
		if in.Step != nil {
			tail, tErr := w.h.mods.pipelines.StepTail(ctx, run.ID, *in.Step)
			if tErr != nil {
				return nil, nil, tErr
			}
			out["step_tail"] = tail
		}
		return fleetapi.JSONToolResult(out)
	}

	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 25 {
		limit = 25
	}
	filter := pipeline.RunFilter{ProjectID: projectID, Limit: limit}
	if repoRef := strings.TrimSpace(in.Repo); repoRef != "" {
		repo, err := w.resolveScopedRepo(ctx, projectID, repoRef)
		if err != nil {
			return nil, nil, err
		}
		filter.RepoID = repo.ID
	}
	runs, err := w.h.mods.pipelines.List(ctx, filter)
	if err != nil {
		return nil, nil, err
	}
	return fleetapi.JSONToolResult(map[string]any{"runs": runs})
}

func (w workerServiceTools) resolveScopedRepo(ctx context.Context, projectID, repoRef string) (store.Repo, error) {
	repos, err := w.h.store.ListRepos(ctx, projectID)
	if err != nil {
		return store.Repo{}, err
	}
	if len(repos) == 0 {
		return store.Repo{}, errors.New("no repos registered in this session's project")
	}
	if repoRef == "" {
		if len(repos) == 1 {
			return repos[0], nil
		}
		return store.Repo{}, errors.New("repo is required when project has multiple repos")
	}
	for _, r := range repos {
		if r.ID == repoRef || r.SID == repoRef || strings.EqualFold(r.Name, repoRef) {
			return r, nil
		}
	}
	return store.Repo{}, fmt.Errorf("repo %q not found in session's project scope", repoRef)
}
