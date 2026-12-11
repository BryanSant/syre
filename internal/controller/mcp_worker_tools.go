package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxWorkerArtifactPutBytes = 4 << 20   // 4 MiB cap over MCP
	maxWorkerArtifactGetBytes = 128 << 10 // 128 KiB inline read cap over MCP
)

// workArtifact is a named artifact uploaded by a managed worker session (or read from
// the project's scope) backed by the hub's content-addressed blob.Store.
type workArtifact struct {
	ID          string      `json:"id"`
	ProjectID   string      `json:"project_id,omitempty"`
	IssueID     string      `json:"issue_id,omitempty"`
	TaskID      string      `json:"task_id,omitempty"`
	ChatID      string      `json:"chat_id,omitempty"`
	Name        string      `json:"name"`
	ContentType string      `json:"content_type,omitempty"`
	Digest      blob.Digest `json:"digest"`
	Size        int64       `json:"size"`
	CreatedAt   time.Time   `json:"created_at"`
}

// workArtifactRegistry tracks work artifacts and implements blob.Referrer so hub blob GC
// preserves every digest referenced by a worker artifact.
type workArtifactRegistry struct {
	mu      sync.RWMutex
	items   map[string]workArtifact // id -> artifact
	memBlob map[blob.Digest][]byte  // fallback when Hub has no disk/object blob.Store (tests)
}

func (r *workArtifactRegistry) Put(ctx context.Context, bs blob.Store, art workArtifact, data []byte) (workArtifact, error) {
	sum := sha256.Sum256(data)
	digest := blob.Digest("sha256:" + hex.EncodeToString(sum[:]))
	if bs != nil {
		if _, err := bs.Put(ctx, digest, int64(len(data)), bytes.NewReader(data)); err != nil {
			return workArtifact{}, fmt.Errorf("store blob: %w", err)
		}
	}
	art.ID = "art-" + ids.UUID()[:8]
	art.Digest = digest
	art.Size = int64(len(data))
	art.CreatedAt = time.Now().UTC()

	r.mu.Lock()
	if r.items == nil {
		r.items = make(map[string]workArtifact)
	}
	r.items[art.ID] = art
	if bs == nil {
		if r.memBlob == nil {
			r.memBlob = make(map[blob.Digest][]byte)
		}
		cp := make([]byte, len(data))
		copy(cp, data)
		r.memBlob[digest] = cp
	}
	r.mu.Unlock()
	return art, nil
}

func (r *workArtifactRegistry) List(projectID, issueID string) []workArtifact {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []workArtifact
	for _, a := range r.items {
		if issueID != "" {
			if a.IssueID != issueID {
				continue
			}
		} else if projectID != "" {
			if a.ProjectID != projectID {
				continue
			}
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (r *workArtifactRegistry) Find(projectID, issueID, id, name, digest string) (workArtifact, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var best workArtifact
	found := false
	for _, a := range r.items {
		// Enforce project/issue scope strictly.
		if projectID != "" && a.ProjectID != projectID {
			continue
		}
		if projectID == "" && issueID != "" && a.IssueID != issueID {
			continue
		}
		match := (id != "" && a.ID == id) ||
			(digest != "" && string(a.Digest) == digest) ||
			(name != "" && strings.EqualFold(a.Name, name))
		if !match {
			continue
		}
		if !found || a.CreatedAt.After(best.CreatedAt) {
			best = a
			found = true
		}
	}
	return best, found
}

func (r *workArtifactRegistry) ReadBytes(ctx context.Context, bs blob.Store, d blob.Digest, limit int64) ([]byte, bool, error) {
	if bs != nil {
		rc, _, err := bs.Get(ctx, d)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = rc.Close() }()
		raw, err := io.ReadAll(io.LimitReader(rc, limit+1))
		if err != nil {
			return nil, false, err
		}
		if int64(len(raw)) > limit {
			return raw[:limit], true, nil
		}
		return raw, false, nil
	}
	r.mu.RLock()
	raw, ok := r.memBlob[d]
	r.mu.RUnlock()
	if !ok {
		return nil, false, blob.ErrNotFound
	}
	if int64(len(raw)) > limit {
		return raw[:limit], true, nil
	}
	return raw, false, nil
}

// ReferencedDigests implements blob.Referrer for hub blob garbage collection.
func (r *workArtifactRegistry) ReferencedDigests(_ context.Context) ([]blob.Digest, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]blob.Digest, 0, len(r.items))
	for _, a := range r.items {
		if a.Digest != "" {
			out = append(out, a.Digest)
		}
	}
	return out, nil
}

// --- Scoped Worker MCP Tool Inputs ---

type artifactPutInput struct {
	Name        string `json:"name" jsonschema:"Artifact filename or logical name (e.g. 'benchmark.json', 'build.log')"`
	Content     string `json:"content" jsonschema:"Artifact content (UTF-8 text by default, or base64 when encoding=base64)"`
	Encoding    string `json:"encoding,omitempty" jsonschema:"utf8 (default) or base64"`
	ContentType string `json:"content_type,omitempty" jsonschema:"Optional MIME type (e.g. text/plain, application/json)"`
}

type artifactListInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"issue (default when working on an issue) or project"`
}

type artifactGetInput struct {
	ID     string `json:"id,omitempty" jsonschema:"Artifact id (art-...)"`
	Name   string `json:"name,omitempty" jsonschema:"Artifact name (returns newest match in scope)"`
	Digest string `json:"digest,omitempty" jsonschema:"Artifact sha256 digest"`
}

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

// addWorkerServiceTools registers scoped artifact and read-only forge/CI inspection tools
// on managed non-Orchestrator worker chats so workers talk directly to the hub without
// brokering through the Orchestrator.
func (h *Hub) addWorkerServiceTools(srv *mcp.Server, cs store.ChatSession) {
	w := workerServiceTools{h: h, chatID: cs.ID}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "artifact_put",
		Description: "Upload a named artifact (<= 4 MiB) to the hub's blob store scoped to this session's issue/project.",
	}, w.artifactPut)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "artifact_list",
		Description: "List artifacts (and recent pipeline artifacts) in this session's issue or project scope.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, w.artifactList)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "artifact_get",
		Description: "Read a named or digested artifact from this session's issue/project scope (capped to 128 KiB).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, w.artifactGet)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "forge_status",
		Description: "Read-only forge/CI/pipeline inspection scoped to this session's issue and project repos (view: pr, checks, pipelines).",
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

func (w workerServiceTools) artifactPut(ctx context.Context, _ *mcp.CallToolRequest, in artifactPutInput) (*mcp.CallToolResult, any, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, nil, errors.New("name is required")
	}
	var data []byte
	switch strings.ToLower(strings.TrimSpace(in.Encoding)) {
	case "", "utf8", "utf-8", "text":
		data = []byte(in.Content)
	case "base64":
		var err error
		data, err = base64.StdEncoding.DecodeString(in.Content)
		if err != nil {
			return nil, nil, fmt.Errorf("decode base64 content: %w", err)
		}
	default:
		return nil, nil, fmt.Errorf("unsupported encoding %q (use utf8 or base64)", in.Encoding)
	}
	if len(data) > maxWorkerArtifactPutBytes {
		return nil, nil, fmt.Errorf("artifact exceeds max size of %d bytes", maxWorkerArtifactPutBytes)
	}
	cs, projectID, issueID, taskID, err := w.scope(ctx)
	if err != nil {
		return nil, nil, err
	}
	ct := strings.TrimSpace(in.ContentType)
	if ct == "" {
		ct = "text/plain; charset=utf-8"
	}
	art, err := w.h.workArtifacts.Put(ctx, w.h.mods.blobStore, workArtifact{
		ProjectID:   projectID,
		IssueID:     issueID,
		TaskID:      taskID,
		ChatID:      cs.ID,
		Name:        name,
		ContentType: ct,
	}, data)
	if err != nil {
		return nil, nil, err
	}
	return fleetapi.JSONToolResult(art)
}

func (w workerServiceTools) artifactList(ctx context.Context, _ *mcp.CallToolRequest, in artifactListInput) (*mcp.CallToolResult, any, error) {
	_, projectID, issueID, _, err := w.scope(ctx)
	if err != nil {
		return nil, nil, err
	}
	scope := strings.ToLower(strings.TrimSpace(in.Scope))
	if scope == "" {
		if issueID != "" {
			scope = "issue"
		} else {
			scope = "project"
		}
	}
	var arts []workArtifact
	switch scope {
	case "issue":
		if issueID == "" {
			return nil, nil, errors.New("session is not bound to an issue; use scope=project")
		}
		arts = w.h.workArtifacts.List(projectID, issueID)
	case "project":
		arts = w.h.workArtifacts.List(projectID, "")
	default:
		return nil, nil, fmt.Errorf("scope must be issue or project, got %q", scope)
	}

	out := map[string]any{
		"scope":     scope,
		"artifacts": arts,
	}
	if w.h.mods.pipelines != nil && projectID != "" {
		if repos, rErr := w.h.store.ListRepos(ctx, projectID); rErr == nil {
			var pipeArts []pipeline.Artifact
			for _, repo := range repos {
				if pa, aErr := w.h.mods.pipelines.Artifacts(ctx, pipeline.ArtifactFilter{RepoID: repo.ID, Limit: 10}); aErr == nil {
					pipeArts = append(pipeArts, pa...)
				}
			}
			if len(pipeArts) > 0 {
				out["pipeline_artifacts"] = pipeArts
			}
		}
	}
	return fleetapi.JSONToolResult(out)
}

func (w workerServiceTools) artifactGet(ctx context.Context, _ *mcp.CallToolRequest, in artifactGetInput) (*mcp.CallToolResult, any, error) {
	id := strings.TrimSpace(in.ID)
	name := strings.TrimSpace(in.Name)
	digest := strings.TrimSpace(in.Digest)
	if id == "" && name == "" && digest == "" {
		return nil, nil, errors.New("id, name, or digest is required")
	}
	_, projectID, issueID, _, err := w.scope(ctx)
	if err != nil {
		return nil, nil, err
	}
	art, ok := w.h.workArtifacts.Find(projectID, issueID, id, name, digest)
	if !ok {
		return nil, nil, errors.New("artifact not found in session scope")
	}
	raw, truncated, err := w.h.workArtifacts.ReadBytes(ctx, w.h.mods.blobStore, art.Digest, maxWorkerArtifactGetBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("read artifact blob: %w", err)
	}
	return fleetapi.JSONToolResult(map[string]any{
		"artifact":  art,
		"content":   string(raw),
		"truncated": truncated,
	})
}

func (w workerServiceTools) forgeStatus(ctx context.Context, _ *mcp.CallToolRequest, in forgeStatusInput) (*mcp.CallToolResult, any, error) {
	cs, projectID, issueID, taskID, err := w.scope(ctx)
	if err != nil {
		return nil, nil, err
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
		if projectID != "" && run.ProjectID != projectID {
			return nil, nil, errors.New("access denied: pipeline run belongs to a different project")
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
