package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/oneshot"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

// ephemeralChatPart routes events for short-lived one-shot classifier turns without
// persisting them to chat_sessions.
type ephemeralChatPart struct {
	ephemeralMu    sync.Mutex
	ephemeralChats map[string]chan protocol.AgentChatEvent
}

// Projects Backbone Phase 4 (ijsgn5 / epic iyce7g):
// Optional low-effort LLM classifier for multi-repo project grouping, human-readable
// naming, and shared-repo disambiguation. Always read-only preview / confirm-before-apply,
// with strict timeout, strict JSON parsing, and graceful fallback to deterministic output.

// DiscoveryClassifierFunc runs a bounded single-turn classification prompt and returns
// the raw assistant text along with the model and effort used.
type DiscoveryClassifierFunc func(ctx context.Context, systemPrompt, userPrompt string) (raw, model, effort string, err error)

// ClassifiedProjectGroup is one proposed project (possibly merging multiple repos) returned
// by POST /api/projects/discovery/classify.
type ClassifiedProjectGroup struct {
	ProjectName       string                   `json:"project_name"`
	ExistingProjectID string                   `json:"existing_project_id,omitempty"`
	Rationale         string                   `json:"rationale,omitempty"`
	Repos             []DiscoveredRepoProposal `json:"repos"`
}

// ProjectDiscoveryClassifyResponse is served by POST /api/projects/discovery/classify.
type ProjectDiscoveryClassifyResponse struct {
	Mode           string                   `json:"mode"` // "ai" | "deterministic"
	Model          string                   `json:"model,omitempty"`
	Effort         string                   `json:"effort,omitempty"`
	FallbackReason string                   `json:"fallback_reason,omitempty"`
	Groups         []ClassifiedProjectGroup `json:"groups"`
}

type discoveryClassifyRequest struct {
	Proposals []DiscoveredRepoProposal `json:"proposals,omitempty"`
}

// SharedRepoDisambiguateRequest is accepted by POST /api/projects/discovery/disambiguate.
type SharedRepoDisambiguateRequest struct {
	RepoID              string   `json:"repo_id,omitempty"`
	RemoteURL           string   `json:"remote_url,omitempty"`
	CandidateProjectIDs []string `json:"candidate_project_ids,omitempty"`
	Prompt              string   `json:"prompt,omitempty"`
	Branch              string   `json:"branch,omitempty"`
	TouchedRepos        []string `json:"touched_repos,omitempty"`
}

