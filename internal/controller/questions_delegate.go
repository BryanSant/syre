package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// "Let the orchestrator decide" (PRD §5.8b). A delegated question goes to the
// orchestrator chat, which must answer it with the answer_question tool: a choice and a
// rationale, recorded as a receipt. The decision is held for a short grace period in
// which the user can override it before the agent sees it; after that, an override
// reaches the agent as a correction note. Optional per-category rules delegate questions
// automatically (default off).

// Settings keys.
const (
	settingQuestionAutoDelegate            = "question_auto_delegate"               // comma-separated categories
	settingQuestionDelegateGrace           = "question_delegation_grace"            // seconds
	settingQuestionAutonomyLevel           = "question_autonomy_level"              // manual | auto_override | full_autopilot
	settingQuestionAnswerSource            = "question_answer_source"               // recommendation | orchestrator
	settingQuestionSafetyValve             = "question_safety_valve"                // comma-separated high-risk categories
	settingQuestionAutoPermTimeout         = "question_auto_permission_timeout"     // seconds: 0, 10, 30, 60, 90, 120, 300
	settingQuestionCategoryRoutes          = "question_category_routes"             // JSON map[category]route
	settingQuestionAutoAnswerHardToReverse = "question_auto_answer_hard_to_reverse" // "true" | "false"
)

// Decision route targets for tiered question routing (docs/design/autopilot-plan.md §3.2).
const (
	DecisionRouteLocalRecommendation = "local_recommendation" // use asking agent's recommendation (0 tokens); fallback to orchestrator
	DecisionRouteOrchestrator        = "orchestrator"         // delegate to orchestrator chat for review
	DecisionRouteHumanOnly           = "human_only"           // always halt for human review with no countdown
)

func validDecisionRoute(target string) bool {
	switch target {
	case DecisionRouteLocalRecommendation, DecisionRouteOrchestrator, DecisionRouteHumanOnly:
		return true
	default:
		return false
	}
}

// defaultCategoryRoutes maps standard question categories to their tiered routing targets.
var defaultCategoryRoutes = map[string]string{
	"implementation": DecisionRouteLocalRecommendation,
	"tooling":        DecisionRouteLocalRecommendation,
	"testing":        DecisionRouteLocalRecommendation,
	"routine":        DecisionRouteLocalRecommendation,
	"architecture":   DecisionRouteOrchestrator,
	"product":        DecisionRouteHumanOnly,
	"risk":           DecisionRouteHumanOnly,
	"policy":         DecisionRouteHumanOnly,
}

// Question answer sources for automatic decisions.
const (
	QuestionAnswerSourceRecommendation = "recommendation"  // use asking agent's recommendation (0 tokens, instant); fallback to orchestrator
	QuestionAnswerSourceOrchestrator   = "orchestrator"    // always delegate to orchestrator chat for review
	QuestionAnswerSourceAutoPermission = "auto_permission" // Auto-mode permission countdown auto-approval (allow_once)
)

// DefaultAutoPermissionTimeoutSeconds is the default countdown for Auto-mode permission prompts.
const DefaultAutoPermissionTimeoutSeconds = 90

// ValidAutoPermissionTimeouts are the allowed Auto-mode permission countdown presets (seconds):
// 0 (Off — waits forever), 10s, 30s, 60s, 90s (default), 120s (2m), 300s (5m).
var ValidAutoPermissionTimeouts = []int{0, 10, 30, 60, 90, 120, 300}

func validAutoPermissionTimeout(seconds int) bool {
	return slices.Contains(ValidAutoPermissionTimeouts, seconds)
}

// defaultSafetyValveCategories always halt and ask the user even in Level 1/Level 2.
var defaultSafetyValveCategories = []string{"risk", "policy"}

// defaultDelegationGrace is how long an auto-override or delegated decision waits for an override.
var defaultDelegationGrace = 10 * time.Minute

// QuestionSettings are the question preferences (GET/PUT /api/questions/settings).
type QuestionSettings struct {
	// AutonomyLevel is the fleet-wide default question autonomy level:
	// "manual" (Level 0, default), "auto_override" (Level 1), or "full_autopilot" (Level 2).
	AutonomyLevel string `json:"autonomy_level"`
	// AnswerSource controls how auto-answered questions choose an answer:
	// "recommendation" (default) or "orchestrator".
	AnswerSource string `json:"answer_source"`
	// SafetyValveCategories lists high-risk question categories (e.g. "risk", "policy")
	// that always halt for the user even in Level 1 or Level 2.
	SafetyValveCategories []string `json:"safety_valve_categories"`
	// CategoryRoutes maps normalized question categories to tiered decision targets:
	// "local_recommendation", "orchestrator", or "human_only".
	CategoryRoutes map[string]string `json:"category_routes"`
	// AutoAnswerHardToReverse allows autopilot to handle questions marked "hard_to_reverse".
	// Default false: hard_to_reverse questions always route to human_only with no countdown.
	AutoAnswerHardToReverse bool `json:"auto_answer_hard_to_reverse"`
	// AutoDelegate lists non-permission question categories the orchestrator decides without
	// asking (e.g. "routine"). Permission prompts are governed strictly by session permission mode.
	AutoDelegate []string `json:"auto_delegate"`
	// DelegationGraceSeconds is how long a delegated or Level 1 decision waits before
	// reaching the agent, so the user can override it.
	DelegationGraceSeconds int `json:"delegation_grace_seconds"`
	// AutoPermissionTimeoutSeconds controls how long permission prompts in Auto mode
	// count down before auto-approving with allow_once. 0 disables auto-approval (Off).
	// Valid presets: 0, 10, 30, 60, 90 (default), 120, 300.
	AutoPermissionTimeoutSeconds int `json:"auto_permission_timeout_seconds"`
}

func (h *Hub) questionSettings(ctx context.Context) QuestionSettings {
	out := QuestionSettings{
		AutonomyLevel:                store.QuestionAutonomyManual,
		AnswerSource:                 QuestionAnswerSourceRecommendation,
		SafetyValveCategories:        append([]string(nil), defaultSafetyValveCategories...),
		CategoryRoutes:               maps.Clone(defaultCategoryRoutes),
		AutoAnswerHardToReverse:      false,
		AutoDelegate:                 []string{},
		DelegationGraceSeconds:       int(defaultDelegationGrace / time.Second),
		AutoPermissionTimeoutSeconds: DefaultAutoPermissionTimeoutSeconds,
	}
	saved, _ := h.store.GetAllSettings(ctx)
	if lvl := store.NormalizeQuestionAutonomy(saved[settingQuestionAutonomyLevel]); lvl != "" && store.ValidQuestionAutonomy(lvl) {
		out.AutonomyLevel = lvl
	}
	if src := strings.ToLower(strings.TrimSpace(saved[settingQuestionAnswerSource])); src == QuestionAnswerSourceRecommendation || src == QuestionAnswerSourceOrchestrator {
		out.AnswerSource = src
	}
	if raw, ok := saved[settingQuestionSafetyValve]; ok {
		out.SafetyValveCategories = []string{}
		for _, c := range strings.Split(raw, ",") {
			if c = strings.ToLower(strings.TrimSpace(c)); c != "" && !slices.Contains(out.SafetyValveCategories, c) {
				out.SafetyValveCategories = append(out.SafetyValveCategories, c)
			}
		}
	}
	if raw, ok := saved[settingQuestionCategoryRoutes]; ok {
		var parsed map[string]string
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			out.CategoryRoutes = map[string]string{}
			for k, v := range parsed {
				cat := strings.ToLower(strings.TrimSpace(k))
				route := strings.ToLower(strings.TrimSpace(v))
				if cat != "" && validDecisionRoute(route) {
					out.CategoryRoutes[cat] = route
				}
			}
		}
	}
	if raw, ok := saved[settingQuestionAutoAnswerHardToReverse]; ok {
		out.AutoAnswerHardToReverse = strings.EqualFold(strings.TrimSpace(raw), "true")
	}
	for _, c := range strings.Split(saved[settingQuestionAutoDelegate], ",") {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" {
			out.AutoDelegate = append(out.AutoDelegate, c)
		}
	}
	if n, err := strconv.Atoi(saved[settingQuestionDelegateGrace]); err == nil && n >= 0 {
		out.DelegationGraceSeconds = n
	}
	if raw, ok := saved[settingQuestionAutoPermTimeout]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && validAutoPermissionTimeout(n) {
			out.AutoPermissionTimeoutSeconds = n
		}
	}
	return out
}

func (h *Hub) saveQuestionSettings(ctx context.Context, s QuestionSettings) (QuestionSettings, error) {
	cur := h.questionSettings(ctx)
	level := store.NormalizeQuestionAutonomy(s.AutonomyLevel)
	if level == "" {
		level = cur.AutonomyLevel
	} else if !store.ValidQuestionAutonomy(level) {
		return s, errors.New("autonomy_level must be manual, auto_override, or full_autopilot")
	}
	source := strings.ToLower(strings.TrimSpace(s.AnswerSource))
	if source == "" {
		source = cur.AnswerSource
	} else if source != QuestionAnswerSourceRecommendation && source != QuestionAnswerSourceOrchestrator {
		return s, errors.New("answer_source must be recommendation or orchestrator")
	}
	var safety []string
	if s.SafetyValveCategories != nil {
		for _, c := range s.SafetyValveCategories {
			if c = strings.ToLower(strings.TrimSpace(c)); c != "" && !slices.Contains(safety, c) {
				safety = append(safety, c)
			}
		}
	} else {
		safety = cur.SafetyValveCategories
	}
	var routes map[string]string
	if s.CategoryRoutes != nil {
		routes = make(map[string]string, len(s.CategoryRoutes))
		for k, v := range s.CategoryRoutes {
			cat := strings.ToLower(strings.TrimSpace(k))
			if cat == "" {
				return s, errors.New("category_routes keys must be non-empty category names")
			}
			route := strings.ToLower(strings.TrimSpace(v))
			if !validDecisionRoute(route) {
				return s, fmt.Errorf("category_routes[%q] must be local_recommendation, orchestrator, or human_only", cat)
			}
			routes[cat] = route
		}
	} else {
		routes = cur.CategoryRoutes
	}
	routesJSON, err := json.Marshal(routes, json.Deterministic(true))
	if err != nil {
		return s, err
	}
	var cats []string
	if s.AutoDelegate != nil {
		for _, c := range s.AutoDelegate {
			if c = strings.ToLower(strings.TrimSpace(c)); c != "" && !slices.Contains(cats, c) {
				cats = append(cats, c)
			}
		}
	} else {
		cats = cur.AutoDelegate
	}
	if s.DelegationGraceSeconds < 0 || s.DelegationGraceSeconds > 3600 {
		return s, errors.New("delegation_grace_seconds must be between 0 and 3600")
	}
	if !validAutoPermissionTimeout(s.AutoPermissionTimeoutSeconds) {
		return s, errors.New("auto_permission_timeout_seconds must be one of 0, 10, 30, 60, 90, 120, 300")
	}
	if err := h.store.SetSettings(ctx, map[string]string{
		settingQuestionAutonomyLevel:           level,
		settingQuestionAnswerSource:            source,
		settingQuestionSafetyValve:             strings.Join(safety, ","),
		settingQuestionCategoryRoutes:          string(routesJSON),
		settingQuestionAutoAnswerHardToReverse: strconv.FormatBool(s.AutoAnswerHardToReverse),
		settingQuestionAutoDelegate:            strings.Join(cats, ","),
		settingQuestionDelegateGrace:           strconv.Itoa(s.DelegationGraceSeconds),
		settingQuestionAutoPermTimeout:         strconv.Itoa(s.AutoPermissionTimeoutSeconds),
	}); err != nil {
		return s, err
	}
	return h.questionSettings(ctx), nil
}

// isSafetyValveCategory reports whether q's category is in the safety-valve list.
func isSafetyValveCategory(q store.Question, s QuestionSettings) bool {
	cat := strings.ToLower(strings.TrimSpace(q.Category))
	return cat != "" && slices.Contains(s.SafetyValveCategories, cat)
}