// SharedRepoDisambiguateResponse is served by POST /api/projects/discovery/disambiguate.
type SharedRepoDisambiguateResponse struct {
	Mode           string `json:"mode"` // "ai" | "deterministic"
	ProjectID      string `json:"project_id,omitempty"`
	ProjectName    string `json:"project_name,omitempty"`
	Confidence     string `json:"confidence,omitempty"` // "high" | "medium" | "low"
	Rationale      string `json:"rationale,omitempty"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// --- Ephemeral agent chat plumbing (Hub) ----------------------------------------------------

func (h *Hub) registerEphemeralChat(chatID string) chan protocol.AgentChatEvent {
	ch := make(chan protocol.AgentChatEvent, 64)
	h.ephemeralMu.Lock()
	if h.ephemeralChats == nil {
		h.ephemeralChats = make(map[string]chan protocol.AgentChatEvent)
	}
	h.ephemeralChats[chatID] = ch
	h.ephemeralMu.Unlock()
	return ch
}

func (h *Hub) unregisterEphemeralChat(chatID string) {
	h.ephemeralMu.Lock()
	delete(h.ephemeralChats, chatID)
	h.ephemeralMu.Unlock()
}

func (h *Hub) dispatchEphemeralChatEvent(ev protocol.AgentChatEvent) bool {
	h.ephemeralMu.Lock()
	ch, ok := h.ephemeralChats[ev.ChatID]
	h.ephemeralMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- ev:
	default:
	}
	return true
}

// modelWords are the lower-case words of a model id or name ("gemini-2.5-flash-lite" ->
// gemini, 2, 5, flash, lite).
func modelWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// hasModelWords reports whether kw (words split by "-") appears as consecutive whole words
// in words: "mini" is in gpt-5-mini, not in gemini.
func hasModelWords(words []string, kw string) bool {
	want := strings.Split(kw, "-")
	for i := 0; i+len(want) <= len(words); i++ {
		if slices.Equal(words[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

// pickCheapestModelAndEffort selects the lightest/cheapest model and lowest reasoning effort
// reported by an agent account's capabilities.
func pickCheapestModelAndEffort(acct protocol.AgentAccount) (model, effort string) {
	cheapestKeywords := []string{
		"flash-lite", "nano", "haiku", "mini", "flash", "small", "fast", "lite",
	}
	var chosen *protocol.AgentModel
	for _, kw := range cheapestKeywords {
		for i := range acct.Models {
			m := &acct.Models[i]
			if hasModelWords(modelWords(m.ID), kw) || hasModelWords(modelWords(m.DisplayName), kw) {
				chosen = m
				break
			}
		}
		if chosen != nil {
			break
		}
	}
	if chosen == nil && acct.DefaultModel != "" {
		for i := range acct.Models {
			if acct.Models[i].ID == acct.DefaultModel {
				chosen = &acct.Models[i]
				break
			}
		}
	}
	if chosen == nil && len(acct.Models) > 0 {
		chosen = &acct.Models[0]
	}

	if chosen != nil {
		model = chosen.ID
		lowestEffortOrder := []string{"none", "off", "minimal", "low"}
		for _, want := range lowestEffortOrder {
			for _, ef := range chosen.Efforts {
				if strings.EqualFold(strings.TrimSpace(ef.ID), want) {
					effort = ef.ID
					break
				}
			}
			if effort != "" {
				break
			}
		}
		if effort == "" && len(chosen.Efforts) > 0 {
			effort = chosen.Efforts[0].ID
		}
		if effort == "" {
			effort = chosen.DefaultEffort
		}
	} else {
		model = acct.DefaultModel
	}
	return model, effort
}

// oneShotTarget is the agent a one-shot turn should run on: an agent CLI, and the machine
// and account preferred for it.
type oneShotTarget struct {
	Agent     string
	WorkerID  string
	AccountID string
}

// resolveOneShotTarget is the connected machine and usable account a one-shot turn for t
// runs on: the preferred account on the preferred machine, else another account of the
// same agent there, else the same agent on another connected machine. Disabled agents
// and accounts are never chosen; an exhausted account only when no other is left.
func (h *Hub) resolveOneShotTarget(ctx context.Context, t oneShotTarget) (string, protocol.AgentAccount, bool) {
	if t.Agent == "" {
		return "", protocol.AgentAccount{}, false
	}
	workers, err := h.store.ListWorkers(ctx)
	if err != nil {
		return "", protocol.AgentAccount{}, false
	}
	slices.SortStableFunc(workers, func(a, b store.Worker) int {
		return cmp.Compare(btoi(b.ID == t.WorkerID), btoi(a.ID == t.WorkerID))
	})
	idx, _ := h.loadProviderIndex(ctx)
	for _, allowExhausted := range []bool{false, true} {
		usable := func(a protocol.AgentAccount) bool {
			return a.Agent == t.Agent && a.ChatUsable() && !idx.AccountDisabled(a.ID) && !idx.AgentBlocked(a.Agent) &&
				(allowExhausted || !accountExhausted(a))
		}
		for _, w := range workers {
			if !h.IsWorkerConnected(w.ID) {
				continue
			}
			accts := filterAccounts(h.subscriptions.WorkerAccounts(ctx, w.ID), usable)
			if len(accts) == 0 {
				continue
			}
			if w.ID == t.WorkerID {
				if at := slices.IndexFunc(accts, func(a protocol.AgentAccount) bool { return a.ID == t.AccountID }); at >= 0 {
					return w.ID, accts[at], true
				}
			}
			if a, ok := bestAccountTiered(accts); ok {
				return w.ID, a, true
			}
		}
	}
	return "", protocol.AgentAccount{}, false
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// runEphemeralClassifierTurn runs a one-shot turn on the default Orchestrator agent.
func (h *Hub) runEphemeralClassifierTurn(ctx context.Context, systemPrompt, userPrompt string) (oneshot.Result, error) {
	workerID, acct, ok := h.defaultAgentTarget(ctx)
	if !ok || workerID == "" {
		return oneshot.Result{}, oneshot.ErrUnavailable
	}
	return h.runOneShotTurn(ctx, workerID, acct, systemPrompt, userPrompt)
}

// runOneShotTurn runs a single tool-free turn of acct on workerID with the account's
// cheapest model at its lowest effort (Syre's choice, never the user's), in an ephemeral
// chat that is never persisted and is discarded when the turn ends.
func (h *Hub) runOneShotTurn(ctx context.Context, workerID string, acct protocol.AgentAccount, systemPrompt, userPrompt string) (oneshot.Result, error) {
	wc := h.workerConnFor(workerID)
	if wc == nil {
		return oneshot.Result{}, oneshot.ErrUnavailable
	}
	model, effort := pickCheapestModelAndEffort(acct)
	res := oneshot.Result{Model: model, Effort: effort}
	chatID := "classify-" + ids.UUID()
	ch := h.registerEphemeralChat(chatID)
	defer func() {
		h.unregisterEphemeralChat(chatID)
		h.sendWorkerJSON(wc, protocol.MsgAgentChatClose, protocol.AgentChatClose{
			ChatID:  chatID,
			Discard: true,
		})
	}()

	open := protocol.AgentChatOpen{
		ChatID:    chatID,
		Agent:     acct.Agent,
		AccountID: acct.ID,
		Model:     model,
		Effort:    effort,
		// The prompt carries untrusted text (a repo's, an agent's message): the account's
		// least-privileged mode, never its default, so the turn cannot edit or run anything
		// on its say-so.
		ApprovalMode: question.ReadOnlyMode(acct),
		Cwd:          "~",
		SystemPrompt: systemPrompt,
	}
	if !h.sendWorkerJSON(wc, protocol.MsgAgentChatOpen, open) {
		return res, errors.New("failed to open classifier session on worker")
	}
	if !h.sendWorkerJSON(wc, protocol.MsgAgentChatPrompt, protocol.AgentChatPrompt{
		ChatID: chatID,
		Text:   userPrompt,
	}) {
		return res, errors.New("failed to send classifier prompt to worker")
	}

	var deltaBuf strings.Builder
	var fullMsg string
	for {
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case ev := <-ch:
			switch ev.Kind {
			case protocol.EventMessageDelta:
				if ev.ParentToolCallID == "" && ev.Text != "" {
					deltaBuf.WriteString(ev.Text)
				}
			case protocol.EventMessage:
				if ev.ParentToolCallID == "" && ev.Text != "" {
					fullMsg = ev.Text
				}
			case protocol.EventError:
				msg := "classifier agent error"
				if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
					msg = ev.Error.Message
				}
				return res, errors.New(msg)
			case protocol.EventTurnEnd:
				res.Raw = strings.TrimSpace(fullMsg)
				if res.Raw == "" {
					res.Raw = strings.TrimSpace(deltaBuf.String())
				}
				return res, nil
			case protocol.EventSessionReady, protocol.EventStatus, protocol.EventThoughtDelta,
				protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
				protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
				protocol.EventSubagent, protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle,
				protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
			}
		}
	}
}

func (s *Server) runDiscoveryClassifier(ctx context.Context, systemPrompt, userPrompt string) (string, string, string, error) {
	timeout := s.discoveryClassifierTimeout
	if timeout <= 0 {
		timeout = oneshot.DefaultTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if s.discoveryClassifier != nil {
		return s.discoveryClassifier(cctx, systemPrompt, userPrompt)
	}
	// Prefer the Orchestrator's configured agent CLI (cheapest model + lowest effort).
	res, err := s.hub.runEphemeralClassifierTurn(cctx, systemPrompt, userPrompt)
	if err == nil {
		return res.Raw, res.Model, res.Effort, nil
	}
	if !errors.Is(err, oneshot.ErrUnavailable) {
		// Agent was available but failed/timed out; try API-key fallback only if configured.
		if s.orch != nil {
			if apiRaw, apiModel, ok, apiErr := s.orch.CompleteOneShot(cctx, systemPrompt, userPrompt); ok && apiErr == nil {
				return apiRaw, apiModel, "low", nil
			}
		}
		return "", res.Model, res.Effort, err
	}
	// Fallback to the optional API-key orchestrator provider if configured.
	if s.orch != nil {
		if raw, model, ok, err := s.orch.CompleteOneShot(cctx, systemPrompt, userPrompt); ok {
			return raw, model, "low", err
		}
	}
	return "", "", "", oneshot.ErrUnavailable
}

// --- deterministic fallbacks -----------------------------------------------------------------

func buildDeterministicGroups(proposals []DiscoveredRepoProposal, existingByLower map[string]store.Project) []ClassifiedProjectGroup {
	byLower := map[string]int{}
	groups := make([]ClassifiedProjectGroup, 0, len(proposals))
	for _, p := range proposals {
		name := strings.TrimSpace(p.SuggestedName)
		if name == "" {
			name = gitutil.SuggestRepoName(p.RemoteURL, firstOrEmpty(p.Paths))
		}
		if name == "" {
			name = p.Key
		}
		lower := strings.ToLower(name)
		if idx, ok := byLower[lower]; ok {
			groups[idx].Repos = append(groups[idx].Repos, p)
			continue
		}
		g := ClassifiedProjectGroup{
			ProjectName: name,
			Repos:       []DiscoveredRepoProposal{p},
		}
		if ex, ok := existingByLower[lower]; ok {
			g.ProjectName = ex.Name
			g.ExistingProjectID = ex.ID
		}
		byLower[lower] = len(groups)
		groups = append(groups, g)
	}
	return groups
}

func firstOrEmpty(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	return ss[0]
}

// --- Mode 1: Onboarding / Organize classifier -----------------------------------------------

const classifyProjectsSystemPrompt = `You organize discovered git repositories into clean, human-readable Projects.
Return ONLY valid JSON with no markdown or prose outside the JSON object, matching this schema:
{
  "groups": [
    {
      "project_name": "Human Readable Project Name",
      "repo_keys": ["<exact key from input>"],
      "rationale": "Short 1-line explanation"
    }
  ]
}
Rules:
- Group repos that clearly belong to the same product/system (e.g. acme-api + acme-web -> "Acme").
- Keep unrelated repos as separate 1-repo projects with clean human-readable names.
- If a repo clearly belongs to an existing project from existing_projects, reuse that exact project name.
- Include every input repo key at most once. Do not invent repo keys.`

type llmClassifyOutput struct {
	Groups []struct {
		ProjectName string   `json:"project_name"`
		RepoKeys    []string `json:"repo_keys"`
		Rationale   string   `json:"rationale"`
	} `json:"groups"`
}

func (s *Server) handleClassifyProjectDiscovery(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body discoveryClassifyRequest
	if r.Body != nil && r.ContentLength != 0 {
		if !hubapi.DecodeJSON(w, r, &body) {
			return
		}
	}

	proposals := body.Proposals
	if len(proposals) == 0 {
		disc, err := s.collectProjectDiscovery(ctx)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		proposals = disc.Proposals
	}

	existingProjects, err := s.store.ListProjects(ctx)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	existingByLower := make(map[string]store.Project, len(existingProjects))
	var existingNames []string
	for _, p := range existingProjects {
		if p.IsDefault || p.ID == store.DefaultProjectID {
			continue
		}
		existingByLower[strings.ToLower(strings.TrimSpace(p.Name))] = p
		existingNames = append(existingNames, p.Name)
	}

	if len(proposals) == 0 {
		hubapi.WriteJSON(w, http.StatusOK, ProjectDiscoveryClassifyResponse{
			Mode:   "deterministic",
			Groups: []ClassifiedProjectGroup{},
		})
		return
	}

	type repoInput struct {
		Key           string `json:"key"`
		SuggestedName string `json:"suggested_name"`
		RemoteURL     string `json:"remote_url,omitempty"`
		Summary       string `json:"summary,omitempty"`
		Path          string `json:"path,omitempty"`
	}
	inRepos := make([]repoInput, 0, len(proposals))
	for _, p := range proposals {
		inRepos = append(inRepos, repoInput{
			Key:           p.Key,
			SuggestedName: p.SuggestedName,
			RemoteURL:     p.RemoteURL,
			Summary:       p.Summary,
			Path:          firstOrEmpty(p.Paths),
		})
	}
	payloadBytes, _ := json.Marshal(map[string]any{
		"existing_projects": existingNames,
		"repos":             inRepos,
	})

	raw, model, effort, err := s.runDiscoveryClassifier(ctx, classifyProjectsSystemPrompt, string(payloadBytes))
	if err != nil {
		hubapi.WriteJSON(w, http.StatusOK, ProjectDiscoveryClassifyResponse{
			Mode:           "deterministic",
			Model:          model,
			Effort:         effort,
			FallbackReason: err.Error(),
			Groups:         buildDeterministicGroups(proposals, existingByLower),
		})
		return
	}

	groups, parseErr := parseClassifiedGroups(raw, proposals, existingByLower)
	if parseErr != nil {
		hubapi.WriteJSON(w, http.StatusOK, ProjectDiscoveryClassifyResponse{
			Mode:           "deterministic",
			Model:          model,
			Effort:         effort,
			FallbackReason: parseErr.Error(),
			Groups:         buildDeterministicGroups(proposals, existingByLower),
		})
		return
	}

	hubapi.WriteJSON(w, http.StatusOK, ProjectDiscoveryClassifyResponse{
		Mode:   "ai",
		Model:  model,
		Effort: effort,
		Groups: groups,
	})
}

func parseClassifiedGroups(raw string, proposals []DiscoveredRepoProposal, existingByLower map[string]store.Project) ([]ClassifiedProjectGroup, error) {
	cleaned := oneshot.ExtractJSONObject(raw)
	if cleaned == "" {
		return nil, errors.New("classifier returned empty response")
	}
	var parsed llmClassifyOutput
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return nil, fmt.Errorf("invalid classifier JSON: %w", err)
	}
	if len(parsed.Groups) == 0 {
		return nil, errors.New("classifier returned no groups")
	}

	propByKey := make(map[string]DiscoveredRepoProposal, len(proposals))
	for _, p := range proposals {
		propByKey[p.Key] = p
	}

	assigned := make(map[string]bool, len(proposals))
	groupIdxByLower := map[string]int{}
	groups := make([]ClassifiedProjectGroup, 0, len(parsed.Groups))

	for _, g := range parsed.Groups {
		pName := strings.TrimSpace(g.ProjectName)
		if pName == "" {
			continue
		}
		var matched []DiscoveredRepoProposal
		for _, k := range g.RepoKeys {
			k = strings.TrimSpace(k)
			if assigned[k] {
				continue
			}
			if prop, ok := propByKey[k]; ok {
				assigned[k] = true
				matched = append(matched, prop)
			}
		}
		if len(matched) == 0 {
			continue
		}
		lower := strings.ToLower(pName)
		if idx, exists := groupIdxByLower[lower]; exists {
			groups[idx].Repos = append(groups[idx].Repos, matched...)
			if groups[idx].Rationale == "" && strings.TrimSpace(g.Rationale) != "" {
				groups[idx].Rationale = strings.TrimSpace(g.Rationale)
			}
			continue
		}
		cg := ClassifiedProjectGroup{
			ProjectName: pName,
			Rationale:   strings.TrimSpace(g.Rationale),
			Repos:       matched,
		}
		if ex, ok := existingByLower[lower]; ok {
			cg.ProjectName = ex.Name
			cg.ExistingProjectID = ex.ID
		}
		groupIdxByLower[lower] = len(groups)
		groups = append(groups, cg)
	}

	if len(groups) == 0 {
		return nil, errors.New("classifier matched no discovered repos")
	}

	// Preserve any input proposals that the classifier omitted as 1:1 deterministic entries.
	var missed []DiscoveredRepoProposal
	for _, p := range proposals {
		if !assigned[p.Key] {
			missed = append(missed, p)
		}
	}
	if len(missed) > 0 {
		groups = append(groups, buildDeterministicGroups(missed, existingByLower)...)
	}
	return groups, nil
}

// --- Mode 2: Shared-repo disambiguation -----------------------------------------------------

const disambiguateSharedRepoSystemPrompt = `You disambiguate which existing Project a coding session in a shared repository belongs to.
Return ONLY valid JSON with no markdown or prose outside the JSON object, matching this schema:
{
  "project_id": "<exact id from candidates, or empty string if genuinely ambiguous>",
  "confidence": "high" | "medium" | "low",
  "rationale": "Short 1-line explanation"
}`

type llmDisambiguateOutput struct {
	ProjectID  string `json:"project_id"`
	Confidence string `json:"confidence"`
	Rationale  string `json:"rationale"`
}

func (s *Server) handleDisambiguateSharedRepo(w http.ResponseWriter, r *http.Request) {
	var body SharedRepoDisambiguateRequest
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	resp, err := s.disambiguateSharedRepo(r.Context(), body)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) disambiguateSharedRepo(ctx context.Context, req SharedRepoDisambiguateRequest) (SharedRepoDisambiguateResponse, error) {
	candidateIDs, repoName, err := s.sharedRepoCandidateIDs(ctx, req)
	if err != nil {
		return SharedRepoDisambiguateResponse{}, err
	}
	candidates := s.sharedRepoCandidates(ctx, candidateIDs)
	if len(candidates) == 0 {
		return SharedRepoDisambiguateResponse{
			Mode:           "deterministic",
			FallbackReason: "no candidate projects found",
		}, nil
	}
	if len(candidates) == 1 {
		return SharedRepoDisambiguateResponse{
			Mode:        "deterministic",
			ProjectID:   candidates[0].ID,
			ProjectName: candidates[0].Name,
			Confidence:  "high",
			Rationale:   "only one project is linked to this repository",
		}, nil
	}

	payloadBytes, _ := json.Marshal(map[string]any{
		"shared_repo":   repoName,
		"branch":        strings.TrimSpace(req.Branch),
		"prompt":        strings.TrimSpace(req.Prompt),
		"touched_repos": req.TouchedRepos,
		"candidates":    candidates,
	})

	raw, model, effort, err := s.runDiscoveryClassifier(ctx, disambiguateSharedRepoSystemPrompt, string(payloadBytes))
	if err != nil {
		return SharedRepoDisambiguateResponse{ //nolint:nilerr // a classifier failure falls back to the deterministic answer, with the reason
			Mode:           "deterministic",
			Model:          model,
			Effort:         effort,
			FallbackReason: err.Error(),
		}, nil
	}
	return sharedRepoDecision(raw, model, effort, candidates), nil
}

// sharedRepoCandidate is a project the classifier may choose, with its repos' names.
type sharedRepoCandidate struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Repos []string `json:"repos,omitempty"`
}

// sharedRepoCandidateIDs resolves the candidate projects from repo_id or remote_url
// (the repo's projects, and the repo's name) and explicit candidate_project_ids.
func (s *Server) sharedRepoCandidateIDs(ctx context.Context, req SharedRepoDisambiguateRequest) ([]string, string, error) {
	var candidateIDs []string
	var repoName string
	if repoRef := strings.TrimSpace(req.RepoID); repoRef != "" {
		rid, err := s.store.ResolveID(ctx, ids.Repo, repoRef)
		if err != nil {
			return nil, "", err
		}
		repo, err := s.store.GetRepo(ctx, rid)
		if err != nil {
			return nil, "", err
		}
		repoName = repo.Name
		candidateIDs = append(candidateIDs, repo.ProjectIDs...)
	} else if remote := strings.TrimSpace(req.RemoteURL); remote != "" {
		repo, err := s.store.GetRepoByRemoteURL(ctx, remote)
		if err != nil {
			return nil, "", err
		}
		repoName = repo.Name
		candidateIDs = append(candidateIDs, repo.ProjectIDs...)
	}
	for _, ref := range req.CandidateProjectIDs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		pid, err := s.store.ResolveID(ctx, ids.Project, ref)
		if err != nil {
			return nil, "", err
		}
		if !slices.Contains(candidateIDs, pid) {
			candidateIDs = append(candidateIDs, pid)
		}
	}
	return candidateIDs, repoName, nil
}

// sharedRepoCandidates is the candidate projects that exist and are not the default
// project, each with its repos' names.
func (s *Server) sharedRepoCandidates(ctx context.Context, candidateIDs []string) []sharedRepoCandidate {
	var candidates []sharedRepoCandidate
	for _, pid := range candidateIDs {
		if pid == "" || pid == store.DefaultProjectID {
			continue
		}
		p, err := s.store.GetProject(ctx, pid)
		if err != nil || p.IsDefault {
			continue
		}
		var repoNames []string
		if linked, err := s.store.ListRepos(ctx, p.ID); err == nil {
			for _, lr := range linked {
				repoNames = append(repoNames, lr.Name)
			}
		}
		candidates = append(candidates, sharedRepoCandidate{ID: p.ID, Name: p.Name, Repos: repoNames})
	}
	return candidates
}

// sharedRepoDecision reads the classifier's answer: its chosen candidate, no choice
// (ambiguous), or the deterministic fallback when the answer is invalid or names an
// unknown project.
func sharedRepoDecision(raw, model, effort string, candidates []sharedRepoCandidate) SharedRepoDisambiguateResponse {
	cleaned := oneshot.ExtractJSONObject(raw)
	var parsed llmDisambiguateOutput
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return SharedRepoDisambiguateResponse{
			Mode:           "deterministic",
			Model:          model,
			Effort:         effort,
			FallbackReason: fmt.Sprintf("invalid classifier JSON: %v", err),
		}
	}
	pid := strings.TrimSpace(parsed.ProjectID)
	if pid == "" {
		return SharedRepoDisambiguateResponse{
			Mode:       "ai",
			Confidence: normalizeConfidence(parsed.Confidence),
			Rationale:  strings.TrimSpace(parsed.Rationale),
			Model:      model,
			Effort:     effort,
		}
	}
	i := slices.IndexFunc(candidates, func(c sharedRepoCandidate) bool { return c.ID == pid })
	if i < 0 {
		return SharedRepoDisambiguateResponse{
			Mode:           "deterministic",
			Model:          model,
			Effort:         effort,
			FallbackReason: "classifier selected an unknown project_id",
		}
	}
	chosen := candidates[i]
	return SharedRepoDisambiguateResponse{
		Mode:        "ai",
		ProjectID:   chosen.ID,
		ProjectName: chosen.Name,
		Confidence:  normalizeConfidence(parsed.Confidence),
		Rationale:   strings.TrimSpace(parsed.Rationale),
		Model:       model,
		Effort:      effort,
	}
}

func normalizeConfidence(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "high", "medium", "low":
		return strings.ToLower(strings.TrimSpace(c))
	default:
		return "medium"
	}
}