// decisionRouteForQuestion resolves the tiered decision routing target for q:
// "local_recommendation", "orchestrator", or "human_only".
//
// Priority order:
//  1. Permission prompts -> human_only (governed strictly by session permission mode).
//  2. hard_to_reverse questions -> human_only unless s.AutoAnswerHardToReverse is true.
//  3. Safety-valve categories (s.SafetyValveCategories) -> human_only.
//  4. Explicit category route in s.CategoryRoutes.
//  5. Fallback for unmapped/empty categories: s.AnswerSource.
func decisionRouteForQuestion(q store.Question, s QuestionSettings) string {
	if q.Kind == store.QuestionKindPermission {
		return DecisionRouteHumanOnly
	}
	if q.IsHardToReverse() && !s.AutoAnswerHardToReverse {
		return DecisionRouteHumanOnly
	}
	if isSafetyValveCategory(q, s) {
		return DecisionRouteHumanOnly
	}
	cat := strings.ToLower(strings.TrimSpace(q.Category))
	if cat != "" {
		if route, ok := s.CategoryRoutes[cat]; ok && validDecisionRoute(route) {
			return route
		}
	}
	if s.AnswerSource == QuestionAnswerSourceOrchestrator {
		return DecisionRouteOrchestrator
	}
	return DecisionRouteLocalRecommendation
}

// projectForQuestion resolves the project (and optional issue) associated with q.
func (h *Hub) projectForQuestion(ctx context.Context, q store.Question) (projectID string, issue *store.Issue) {
	var issueID string
	if q.TaskID != "" {
		if tk, err := h.store.GetTask(ctx, q.TaskID); err == nil {
			projectID = tk.ProjectID
			issueID = tk.IssueID
		}
	}
	if (projectID == "" || issueID == "") && q.ChatID != "" {
		if cs, err := h.store.GetChatSession(ctx, q.ChatID); err == nil {
			if issueID == "" {
				issueID = cs.IssueID
			}
			if projectID == "" && cs.TaskID != "" {
				if tk, err := h.store.GetTask(ctx, cs.TaskID); err == nil {
					projectID = tk.ProjectID
					if issueID == "" {
						issueID = tk.IssueID
					}
				}
			}
		}
	}
	if issueID != "" {
		if t, err := h.store.GetIssue(ctx, issueID); err == nil {
			issue = &t
			if projectID == "" {
				projectID = t.ProjectID
			}
		}
	}
	if projectID == "" {
		for _, r := range q.Refs {
			if r.Kind == "issue" && r.Ref != "" {
				id := resolveRef(ctx, h.store, ids.Issue, r.Ref)
				if t, err := h.store.GetIssue(ctx, id); err == nil {
					if issue == nil {
						issue = &t
					}
					projectID = t.ProjectID
					break
				}
			}
		}
	}
	return projectID, issue
}

// effectiveQuestionAutonomy resolves the effective autonomy level for non-permission questions:
// permission prompts always return manual (governed strictly by session permission mode);
// human_only routes (safety-valve categories, category_routes=human_only, or hard_to_reverse
// when !AutoAnswerHardToReverse) always halt (manual); otherwise per-issue -> per-project -> fleet default.
func (h *Hub) effectiveQuestionAutonomy(ctx context.Context, q store.Question) (string, QuestionSettings) {
	s := h.questionSettings(ctx)
	if q.Kind == store.QuestionKindPermission {
		return store.QuestionAutonomyManual, s
	}
	if decisionRouteForQuestion(q, s) == DecisionRouteHumanOnly {
		return store.QuestionAutonomyManual, s
	}
	projectID, issue := h.projectForQuestion(ctx, q)
	if issue != nil {
		if lvl := store.NormalizeQuestionAutonomy(issue.Autonomy.QuestionAutonomy); lvl != "" && store.ValidQuestionAutonomy(lvl) {
			return lvl, s
		}
	}
	if projectID != "" {
		if proj, err := h.store.GetProject(ctx, projectID); err == nil {
			if lvl := store.NormalizeQuestionAutonomy(proj.Autonomy.QuestionAutonomy); lvl != "" && store.ValidQuestionAutonomy(lvl) {
				return lvl, s
			}
		}
	}
	return s.AutonomyLevel, s
}

// autoDelegates reports whether a new non-permission question matches an auto-delegate rule.
func (h *Hub) autoDelegates(ctx context.Context, q store.Question) bool {
	if q.Kind == store.QuestionKindPermission || q.Category == "" {
		return false
	}
	s := h.questionSettings(ctx)
	if decisionRouteForQuestion(q, s) == DecisionRouteHumanOnly {
		return false
	}
	return slices.Contains(s.AutoDelegate, strings.ToLower(strings.TrimSpace(q.Category)))
}

// tryImmediateAutopilot checks if q should be auto-answered immediately with zero grace
// wait (Level 2 full_autopilot routed to local_recommendation with a recommendation present).
// When immediateTool is true (called inside askUserWait before registering a waiter), the
// answer is marked delivered via DeliveryTool so the caller returns it synchronously
// without ever showing the question in chat or Decisions.
func (h *Hub) tryImmediateAutopilot(ctx context.Context, q store.Question, immediateTool bool) (store.Question, bool) {
	if q.Kind == store.QuestionKindPermission {
		return q, false
	}
	level, s := h.effectiveQuestionAutonomy(ctx, q)
	if level != store.QuestionAutonomyFullAutopilot {
		return q, false
	}
	if decisionRouteForQuestion(q, s) != DecisionRouteLocalRecommendation {
		return q, false
	}
	return h.autoAnswerByRecommendation(ctx, q, level, 0, immediateTool)
}

// autoAnswerByRecommendation resolves q using the asking agent's own recommendation
// (0 extra LLM tokens, instant). In Level 2 or when grace == 0, it commits immediately;
// in Level 1 with grace > 0, it holds the decision for the grace window so the user can
// override it before commit.
func (h *Hub) autoAnswerByRecommendation(ctx context.Context, q store.Question, level string, grace time.Duration, immediateTool bool) (store.Question, bool) {
	ctx = context.WithoutCancel(ctx)
	rec := recommendedOption(q)
	if rec == nil {
		return q, false
	}
	rationale := firstNonEmpty(strings.TrimSpace(q.Rationale), "Auto-answered with the asking agent's recommended option.")
	cause := store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}
	now := time.Now().UTC()

	if level == store.QuestionAutonomyFullAutopilot || grace <= 0 {
		cpRef, cpSHA, cpWorkdir := h.captureDecisionCheckpoint(ctx, q)
		h.questions.mu.Lock()
		cur, err := h.store.GetQuestion(ctx, q.ID)
		if err != nil || cur.Status != store.QuestionOpen {
			h.questions.mu.Unlock()
			return q, false
		}
		ans := &store.QuestionAnswer{
			OptionID: rec.ID,
			Label:    rec.Label,
			By:       cause,
			At:       now,
		}
		delState := store.DelegationDecided
		if immediateTool {
			ans.Delivery = store.DeliveryTool
			ans.DeliveredAt = &now
			delState = store.DelegationDelivered
		}
		cur.Delegation = &store.QuestionDelegation{
			State:         delState,
			RequestedAt:   now,
			RequestedBy:   cause,
			Auto:          true,
			Source:        QuestionAnswerSourceRecommendation,
			AutonomyLevel: level,
			OptionID:      rec.ID,
			Label:         rec.Label,
			Rationale:     rationale,
			DecidedAt:     &now,
		}
		cur.Answer = ans
		cur.Status = store.QuestionAnswered
		cur.SnoozedUntil = nil
		cur.ClosedAt = &now
		if cpRef != "" {
			cur.CheckpointRef = cpRef
			cur.CheckpointSHA = cpSHA
			cur.CheckpointWorkdir = cpWorkdir
		}
		err = h.store.UpdateQuestion(ctx, cur)
		h.questions.mu.Unlock()
		if err != nil {
			return q, false
		}
		h.broadcastQuestion(ctx, cur)
		h.recordFleetEvent(ctx, store.FleetEvent{
			Kind: store.EventKindQuestion, Action: "answered", Cause: cause, WorkerID: cur.WorkerID, ChatID: cur.ChatID,
			Summary:  fmt.Sprintf("Autopilot answered question %s (%s) with recommendation %q", cur.SID, oneLine(cur.Prompt, 120), rec.Label),
			MetaJSON: auditMeta(map[string]any{"question_sid": cur.SID, "option_id": rec.ID, "source": QuestionAnswerSourceRecommendation, "autonomy_level": level}),
		})
		if !immediateTool {
			h.deliverAnswer(ctx, cur)
		}
		return h.questionByID(ctx, cur.ID), true
	}

	// Level 1 (auto_override) with grace window.
	deliverAt := now.Add(grace)
	h.questions.mu.Lock()
	cur, err := h.store.GetQuestion(ctx, q.ID)
	if err != nil || cur.Status != store.QuestionOpen {
		h.questions.mu.Unlock()
		return q, false
	}
	cur.Status = store.QuestionDelegated
	cur.Delegation = &store.QuestionDelegation{
		State:         store.DelegationDecided,
		RequestedAt:   now,
		RequestedBy:   cause,
		Auto:          true,
		Source:        QuestionAnswerSourceRecommendation,
		AutonomyLevel: level,
		OptionID:      rec.ID,
		Label:         rec.Label,
		Rationale:     rationale,
		DecidedAt:     &now,
		DeliverAt:     &deliverAt,
	}
	err = h.store.UpdateQuestion(ctx, cur)
	h.questions.mu.Unlock()
	if err != nil {
		return q, false
	}
	h.broadcastQuestion(ctx, cur)
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "decided", Cause: cause, WorkerID: cur.WorkerID, ChatID: cur.ChatID,
		Summary:  fmt.Sprintf("Autopilot chose recommendation %q for question %s (%s); committing in %s", rec.Label, cur.SID, oneLine(cur.Prompt, 100), grace.Round(time.Second)),
		MetaJSON: auditMeta(map[string]any{"question_sid": cur.SID, "option_id": rec.ID, "source": QuestionAnswerSourceRecommendation, "autonomy_level": level}),
	})
	h.scheduleDelegationDelivery(cur.ID, grace)
	return cur, true
}

// delegateQuestion hands a question to the orchestrator chat. It starts an orchestrator
// turn now if it is idle; otherwise the question waits for its current turn to end.
func (h *Hub) delegateQuestion(ctx context.Context, id string, auto bool) (store.Question, error) {
	return h.delegateQuestionWithLevel(ctx, id, auto, "")
}

func (h *Hub) delegateQuestionWithLevel(ctx context.Context, id string, auto bool, level string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	asked, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		return asked, err
	}
	if asked.Status != store.QuestionOpen {
		return asked, errQuestionClosed
	}
	orch, err := h.delegationTarget(ctx, asked.ChatID, !auto)
	if err != nil {
		return asked, err
	}
	cause := causeFrom(ctx)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	if q.Status != store.QuestionOpen {
		h.questions.mu.Unlock()
		return q, errQuestionClosed
	}
	q.Status = store.QuestionDelegated
	q.Delegation = &store.QuestionDelegation{
		State:         store.DelegationPending,
		RequestedAt:   time.Now().UTC(),
		RequestedBy:   cause,
		Auto:          auto,
		Source:        QuestionAnswerSourceOrchestrator,
		AutonomyLevel: level,
		ChatID:        orch.ID,
	}
	err = h.store.UpdateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		return q, err
	}
	h.broadcastQuestion(ctx, q)
	how := "delegated"
	if auto {
		how = "auto-delegated (category " + q.Category + ")"
	}
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "delegated", Cause: cause, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("%s %s question %s (%s) to the orchestrator", capitalize(describeActor(cause)), how, q.SID, oneLine(q.Prompt, 120)),
		MetaJSON: auditMeta(map[string]any{"question_sid": q.SID, "auto": auto, "autonomy_level": level}),
	})
	if chatIdle(orch.Status) {
		h.sendNextDelegation(ctx, orch)
	}
	return h.questionByID(ctx, q.ID), nil
}

// delegationTarget is the Orchestrator chat that decides a question asked in askerID: the
// current Orchestrator chat (orchestratorChat), but never the asking chat and never a
// detached one. When the current one asked the question itself, the most recently active
// other live Orchestrator chat decides it. With none, Syre starts an Orchestrator chat for
// it when start is set (a person delegated it, or the chat it was handed to closed), so
// such a delegation always has a chat that can take it; automatic routing (autopilot,
// auto-delegate rules) leaves the question with the person instead.
func (h *Hub) delegationTarget(ctx context.Context, askerID string, start bool) (store.ChatSession, error) {
	h.delegationTargetMu.Lock() // one new chat for concurrent delegations, not one each
	defer h.delegationTargetMu.Unlock()
	if cs, ok := h.orchestratorChat(ctx); ok && cs.ID != askerID {
		return cs, nil
	}
	for _, cs := range h.orchestratorChats(ctx) { // most recently active first
		if cs.ID != askerID && liveOrchestratorChat(cs) {
			return cs, nil
		}
	}
	if !start || h.startOrchestratorChat == nil {
		return store.ChatSession{}, errors.New("there is no orchestrator chat to decide; open the orchestrator first")
	}
	cs, err := h.startOrchestratorChat(ctx)
	if err != nil {
		return cs, fmt.Errorf("start an orchestrator chat to decide: %w", err)
	}
	return cs, nil
}

// redirectDelegations hands the questions delegated to chatID that it has not decided to
// the chat that decides them now (delegationTarget), and starts that chat's turn when it
// is idle. It runs when an Orchestrator chat stops being able to take them: detached by
// /clear or New chat, released, or deleted. One handed over mid-turn is sent again: the
// turn it was in is gone with the chat's engine.
func (h *Hub) redirectDelegations(ctx context.Context, chatID string) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		h.logger.Warn("listing delegated questions to redirect failed", "chat_id", chatID, "err", err)
		return
	}
	targets := map[string]store.ChatSession{}
	for _, q := range qs {
		if d := q.Delegation; d == nil || d.ChatID != chatID || d.State != store.DelegationPending {
			continue
		}
		orch, err := h.delegationTarget(ctx, q.ChatID, true)
		if err != nil {
			h.delegationFailed(ctx, q.ID, "The orchestrator chat it was handed to closed and no other could take it ("+err.Error()+"); the question is back in your queue.")
			continue
		}
		h.questions.mu.Lock()
		cur, err := h.store.GetQuestion(ctx, q.ID)
		if err != nil || cur.Status != store.QuestionDelegated || cur.Delegation == nil ||
			cur.Delegation.ChatID != chatID || cur.Delegation.State != store.DelegationPending {
			h.questions.mu.Unlock()
			continue
		}
		cur.Delegation.ChatID, cur.Delegation.SentAt = orch.ID, nil
		err = h.store.UpdateQuestion(ctx, cur)
		h.questions.mu.Unlock()
		if err != nil {
			h.logger.Warn("redirecting a delegated question failed", "question", cur.SID, "err", err)
			continue
		}
		h.broadcastQuestion(ctx, cur)
		targets[orch.ID] = orch
	}
	for _, orch := range targets {
		if chatIdle(orch.Status) {
			h.sendNextDelegation(ctx, orch)
		}
	}
}

// orchestratorIdle runs when an orchestrator chat's turn ended: a delegated question it
// was given but didn't decide goes back to the user; the next waiting one is handed over.
func (h *Hub) orchestratorIdle(ctx context.Context, orch store.ChatSession) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		return
	}
	for _, q := range qs {
		d := q.Delegation
		if d == nil || d.ChatID != orch.ID || d.State != store.DelegationPending || d.SentAt == nil {
			continue
		}
		h.delegationFailed(ctx, q.ID, "The orchestrator ended its turn without deciding; the question is back in your queue.")
	}
	h.sendNextDelegation(ctx, orch)
}

// sendNextDelegation starts an orchestrator turn for the oldest delegated question it
// hasn't been given yet.
func (h *Hub) sendNextDelegation(ctx context.Context, orch store.ChatSession) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		return
	}
	var next *store.Question
	for i := len(qs) - 1; i >= 0; i-- { // oldest first
		d := qs[i].Delegation
		if d != nil && d.ChatID == orch.ID && d.State == store.DelegationPending && d.SentAt == nil {
			next = &qs[i]
			break
		}
	}
	if next == nil {
		return
	}
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, next.ID)
	if err != nil || q.Delegation == nil || q.Delegation.SentAt != nil || q.Status != store.QuestionDelegated {
		h.questions.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	q.Delegation.SentAt = &now
	err = h.store.UpdateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		return
	}
	h.broadcastQuestion(ctx, q)
	dctx := withCause(ctx, store.Cause{Actor: store.ActorSystem, Source: "delegation", Confidence: store.ConfidenceCertain})
	if err := h.sendAgentChat(dctx, orch, chatSendRequest{SessionID: orch.ID, Content: h.delegationPrompt(ctx, q)}); err != nil {
		h.delegationFailed(ctx, q.ID, "Syre could not reach the orchestrator: "+err.Error())
	}
}

// delegationPrompt asks the orchestrator to decide a question.
func (h *Hub) delegationPrompt(ctx context.Context, q store.Question) string {
	var b strings.Builder
	b.WriteString(eventNotePrefix + " The user delegated a question to you (\"Let the orchestrator decide\"). Decide it on their behalf: call the answer_question tool of the syre MCP server with ")
	fmt.Fprintf(&b, "question %q, the option you choose (its label or number) or a text answer, and a rationale: one or two sentences the user sees as the receipt of your decision. ", q.SID)
	b.WriteString("Decide from what you know and the context below; you may check the fleet first. If you are uncertain or this requires human judgment, call escalate_to_human with the question and a reason instead of guessing. The user can override you.\n\n")
	b.WriteString(questionText(q))
	if cs, err := h.store.GetChatSession(ctx, q.ChatID); err == nil {
		fmt.Fprintf(&b, "\nAsked by %s in chat %s (%q) on %s.", agentLabel(cs), cs.SID, cs.Title, h.workerLabel(ctx, cs.WorkerID))
	}
	return b.String()
}

// delegationFailed hands a delegated question back to the user.
func (h *Hub) delegationFailed(ctx context.Context, id, why string) {
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil || q.Status != store.QuestionDelegated || q.Delegation == nil {
		h.questions.mu.Unlock()
		return
	}
	q.Status = store.QuestionOpen
	q.Delegation.State, q.Delegation.Note = store.DelegationFailed, why
	err = h.store.UpdateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err == nil {
		h.broadcastQuestion(ctx, q)
	}
}

// answerQuestionInput is the orchestrator's answer_question MCP tool input.
type answerQuestionInput struct {
	Question  string `json:"question" jsonschema:"sid (q…) or id"`
	Option    string `json:"option,omitempty"`
	Text      string `json:"text,omitempty" jsonschema:"Free-form answer, or a note with the option"`
	Rationale string `json:"rationale"`
}

// decideDelegated records the orchestrator's decision on a delegated question; it is
// delivered to the agent after the grace period unless the user overrides it.
func (h *Hub) decideDelegated(ctx context.Context, orchChatID string, in answerQuestionInput) (string, error) {
	ctx = context.WithoutCancel(ctx)
	id := resolveRef(ctx, h.store, ids.Question, strings.TrimSpace(in.Question))
	if strings.TrimSpace(in.Rationale) == "" {
		return "", errors.New("rationale is required: say in one or two sentences why you chose this (the user sees it as the receipt)")
	}
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return "", fmt.Errorf("unknown question %q", in.Question)
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.ChatID != orchChatID || q.Delegation.State != store.DelegationPending {
		h.questions.mu.Unlock()
		return "", fmt.Errorf("question %s is not waiting for your decision (status %s)", q.SID, q.Status)
	}
	d := q.Delegation
	opt := strings.TrimSpace(in.Option)
	if opt != "" {
		found := false
		for i, o := range q.Options {
			if strings.EqualFold(o.Label, opt) || opt == strconv.Itoa(i+1) || strings.EqualFold(opt, o.ID) {
				d.OptionID, d.Label, found = o.ID, o.Label, true
				break
			}
		}
		if !found {
			h.questions.mu.Unlock()
			return "", fmt.Errorf("option %q is not one of: %s", opt, strings.Join(optionLabels(q.Options), " | "))
		}
	}
	d.Text = strings.TrimSpace(in.Text)
	if d.OptionID == "" && (d.Text == "" || (!q.AllowText && len(q.Options) > 0)) {
		h.questions.mu.Unlock()
		return "", fmt.Errorf("choose one of the options: %s", strings.Join(optionLabels(q.Options), " | "))
	}
	now := time.Now().UTC()
	grace := time.Duration(h.questionSettings(ctx).DelegationGraceSeconds) * time.Second
	if d.AutonomyLevel == store.QuestionAutonomyFullAutopilot {
		grace = 0
	}
	deliverAt := now.Add(grace)
	d.State, d.Rationale, d.DecidedAt = store.DelegationDecided, strings.TrimSpace(in.Rationale), &now
	if grace > 0 {
		d.DeliverAt = &deliverAt
	} else {
		d.DeliverAt = nil
	}
	err = h.store.UpdateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		return "", err
	}
	h.broadcastQuestion(ctx, q)
	cause := causeFrom(ctx)
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "decided", Cause: cause, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("The orchestrator decided question %s (%s): %q because %s", q.SID, oneLine(q.Prompt, 100), firstNonEmpty(d.Label, d.Text), oneLine(d.Rationale, 200)),
		MetaJSON: auditMeta(map[string]any{"question_sid": q.SID, "option_id": d.OptionID}),
	})
	if grace <= 0 {
		h.deliverDelegation(ctx, q.ID)
		return fmt.Sprintf("Recorded and committed immediately: %q for %s.", firstNonEmpty(d.Label, d.Text), q.SID), nil
	}
	h.scheduleDelegationDelivery(q.ID, grace)
	return fmt.Sprintf("Recorded: %q for %s. The user sees your rationale and can override it; it reaches the asking agent in %s otherwise.", firstNonEmpty(d.Label, d.Text), q.SID, grace.Round(time.Second)), nil
}

// escalateQuestionInput is the orchestrator's escalate_to_human MCP tool input.
type escalateQuestionInput struct {
	Question string `json:"question" jsonschema:"sid (q…) or id"`
	Reason   string `json:"reason" jsonschema:"Why the user must decide it (they see it)"`
}

// escalateDelegated transitions a delegated question back to QuestionOpen so the human
// can decide it instead of the orchestrator guessing.
func (h *Hub) escalateDelegated(ctx context.Context, orchChatID string, in escalateQuestionInput) (string, error) {
	ctx = context.WithoutCancel(ctx)
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return "", errors.New("reason is required: explain why this question needs the human")
	}
	rawID := strings.TrimSpace(in.Question)
	if rawID == "" {
		return "", errors.New("question is required")
	}
	id := resolveRef(ctx, h.store, ids.Question, rawID)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return "", fmt.Errorf("unknown question %q", in.Question)
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.ChatID != orchChatID ||
		(q.Delegation.State != store.DelegationPending && q.Delegation.State != store.DelegationDecided) {
		h.questions.mu.Unlock()
		return "", fmt.Errorf("question %s is not waiting for your decision (status %s)", q.SID, q.Status)
	}
	wasSilent := q.Delegation.AutonomyLevel == store.QuestionAutonomyFullAutopilot
	h.stopDelegationTimer(q.ID)
	q.Status = store.QuestionOpen
	q.Delegation.State = store.DelegationEscalated
	q.Delegation.EscalationReason = reason
	q.Delegation.Note = reason
	q.Delegation.DeliverAt = nil
	q.Delegation.HeldAt = nil
	q.Delegation.HeldRemainingMS = 0
	err = h.store.UpdateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		return "", err
	}
	if wasSilent && q.Source == store.QuestionSourceAskUser {
		h.showQuestionInChat(ctx, q)
	}
	h.broadcastQuestion(ctx, q)
	cause := causeFrom(ctx)
	if cause.Actor == "" || cause.Actor == store.ActorUnknown {
		cause = store.Cause{Actor: store.ActorOrchestrator, Source: "escalation", ActorID: orchChatID, Confidence: store.ConfidenceCertain}
	}
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "escalated", Cause: cause, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("The orchestrator escalated question %s (%s) to the user: %s", q.SID, oneLine(q.Prompt, 100), oneLine(reason, 200)),
		MetaJSON: auditMeta(map[string]any{"question_sid": q.SID, "reason": reason}),
	})
	return fmt.Sprintf("Escalated %s to the user: %s. The question is now open in Decisions for human review.", q.SID, reason), nil
}

// scheduleDelegationDelivery delivers a decided delegation after d.
func (h *Hub) scheduleDelegationDelivery(id string, d time.Duration) {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	if h.questions.closed {
		return
	}
	h.questions.init()
	if t := h.questions.timers[id]; t != nil {
		t.Stop()
	}
	h.questions.timers[id] = time.AfterFunc(d, func() {
		h.goBackground(func(ctx context.Context) { h.deliverDelegation(ctx, id) })
	})
}

// stopDelegationTimer cancels a pending delegation delivery. Caller holds h.questions.mu.
func (h *Hub) stopDelegationTimer(id string) {
	if t := h.questions.timers[id]; t != nil {
		t.Stop()
		delete(h.questions.timers, id)
	}
}

// stopAllDelegationTimers stops every pending delegation timer and prevents new ones
// from being armed once the hub begins shutting down.
func (h *Hub) stopAllDelegationTimers() {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	h.questions.closed = true
	for id, t := range h.questions.timers {
		if t != nil {
			t.Stop()
		}
		delete(h.questions.timers, id)
	}
}

// delegationDue reports whether q is a decided delegation its countdown may answer: not
// overridden, escalated or held.
func delegationDue(q store.Question) bool {
	return q.Status == store.QuestionDelegated && q.Delegation != nil && q.Delegation.State == store.DelegationDecided && q.Delegation.HeldAt == nil
}

// deliverDelegation turns a decided delegation into the answer, unless overridden or held
// (also while its checkpoint was being captured, with the lock dropped).
func (h *Hub) deliverDelegation(ctx context.Context, id string) {
	h.questions.mu.Lock()
	delete(h.questions.timers, id)
	q, err := h.store.GetQuestion(ctx, id)
	h.questions.mu.Unlock()
	if err != nil || !delegationDue(q) {
		return
	}
	if cpRef, cpSHA, cpWorkdir := h.captureDecisionCheckpoint(ctx, q); cpRef != "" {
		h.questions.mu.Lock()
		if cur, gErr := h.store.GetQuestion(ctx, id); gErr == nil && delegationDue(cur) {
			cur.CheckpointRef = cpRef
			cur.CheckpointSHA = cpSHA
			cur.CheckpointWorkdir = cpWorkdir
			_ = h.store.UpdateQuestion(ctx, cur)
		}
		h.questions.mu.Unlock()
	}
	d := q.Delegation
	cause := store.Cause{Actor: store.ActorOrchestrator, Source: "delegation", ActorID: d.ChatID, Confidence: store.ConfidenceCertain}
	switch d.Source {
	case QuestionAnswerSourceRecommendation:
		cause = store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}
	case QuestionAnswerSourceAutoPermission:
		cause = store.Cause{Actor: store.ActorSystem, Source: QuestionAnswerSourceAutoPermission, Confidence: store.ConfidenceCertain}
	}
	actx := withCause(ctx, cause)
	// Still due, and still the same decision (not re-decided meanwhile).
	still := func(cur store.Question) bool {
		return delegationDue(cur) && cur.Delegation.OptionID == d.OptionID && cur.Delegation.Text == d.Text
	}
	if _, err := h.answerQuestionIf(actx, id, questionAnswerInput{OptionID: d.OptionID, Text: d.Text}, still); err != nil && !errors.Is(err, errQuestionClosed) {
		h.logger.Warn("delivering a delegated answer failed", "question", q.SID, "err", err)
	}
}

// resumeDelegations re-arms decided (non-held) delegations after a hub restart.
func (h *Hub) resumeDelegations(ctx context.Context) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Delegation != nil && q.Delegation.State == store.DelegationDecided && q.Delegation.DeliverAt != nil && q.Delegation.HeldAt == nil {
			h.scheduleDelegationDelivery(q.ID, max(0, time.Until(*q.Delegation.DeliverAt)))
		}
	}
}

// autoPermissionOption selects the safest allow option for Auto-mode permission countdowns:
// prefers allow_once (never allow_always when allow_once exists), falling back to the first
// allow* kind or allow-matching label.
func autoPermissionOption(opts []store.QuestionOption) *store.QuestionOption {
	for i := range opts {
		if opts[i].Kind == protocol.OptionAllowOnce {
			return &opts[i]
		}
	}
	for i := range opts {
		if strings.EqualFold(strings.TrimSpace(opts[i].ID), "allow_once") {
			return &opts[i]
		}
	}
	var allowAlwaysFallback *store.QuestionOption
	for i := range opts {
		if opts[i].Kind == protocol.OptionAllowAlways {
			allowAlwaysFallback = &opts[i]
			break
		}
	}
	if allowAlwaysFallback != nil {
		return allowAlwaysFallback
	}
	for i := range opts {
		low := strings.ToLower(strings.TrimSpace(opts[i].Label))
		if low == "" {
			continue
		}
		isAllow := strings.HasPrefix(low, "allow") || low == "yes" || low == "approve" || strings.HasPrefix(low, "approve ")
		if !isAllow {
			continue
		}
		if strings.Contains(low, "always") {
			if allowAlwaysFallback == nil {
				allowAlwaysFallback = &opts[i]
			}
			continue
		}
		return &opts[i]
	}
	return allowAlwaysFallback
}

// autoPermissionDelay returns the active countdown duration for Auto-mode permissions,
// or 0 when disabled (Off).
func (h *Hub) autoPermissionDelay(ctx context.Context) (time.Duration, int) {
	s := h.questionSettings(ctx)
	if s.AutoPermissionTimeoutSeconds <= 0 {
		return 0, 0
	}
	h.questions.mu.Lock()
	override := h.questions.autoPermTimeoutOverride
	h.questions.mu.Unlock()
	if override > 0 {
		return override, s.AutoPermissionTimeoutSeconds
	}
	return time.Duration(s.AutoPermissionTimeoutSeconds) * time.Second, s.AutoPermissionTimeoutSeconds
}

// tryAutoPermissionCountdown schedules hub-side auto-approval for a permission prompt
// in Auto mode when not a HardStop and the configured timeout is enabled (> 0).
// Applies strictly to QuestionKindPermission.
func (h *Hub) tryAutoPermissionCountdown(ctx context.Context, q store.Question) bool {
	if q.Kind != store.QuestionKindPermission || q.Status != store.QuestionOpen || q.HardStop {
		return false
	}
	cs, err := h.store.GetChatSession(ctx, q.ChatID)
	if err != nil {
		return false
	}
	if protocol.NormalizeApprovalMode(cs.ApprovalMode) != protocol.ApprovalModeAuto {
		return false
	}
	delay, timeoutSec := h.autoPermissionDelay(ctx)
	if delay <= 0 {
		return false
	}
	opt := autoPermissionOption(q.Options)
	if opt == nil {
		return false
	}
	now := time.Now().UTC()
	deliverAt := now.Add(delay)
	cause := store.Cause{Actor: store.ActorSystem, Source: QuestionAnswerSourceAutoPermission, Confidence: store.ConfidenceCertain}
	rationale := fmt.Sprintf("Auto mode will approve once in %s unless denied or held.", delay.Round(time.Second))
	if delay < time.Second {
		rationale = "Auto mode will approve once shortly unless denied or held."
	}

	h.questions.mu.Lock()
	cur, err := h.store.GetQuestion(ctx, q.ID)
	if err != nil || cur.Status != store.QuestionOpen || cur.HardStop {
		h.questions.mu.Unlock()
		return false
	}
	cur.Status = store.QuestionDelegated
	cur.Delegation = &store.QuestionDelegation{
		State:       store.DelegationDecided,
		RequestedAt: now,
		RequestedBy: cause,
		Auto:        true,
		Source:      QuestionAnswerSourceAutoPermission,
		OptionID:    opt.ID,
		Label:       opt.Label,
		Rationale:   rationale,
		DecidedAt:   &now,
		DeliverAt:   &deliverAt,
	}
	err = h.store.UpdateQuestion(ctx, cur)
	h.questions.mu.Unlock()
	if err != nil {
		return false
	}
	h.broadcastQuestion(ctx, cur)
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "decided", Cause: cause, WorkerID: cur.WorkerID, ChatID: cur.ChatID,
		Summary:  fmt.Sprintf("Auto mode scheduled %q for permission %s (%s) in %s", opt.Label, cur.SID, oneLine(cur.Prompt, 100), delay.Round(time.Second)),
		MetaJSON: auditMeta(map[string]any{"question_sid": cur.SID, "option_id": opt.ID, "source": QuestionAnswerSourceAutoPermission, "timeout_seconds": timeoutSec}),
	})
	h.scheduleDelegationDelivery(cur.ID, delay)
	return true
}

// holdQuestion pauses a question's active hub-side delivery countdown timer and freezes
// its remaining duration across all connected clients.
func (h *Hub) holdQuestion(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	if !q.Pending() {
		h.questions.mu.Unlock()
		return q, errQuestionClosed
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.State != store.DelegationDecided || q.Delegation.DeliverAt == nil {
		h.questions.mu.Unlock()
		return q, errors.New("question does not have an active countdown to hold")
	}
	if q.Delegation.HeldAt != nil {
		h.questions.mu.Unlock()
		return q, nil
	}
	now := time.Now().UTC()
	rem := max(time.Duration(0), q.Delegation.DeliverAt.Sub(now))
	q.Delegation.HeldAt = &now
	q.Delegation.HeldRemainingMS = rem.Milliseconds()
	h.stopDelegationTimer(q.ID)
	err = h.store.UpdateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		return q, err
	}
	h.broadcastQuestion(ctx, q)
	return q, nil
}

// resumeQuestion unpauses a held question's countdown timer, recomputing DeliverAt from
// the frozen remaining duration and broadcasting the update to all connected clients.
func (h *Hub) resumeQuestion(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	if !q.Pending() {
		h.questions.mu.Unlock()
		return q, errQuestionClosed
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.State != store.DelegationDecided {
		h.questions.mu.Unlock()
		return q, errors.New("question does not have a held countdown to resume")
	}
	if q.Delegation.HeldAt == nil {
		h.questions.mu.Unlock()
		return q, nil
	}
	now := time.Now().UTC()
	rem := time.Duration(max(int64(0), q.Delegation.HeldRemainingMS)) * time.Millisecond
	deliverAt := now.Add(rem)
	q.Delegation.HeldAt = nil
	q.Delegation.HeldRemainingMS = 0
	q.Delegation.DeliverAt = &deliverAt
	err = h.store.UpdateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		return q, err
	}
	h.broadcastQuestion(ctx, q)
	h.scheduleDelegationDelivery(q.ID, rem)
	return q, nil
}

// acceptDelegation immediately commits a proposed (DelegationDecided) answer for a
// delegated question, cancelling any active grace timer (or held countdown), recording
// the accepting user as the actor, broadcasting the answered question, and delivering
// the answer immediately.
func (h *Hub) acceptDelegation(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	cause := causeFrom(ctx)
	if cause.Actor == "" || cause.Actor == store.ActorUnknown {
		cause = store.Cause{Actor: store.ActorUser, Source: store.SourceUI, Confidence: store.ConfidenceCertain}
	}
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	if !q.Pending() {
		h.questions.mu.Unlock()
		return q, errQuestionClosed
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.State != store.DelegationDecided {
		h.questions.mu.Unlock()
		return q, errors.New("question does not have a proposed decision to accept")
	}
	d := q.Delegation
	optID := d.OptionID
	label := d.Label
	text := strings.TrimSpace(d.Text)
	if optID != "" && label == "" {
		for _, o := range q.Options {
			if o.ID == optID {
				label = o.Label
				break
			}
		}
	}
	if optID == "" && text == "" {
		h.questions.mu.Unlock()
		return q, errors.New("proposed decision has no answer to commit")
	}
	h.stopDelegationTimer(q.ID)
	now := time.Now().UTC()
	d.State = store.DelegationDelivered
	d.DeliverAt = nil
	d.HeldAt = nil
	d.HeldRemainingMS = 0
	a := &store.QuestionAnswer{
		OptionID: optID,
		Label:    label,
		Text:     text,
		By:       cause,
		At:       now,
	}
	q.Answer = a
	q.Status = store.QuestionAnswered
	q.SnoozedUntil = nil
	q.ClosedAt = &now
	if err := h.store.UpdateQuestion(ctx, q); err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	h.questions.mu.Unlock()
	h.broadcastQuestion(ctx, q)
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "accepted", Cause: cause, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("%s accepted proposed answer for question %s (%s): %s", capitalize(describeActor(cause)), q.SID, oneLine(q.Prompt, 120), answerChoiceText(a)),
		MetaJSON: auditMeta(map[string]any{"question_sid": q.SID, "option_id": a.OptionID, "source": d.Source}),
	})
	h.deliverAnswer(ctx, q)
	return h.questionByID(ctx, q.ID), nil
}
