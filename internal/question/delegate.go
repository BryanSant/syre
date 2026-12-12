package question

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

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// "Let the orchestrator decide" (PRD §5.8b). A delegated question goes to the
// orchestrator chat, which must answer it with the answer_question tool: a choice and a
// rationale, recorded as a receipt. The decision is held for a short grace period in
// which the user can override it before the agent sees it; after that, an override
// reaches the agent as a correction note. Optional per-category rules delegate questions
// automatically (default off).

// Settings keys.
const (
	settingQuestionAutoDelegate         = "question_auto_delegate"           // comma-separated categories
	settingQuestionDelegateGrace        = "question_delegation_grace"        // seconds
	settingQuestionAutonomyLevel        = "question_autonomy_level"          // manual | auto_override | full_autopilot
	settingQuestionAnswerSource         = "question_answer_source"           // recommendation | orchestrator
	settingQuestionAutoPermTimeout      = "question_auto_permission_timeout" // seconds: 0, 10, 30, 60, 90, 120, 300
	settingQuestionCategoryRoutes       = "question_category_routes"         // JSON map[category]route
	settingQuestionNotReversibleTimeout = "question_not_reversible_timeout"  // unlimited | 1h | 30m | 15m | 10m | 5m | 1m
	settingQuestionAutopilotLoopCap     = "question_autopilot_loop_cap"      // 1-50
	settingQuestionProseClassifier      = "question_prose_classifier"        // asking_agent | named_agent | off
	settingQuestionProseClassifierAgent = "question_prose_classifier_agent"  // the agent of named_agent
)

// Decision route targets for tiered question routing (docs/design/autopilot-plan.md §3.2).
const (
	DecisionRouteLocalRecommendation = "local_recommendation" // use asking agent's recommendation (0 tokens); fallback to orchestrator
	DecisionRouteOrchestrator        = "orchestrator"         // delegate to orchestrator chat for review
	DecisionRouteHumanOnly           = "human_only"           // a hard gate: always waits for the user; no countdown and no timeout ever answers it
)

func ValidDecisionRoute(target string) bool {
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
	AnswerSourceRecommendation = "recommendation"  // use asking agent's recommendation (0 tokens, instant); fallback to orchestrator
	AnswerSourceOrchestrator   = "orchestrator"    // always delegate to orchestrator chat for review
	AnswerSourceAutoPermission = "auto_permission" // Auto-mode permission countdown auto-approval (allow_once)
)

// DefaultAutoPermissionTimeoutSeconds is the default countdown for Auto-mode permission prompts.
const DefaultAutoPermissionTimeoutSeconds = 90

// ValidAutoPermissionTimeouts are the allowed Auto-mode permission countdown presets (seconds):
// 0 (Off — waits forever), 10s, 30s, 60s, 90s (default), 120s (2m), 300s (5m).
var ValidAutoPermissionTimeouts = []int{0, 10, 30, 60, 90, 120, 300}

func ValidAutoPermissionTimeout(seconds int) bool {
	return slices.Contains(ValidAutoPermissionTimeouts, seconds)
}

// defaultDelegationGrace is how long an auto-override or delegated decision waits for an override.
var defaultDelegationGrace = 10 * time.Minute

// Settings are the question preferences (GET/PUT /api/questions/settings).
type Settings struct {
	// AutonomyLevel is the fleet-wide default question autonomy level:
	// "manual" (Level 0, default), "auto_override" (Level 1), or "full_autopilot" (Level 2).
	AutonomyLevel string `json:"autonomy_level"`
	// AnswerSource controls how auto-answered questions choose an answer:
	// "recommendation" (default) or "orchestrator".
	AnswerSource string `json:"answer_source"`
	// CategoryRoutes maps normalized question categories to tiered decision targets:
	// "local_recommendation", "orchestrator", or "human_only". human_only is the hard gate
	// of a category (defaults: product, risk, policy): nothing ever answers it for the user.
	CategoryRoutes map[string]string `json:"category_routes"`
	// NotReversibleTimeout is how long a not-reversible question (an ask_user question
	// marked hard_to_reverse, a prose question of elevated stakes) waits for the user
	// under an auto level before autopilot handles it as a routine one. Default
	// unlimited: it waits for the user forever.
	NotReversibleTimeout NotReversibleTimeout `json:"not_reversible_timeout"`
	// AutopilotLoopCap is how many questions in a row autopilot answers in one session
	// with no message or answer from the user in between; the next one stops for the
	// user. 1 to 50, default 5.
	AutopilotLoopCap int `json:"autopilot_loop_cap"`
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
	// ProseClassifier is which agent reads the closing tails the prose-question detector
	// is unsure of: the agent that asked (default), one named agent, or none. Syre picks
	// that agent's cheapest model at its lowest effort.
	ProseClassifier ProseClassifierMode `json:"prose_classifier"`
	// ProseClassifierAgent is the agent of ProseClassifierNamedAgent ("claude", "codex",
	// …): one the fleet has a chat account for. Empty in the other modes.
	ProseClassifierAgent string `json:"prose_classifier_agent"`
}

// classifierAgents are the agents that can classify: those the fleet has an account
// for that takes chats, sorted.
func (s *Service) classifierAgents(ctx context.Context) []string {
	var out []string
	for _, a := range s.accounts.Fleet(ctx) {
		if a.ChatSupported && a.Agent != "" && !slices.Contains(out, a.Agent) {
			out = append(out, a.Agent)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) Settings(ctx context.Context) Settings {
	out := Settings{
		AutonomyLevel:                store.QuestionAutonomyManual,
		AnswerSource:                 AnswerSourceRecommendation,
		CategoryRoutes:               maps.Clone(defaultCategoryRoutes),
		NotReversibleTimeout:         NotReversibleUnlimited,
		AutopilotLoopCap:             DefaultAutopilotLoopCap,
		AutoDelegate:                 []string{},
		DelegationGraceSeconds:       int(defaultDelegationGrace / time.Second),
		AutoPermissionTimeoutSeconds: DefaultAutoPermissionTimeoutSeconds,
		ProseClassifier:              ProseClassifierAskingAgent,
	}
	saved, _ := s.store.GetAllSettings(ctx)
	switch mode := ProseClassifierMode(saved[settingQuestionProseClassifier]); mode {
	case ProseClassifierAskingAgent, ProseClassifierOff:
		out.ProseClassifier = mode
	case ProseClassifierNamedAgent:
		if agent := saved[settingQuestionProseClassifierAgent]; agent != "" {
			out.ProseClassifier, out.ProseClassifierAgent = mode, agent
		}
	}
	if lvl := store.NormalizeQuestionAutonomy(saved[settingQuestionAutonomyLevel]); lvl != "" && store.ValidQuestionAutonomy(lvl) {
		out.AutonomyLevel = lvl
	}
	if src := strings.ToLower(strings.TrimSpace(saved[settingQuestionAnswerSource])); src == AnswerSourceRecommendation || src == AnswerSourceOrchestrator {
		out.AnswerSource = src
	}
	if raw, ok := saved[settingQuestionCategoryRoutes]; ok {
		var parsed map[string]string
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			out.CategoryRoutes = map[string]string{}
			for k, v := range parsed {
				cat := strings.ToLower(strings.TrimSpace(k))
				route := strings.ToLower(strings.TrimSpace(v))
				if cat != "" && ValidDecisionRoute(route) {
					out.CategoryRoutes[cat] = route
				}
			}
		}
	}
	if t := NotReversibleTimeout(saved[settingQuestionNotReversibleTimeout]); t.Valid() {
		out.NotReversibleTimeout = t
	}
	if n, err := strconv.Atoi(saved[settingQuestionAutopilotLoopCap]); err == nil && ValidAutopilotLoopCap(n) {
		out.AutopilotLoopCap = n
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
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && ValidAutoPermissionTimeout(n) {
			out.AutoPermissionTimeoutSeconds = n
		}
	}
	return out
}

func (s *Service) SaveSettings(ctx context.Context, in Settings) (Settings, error) {
	cur := s.Settings(ctx)
	level := store.NormalizeQuestionAutonomy(in.AutonomyLevel)
	if level == "" {
		level = cur.AutonomyLevel
	} else if !store.ValidQuestionAutonomy(level) {
		return in, errors.New("autonomy_level must be manual, auto_override, or full_autopilot")
	}
	source := strings.ToLower(strings.TrimSpace(in.AnswerSource))
	if source == "" {
		source = cur.AnswerSource
	} else if source != AnswerSourceRecommendation && source != AnswerSourceOrchestrator {
		return in, errors.New("answer_source must be recommendation or orchestrator")
	}
	var routes map[string]string
	if in.CategoryRoutes != nil {
		routes = make(map[string]string, len(in.CategoryRoutes))
		for k, v := range in.CategoryRoutes {
			cat := strings.ToLower(strings.TrimSpace(k))
			if cat == "" {
				return in, errors.New("category_routes keys must be non-empty category names")
			}
			route := strings.ToLower(strings.TrimSpace(v))
			if !ValidDecisionRoute(route) {
				return in, fmt.Errorf("category_routes[%q] must be local_recommendation, orchestrator, or human_only", cat)
			}
			routes[cat] = route
		}
	} else {
		routes = cur.CategoryRoutes
	}
	routesJSON, err := json.Marshal(routes, json.Deterministic(true))
	if err != nil {
		return in, err
	}
	var cats []string
	if in.AutoDelegate != nil {
		for _, c := range in.AutoDelegate {
			if c = strings.ToLower(strings.TrimSpace(c)); c != "" && !slices.Contains(cats, c) {
				cats = append(cats, c)
			}
		}
	} else {
		cats = cur.AutoDelegate
	}
	if in.DelegationGraceSeconds < 0 || in.DelegationGraceSeconds > 3600 {
		return in, errors.New("delegation_grace_seconds must be between 0 and 3600")
	}
	if !ValidAutoPermissionTimeout(in.AutoPermissionTimeoutSeconds) {
		return in, errors.New("auto_permission_timeout_seconds must be one of 0, 10, 30, 60, 90, 120, 300")
	}
	timeout := in.NotReversibleTimeout
	if timeout == "" {
		timeout = cur.NotReversibleTimeout
	} else if !timeout.Valid() {
		return in, errors.New("not_reversible_timeout must be one of unlimited, 1h, 30m, 15m, 10m, 5m, 1m")
	}
	loopCap := in.AutopilotLoopCap
	if loopCap == 0 {
		loopCap = cur.AutopilotLoopCap
	} else if !ValidAutopilotLoopCap(loopCap) {
		return in, fmt.Errorf("autopilot_loop_cap must be between %d and %d", MinAutopilotLoopCap, MaxAutopilotLoopCap)
	}
	classifier, classifierAgent := in.ProseClassifier, ""
	switch classifier {
	case "":
		classifier, classifierAgent = cur.ProseClassifier, cur.ProseClassifierAgent
	case ProseClassifierAskingAgent, ProseClassifierOff:
		if strings.TrimSpace(in.ProseClassifierAgent) != "" {
			return in, errors.New("prose_classifier_agent goes with prose_classifier named_agent only")
		}
	case ProseClassifierNamedAgent:
		classifierAgent = strings.ToLower(strings.TrimSpace(in.ProseClassifierAgent))
		if agents := s.classifierAgents(ctx); !slices.Contains(agents, classifierAgent) {
			return in, fmt.Errorf("prose_classifier_agent %q is not an agent the fleet has a chat account for (have: %s)", classifierAgent, strings.Join(agents, ", "))
		}
	default:
		return in, errors.New("prose_classifier must be asking_agent, named_agent, or off")
	}
	if err := s.store.SetSettings(ctx, map[string]string{
		settingQuestionProseClassifier:      string(classifier),
		settingQuestionProseClassifierAgent: classifierAgent,
		settingQuestionAutonomyLevel:        level,
		settingQuestionAnswerSource:         source,
		settingQuestionCategoryRoutes:       string(routesJSON),
		settingQuestionNotReversibleTimeout: string(timeout),
		settingQuestionAutopilotLoopCap:     strconv.Itoa(loopCap),
		settingQuestionAutoDelegate:         strings.Join(cats, ","),
		settingQuestionDelegateGrace:        strconv.Itoa(in.DelegationGraceSeconds),
		settingQuestionAutoPermTimeout:      strconv.Itoa(in.AutoPermissionTimeoutSeconds),
	}); err != nil {
		return in, err
	}
	out := s.Settings(ctx)
	// The waits of not-reversible questions follow the timeout from when they were asked.
	s.rearmNotReversibleWaits(ctx)
	return out, nil
}

// decisionRouteForQuestion resolves the tiered decision routing target for q:
// "local_recommendation", "orchestrator", or "human_only".
//
// Priority order:
//  1. Permission prompts -> human_only (governed strictly by session permission mode).
//  2. Explicit category route in s.CategoryRoutes (human_only is a category's hard gate).
//  3. Fallback for unmapped/empty categories: s.AnswerSource.
//
// Whether an answer can be taken back is not a route: a not-reversible question
// (notReversible) keeps its route and waits for the user first (runAutopilot).
func decisionRouteForQuestion(q store.Question, s Settings) string {
	if q.Kind == store.QuestionKindPermission {
		return DecisionRouteHumanOnly
	}
	cat := strings.ToLower(strings.TrimSpace(q.Category))
	if cat != "" {
		if route, ok := s.CategoryRoutes[cat]; ok && ValidDecisionRoute(route) {
			return route
		}
	}
	if s.AnswerSource == AnswerSourceOrchestrator {
		return DecisionRouteOrchestrator
	}
	return DecisionRouteLocalRecommendation
}

// projectForQuestion resolves the project (and optional issue) associated with q.
func (s *Service) projectForQuestion(ctx context.Context, q store.Question) (projectID string, issue *store.Issue) {
	var issueID string
	if q.TaskID != "" {
		if tk, err := s.store.GetTask(ctx, q.TaskID); err == nil {
			projectID = tk.ProjectID
			issueID = tk.IssueID
		}
	}
	if (projectID == "" || issueID == "") && q.ChatID != "" {
		if cs, err := s.store.GetChatSession(ctx, q.ChatID); err == nil {
			if issueID == "" {
				issueID = cs.IssueID
			}
			if projectID == "" && cs.TaskID != "" {
				if tk, err := s.store.GetTask(ctx, cs.TaskID); err == nil {
					projectID = tk.ProjectID
					if issueID == "" {
						issueID = tk.IssueID
					}
				}
			}
		}
	}
	if issueID != "" {
		if t, err := s.store.GetIssue(ctx, issueID); err == nil {
			issue = &t
			if projectID == "" {
				projectID = t.ProjectID
			}
		}
	}
	if projectID == "" {
		for _, r := range q.Refs {
			if r.Kind == "issue" && r.Ref != "" {
				id := ids.Resolve(ctx, s.store, ids.Issue, r.Ref)
				if t, err := s.store.GetIssue(ctx, id); err == nil {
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

// EffectiveAutonomy resolves the effective autonomy level for non-permission questions:
// permission prompts always return manual (governed strictly by session permission mode);
// a human_only route (category_routes) always halts (manual); otherwise per-issue ->
// per-project -> fleet default. A not-reversible question keeps its level: under an auto
// one it waits for the user first (runAutopilot).
func (s *Service) EffectiveAutonomy(ctx context.Context, q store.Question) (string, Settings) {
	set := s.Settings(ctx)
	if q.Kind == store.QuestionKindPermission {
		return store.QuestionAutonomyManual, set
	}
	if decisionRouteForQuestion(q, set) == DecisionRouteHumanOnly {
		return store.QuestionAutonomyManual, set
	}
	projectID, issue := s.projectForQuestion(ctx, q)
	if issue != nil {
		if lvl := store.NormalizeQuestionAutonomy(issue.Autonomy.QuestionAutonomy); lvl != "" && store.ValidQuestionAutonomy(lvl) {
			return lvl, set
		}
	}
	if projectID != "" {
		if proj, err := s.store.GetProject(ctx, projectID); err == nil {
			if lvl := store.NormalizeQuestionAutonomy(proj.Autonomy.QuestionAutonomy); lvl != "" && store.ValidQuestionAutonomy(lvl) {
				return lvl, set
			}
		}
	}
	return set.AutonomyLevel, set
}

// AutoDelegates reports whether a new non-permission question matches an auto-delegate
// rule. A not-reversible one never does: such a rule knows no wait for the user.
func (s *Service) AutoDelegates(ctx context.Context, q store.Question) bool {
	if q.Kind == store.QuestionKindPermission || q.Category == "" {
		return false
	}
	set := s.Settings(ctx)
	if decisionRouteForQuestion(q, set) == DecisionRouteHumanOnly || notReversible(q) {
		return false
	}
	return slices.Contains(set.AutoDelegate, strings.ToLower(strings.TrimSpace(q.Category)))
}

// TryImmediateAutopilot checks if q should be auto-answered immediately with zero grace
// wait (Level 2 full_autopilot routed to local_recommendation with a recommendation
// autopilot may use, and no brake: not a not-reversible question, loop cap not reached).
// When immediateTool is true (called inside AskUserWait before registering a waiter), the
// answer is marked delivered via DeliveryTool so the caller returns it synchronously
// without ever showing the question in chat or Decisions.
func (s *Service) TryImmediateAutopilot(ctx context.Context, q store.Question, immediateTool bool) (store.Question, bool) {
	if q.Kind == store.QuestionKindPermission {
		return q, false
	}
	level, set := s.EffectiveAutonomy(ctx, q)
	if level != store.QuestionAutonomyFullAutopilot {
		return q, false
	}
	if decisionRouteForQuestion(q, set) != DecisionRouteLocalRecommendation || !autopilotMayRecommend(q) {
		return q, false
	}
	if _, braked := s.autopilotBrake(ctx, q, set); braked {
		return q, false
	}
	return s.AutoAnswerByRecommendation(ctx, q, level, 0, immediateTool, recommendationRule(q, false))
}

// AutoAnswerByRecommendation resolves q using the asking agent's own recommendation
// (0 extra LLM tokens, instant). In Level 2 or when grace == 0, it commits immediately;
// in Level 1 with grace > 0, it holds the decision for the grace window so the user can
// override it before commit. rule names the autopilot rule that fired, kept on the
// receipt and in the audit.
func (s *Service) AutoAnswerByRecommendation(ctx context.Context, q store.Question, level string, grace time.Duration, immediateTool bool, rule store.AutopilotRule) (store.Question, bool) {
	ctx = context.WithoutCancel(ctx)
	rec := recommendedOption(q)
	// An observed session's question is never autopilot's, by any road.
	if rec == nil || isObservedQuestion(q) {
		return q, false
	}
	rationale := textutil.FirstNonBlank(strings.TrimSpace(q.Rationale), "Auto-answered with the asking agent's recommended option.")
	causedBy := store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}
	now := time.Now().UTC()

	if level == store.QuestionAutonomyFullAutopilot || grace <= 0 {
		cpRef, cpSHA, cpWorkdir := s.captureDecisionCheckpoint(ctx, q)
		s.mu.Lock()
		cur, err := s.store.GetQuestion(ctx, q.ID)
		if err != nil || cur.Status != store.QuestionOpen {
			s.mu.Unlock()
			return q, false
		}
		ans := &store.QuestionAnswer{
			OptionID: rec.ID,
			Label:    rec.Label,
			By:       causedBy,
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
			RequestedBy:   causedBy,
			Auto:          true,
			Source:        AnswerSourceRecommendation,
			AutonomyLevel: level,
			Rule:          rule,
			OptionID:      rec.ID,
			Label:         rec.Label,
			Rationale:     rationale,
			DecidedAt:     &now,
		}
		s.stopDelegationTimer(cur.ID)
		cur.Answer = ans
		cur.Status = store.QuestionAnswered
		cur.SnoozedUntil = nil
		cur.ClosedAt = &now
		if cpRef != "" {
			cur.CheckpointRef = cpRef
			cur.CheckpointSHA = cpSHA
			cur.CheckpointWorkdir = cpWorkdir
		}
		err = s.store.UpdateQuestion(ctx, cur)
		s.mu.Unlock()
		if err != nil {
			return q, false
		}
		s.broadcastQuestion(ctx, cur)
		s.timeline.Record(ctx, store.FleetEvent{
			Kind: store.EventKindQuestion, Action: "answered", Cause: causedBy, WorkerID: cur.WorkerID, ChatID: cur.ChatID,
			Summary:  fmt.Sprintf("Autopilot answered question %s (%s) with recommendation %q", cur.SID, textutil.Clip(cur.Prompt, 120), rec.Label),
			MetaJSON: audit.Meta(map[string]any{"question_sid": cur.SID, "option_id": rec.ID, "source": AnswerSourceRecommendation, "autonomy_level": level, "rule": rule}),
		})
		if !immediateTool {
			s.DeliverAnswer(ctx, cur)
		}
		return s.questionByID(ctx, cur.ID), true
	}

	// Level 1 (auto_override) with grace window.
	deliverAt := now.Add(grace)
	s.mu.Lock()
	cur, err := s.store.GetQuestion(ctx, q.ID)
	if err != nil || cur.Status != store.QuestionOpen {
		s.mu.Unlock()
		return q, false
	}
	cur.Status = store.QuestionDelegated
	cur.Delegation = &store.QuestionDelegation{
		State:         store.DelegationDecided,
		RequestedAt:   now,
		RequestedBy:   causedBy,
		Auto:          true,
		Source:        AnswerSourceRecommendation,
		AutonomyLevel: level,
		Rule:          rule,
		OptionID:      rec.ID,
		Label:         rec.Label,
		Rationale:     rationale,
		DecidedAt:     &now,
		DeliverAt:     &deliverAt,
	}
	err = s.store.UpdateQuestion(ctx, cur)
	s.mu.Unlock()
	if err != nil {
		return q, false
	}
	s.broadcastQuestion(ctx, cur)
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "decided", Cause: causedBy, WorkerID: cur.WorkerID, ChatID: cur.ChatID,
		Summary:  fmt.Sprintf("Autopilot chose recommendation %q for question %s (%s); committing in %s", rec.Label, cur.SID, textutil.Clip(cur.Prompt, 100), grace.Round(time.Second)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": cur.SID, "option_id": rec.ID, "source": AnswerSourceRecommendation, "autonomy_level": level, "rule": rule}),
	})
	s.scheduleDelegationDelivery(cur.ID, grace)
	return cur, true
}

// Delegate hands a question to the orchestrator chat. It starts an orchestrator
// turn now if it is idle; otherwise the question waits for its current turn to end.
func (s *Service) Delegate(ctx context.Context, id string, auto bool) (store.Question, error) {
	return s.DelegateWithLevel(ctx, id, auto, "", "")
}

// DelegateWithLevel is Delegate for a rule that hands the question over by itself: level
// is the autonomy level it runs under and rule the autopilot rule that fired ("" for an
// auto-delegate rule and for a person's delegation).
func (s *Service) DelegateWithLevel(ctx context.Context, id string, auto bool, level string, rule store.AutopilotRule) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	asked, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		return asked, err
	}
	if asked.Status != store.QuestionOpen {
		return asked, ErrClosed
	}
	if isObservedQuestion(asked) {
		return asked, ErrObservedNeedsAdopt
	}
	orch, err := s.delegationTarget(ctx, asked.ChatID, !auto)
	if err != nil {
		return asked, err
	}
	causedBy := cause.From(ctx)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	if q.Status != store.QuestionOpen {
		s.mu.Unlock()
		return q, ErrClosed
	}
	q.Status = store.QuestionDelegated
	q.Delegation = &store.QuestionDelegation{
		State:         store.DelegationPending,
		RequestedAt:   time.Now().UTC(),
		RequestedBy:   causedBy,
		Auto:          auto,
		Source:        AnswerSourceOrchestrator,
		AutonomyLevel: level,
		Rule:          rule,
		ChatID:        orch.ID,
	}
	// A wait for the user it replaces (a waiting question handed over) ends here.
	s.stopDelegationTimer(q.ID)
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return q, err
	}
	s.broadcastQuestion(ctx, q)
	how := "delegated"
	if auto {
		how = "auto-delegated (category " + q.Category + ")"
	}
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "delegated", Cause: causedBy, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("%s %s question %s (%s) to the orchestrator", textutil.Capitalize(cause.DescribeActor(causedBy)), how, q.SID, textutil.Clip(q.Prompt, 120)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": q.SID, "auto": auto, "autonomy_level": level, "rule": rule}),
	})
	if orch.Status.Idle() {
		s.sendNextDelegation(ctx, orch)
	}
	return s.questionByID(ctx, q.ID), nil
}

// delegationTarget is the Orchestrator chat that decides a question asked in askerID: the
// current Orchestrator chat (Orchestrators.Current), but never the asking chat and never a
// detached one. When the current one asked the question itself, the most recently active
// other live Orchestrator chat decides it. With none, Syre starts an Orchestrator chat for
// it when start is set (a person delegated it, or the chat it was handed to closed), so
// such a delegation always has a chat that can take it; automatic routing (autopilot,
// auto-delegate rules) leaves the question with the person instead.
func (s *Service) delegationTarget(ctx context.Context, askerID string, start bool) (store.ChatSession, error) {
	s.delegationTargetMu.Lock() // one new chat for concurrent delegations, not one each
	defer s.delegationTargetMu.Unlock()
	if cs, ok := s.orchestrators.Current(ctx); ok && cs.ID != askerID {
		return cs, nil
	}
	for _, cs := range s.orchestrators.All(ctx) { // most recently active first
		if cs.ID != askerID && LiveOrchestratorChat(cs) {
			return cs, nil
		}
	}
	noChat := errors.New("there is no orchestrator chat to decide; open the orchestrator first")
	if !start {
		return store.ChatSession{}, noChat
	}
	cs, err := s.orchestrators.Start(ctx)
	if errors.Is(err, ErrNoOrchestratorStarter) {
		return store.ChatSession{}, noChat
	}
	if err != nil {
		return cs, fmt.Errorf("start an orchestrator chat to decide: %w", err)
	}
	return cs, nil
}

// RedirectDelegations hands the questions delegated to chatID that it has not decided to
// the chat that decides them now (delegationTarget), and starts that chat's turn when it
// is idle. It runs when an Orchestrator chat stops being able to take them: detached by
// /clear or New chat, released, or deleted. One handed over mid-turn is sent again: the
// turn it was in is gone with the chat's engine.
func (s *Service) RedirectDelegations(ctx context.Context, chatID string) {
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		s.logger.Warn("listing delegated questions to redirect failed", "chat_id", chatID, "err", err)
		return
	}
	targets := map[string]store.ChatSession{}
	for _, q := range qs {
		if d := q.Delegation; d == nil || d.ChatID != chatID || d.State != store.DelegationPending {
			continue
		}
		orch, err := s.delegationTarget(ctx, q.ChatID, true)
		if err != nil {
			s.delegationFailed(ctx, q.ID, "The orchestrator chat it was handed to closed and no other could take it ("+err.Error()+"); the question is back in your queue.")
			continue
		}
		s.mu.Lock()
		cur, err := s.store.GetQuestion(ctx, q.ID)
		if err != nil || cur.Status != store.QuestionDelegated || cur.Delegation == nil ||
			cur.Delegation.ChatID != chatID || cur.Delegation.State != store.DelegationPending {
			s.mu.Unlock()
			continue
		}
		cur.Delegation.ChatID, cur.Delegation.SentAt = orch.ID, nil
		err = s.store.UpdateQuestion(ctx, cur)
		s.mu.Unlock()
		if err != nil {
			s.logger.Warn("redirecting a delegated question failed", "question", cur.SID, "err", err)
			continue
		}
		s.broadcastQuestion(ctx, cur)
		targets[orch.ID] = orch
	}
	for _, orch := range targets {
		if orch.Status.Idle() {
			s.sendNextDelegation(ctx, orch)
		}
	}
}

// OrchestratorIdle runs when an orchestrator chat's turn ended: a delegated question it
// was given but didn't decide goes back to the user; the next waiting one is handed over.
func (s *Service) OrchestratorIdle(ctx context.Context, orch store.ChatSession) {
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		return
	}
	for _, q := range qs {
		d := q.Delegation
		if d == nil || d.ChatID != orch.ID || d.State != store.DelegationPending || d.SentAt == nil {
			continue
		}
		s.delegationFailed(ctx, q.ID, "The orchestrator ended its turn without deciding; the question is back in your queue.")
	}
	s.sendNextDelegation(ctx, orch)
}

// sendNextDelegation starts an orchestrator turn for the oldest delegated question it
// hasn't been given yet.
func (s *Service) sendNextDelegation(ctx context.Context, orch store.ChatSession) {
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionDelegated}, Limit: 200})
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
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, next.ID)
	if err != nil || q.Delegation == nil || q.Delegation.SentAt != nil || q.Status != store.QuestionDelegated {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	q.Delegation.SentAt = &now
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return
	}
	s.broadcastQuestion(ctx, q)
	dctx := cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "delegation", Confidence: store.ConfidenceCertain})
	if err := s.chats.Send(dctx, orch, hubchat.SendRequest{SessionID: orch.ID, Content: s.delegationPrompt(ctx, q)}); err != nil {
		s.delegationFailed(ctx, q.ID, "Syre could not reach the orchestrator: "+err.Error())
	}
}

// delegationPrompt asks the orchestrator to decide a question.
func (s *Service) delegationPrompt(ctx context.Context, q store.Question) string {
	var b strings.Builder
	b.WriteString(hubchat.NotePrefix + " The user delegated a question to you (\"Let the orchestrator decide\"). Decide it on their behalf: call the answer_question tool of the syre MCP server with ")
	fmt.Fprintf(&b, "question %q, the option you choose (its label or number) or a text answer, and a rationale: one or two sentences the user sees as the receipt of your decision. ", q.SID)
	b.WriteString("Decide from what you know and the context below; you may check the fleet first. If you are uncertain or this requires human judgment, call escalate_to_human with the question and a reason instead of guessing. The user can override you.\n\n")
	b.WriteString(questionText(q))
	if cs, err := s.store.GetChatSession(ctx, q.ChatID); err == nil {
		fmt.Fprintf(&b, "\nAsked by %s in chat %s (%q) on %s.", agentLabel(cs), cs.SID, cs.Title, s.links.Label(ctx, cs.WorkerID))
	}
	return b.String()
}

// delegationFailed hands a delegated question back to the user.
func (s *Service) delegationFailed(ctx context.Context, id, why string) {
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || q.Status != store.QuestionDelegated || q.Delegation == nil {
		s.mu.Unlock()
		return
	}
	q.Status = store.QuestionOpen
	q.Delegation.State, q.Delegation.Note = store.DelegationFailed, why
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err == nil {
		s.broadcastQuestion(ctx, q)
	}
}

// DecideInput is the orchestrator's answer_question MCP tool input.
type DecideInput struct {
	Question  string `json:"question" jsonschema:"sid (q…) or id"`
	Option    string `json:"option,omitempty"`
	Text      string `json:"text,omitempty" jsonschema:"Free-form answer, or a note with the option"`
	Rationale string `json:"rationale"`
}

// DecideDelegated records the orchestrator's decision on a delegated question; it is
// delivered to the agent after the grace period unless the user overrides it.
func (s *Service) DecideDelegated(ctx context.Context, orchChatID string, in DecideInput) (string, error) {
	ctx = context.WithoutCancel(ctx)
	id := ids.Resolve(ctx, s.store, ids.Question, strings.TrimSpace(in.Question))
	if strings.TrimSpace(in.Rationale) == "" {
		return "", errors.New("rationale is required: say in one or two sentences why you chose this (the user sees it as the receipt)")
	}
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return "", fmt.Errorf("unknown question %q", in.Question)
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.ChatID != orchChatID || q.Delegation.State != store.DelegationPending {
		s.mu.Unlock()
		return "", fmt.Errorf("question %s is not waiting for your decision (status %s)", q.SID, q.Status)
	}
	d := q.Delegation
	if opt := strings.TrimSpace(in.Option); opt != "" {
		o := findOption(q, opt)
		if o == nil {
			s.mu.Unlock()
			return "", fmt.Errorf("option %q is not one of: %s", opt, strings.Join(optionLabels(q.Options), " | "))
		}
		d.OptionID, d.Label = o.ID, o.Label
	}
	if d.OptionID == proseOptionYouDecide && q.Source == store.QuestionSourceProse {
		// "You decide" hands an open question back to the agent: only the user says that.
		d.OptionID, d.Label = "", ""
		s.mu.Unlock()
		return "", errors.New("\"You decide\" is the user's to say: answer the question in text, or call escalate_to_human")
	}
	d.Text = strings.TrimSpace(in.Text)
	if d.OptionID == "" && (d.Text == "" || (!q.AllowText && len(q.Options) > 0)) {
		s.mu.Unlock()
		return "", fmt.Errorf("choose one of the options: %s", strings.Join(optionLabels(q.Options), " | "))
	}
	now := time.Now().UTC()
	grace := time.Duration(s.Settings(ctx).DelegationGraceSeconds) * time.Second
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
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	s.broadcastQuestion(ctx, q)
	causedBy := cause.From(ctx)
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "decided", Cause: causedBy, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("The orchestrator decided question %s (%s): %q because %s", q.SID, textutil.Clip(q.Prompt, 100), textutil.FirstNonBlank(d.Label, d.Text), textutil.Clip(d.Rationale, 200)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": q.SID, "option_id": d.OptionID, "rule": d.Rule}),
	})
	if grace <= 0 {
		s.DeliverDelegation(ctx, q.ID)
		return fmt.Sprintf("Recorded and committed immediately: %q for %s.", textutil.FirstNonBlank(d.Label, d.Text), q.SID), nil
	}
	s.scheduleDelegationDelivery(q.ID, grace)
	return fmt.Sprintf("Recorded: %q for %s. The user sees your rationale and can override it; it reaches the asking agent in %s otherwise.", textutil.FirstNonBlank(d.Label, d.Text), q.SID, grace.Round(time.Second)), nil
}

// escalateQuestionInput is the orchestrator's escalate_to_human MCP tool input.
type escalateQuestionInput struct {
	Question string `json:"question" jsonschema:"sid (q…) or id"`
	Reason   string `json:"reason" jsonschema:"Why the user must decide it (they see it)"`
}

// escalateDelegated transitions a delegated question back to QuestionOpen so the human
// can decide it instead of the orchestrator guessing.
func (s *Service) escalateDelegated(ctx context.Context, orchChatID string, in escalateQuestionInput) (string, error) {
	ctx = context.WithoutCancel(ctx)
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return "", errors.New("reason is required: explain why this question needs the human")
	}
	rawID := strings.TrimSpace(in.Question)
	if rawID == "" {
		return "", errors.New("question is required")
	}
	id := ids.Resolve(ctx, s.store, ids.Question, rawID)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return "", fmt.Errorf("unknown question %q", in.Question)
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.ChatID != orchChatID ||
		(q.Delegation.State != store.DelegationPending && q.Delegation.State != store.DelegationDecided) {
		s.mu.Unlock()
		return "", fmt.Errorf("question %s is not waiting for your decision (status %s)", q.SID, q.Status)
	}
	wasSilent := q.Delegation.AutonomyLevel == store.QuestionAutonomyFullAutopilot
	s.stopDelegationTimer(q.ID)
	q.Status = store.QuestionOpen
	q.Delegation.State = store.DelegationEscalated
	q.Delegation.EscalationReason = reason
	q.Delegation.Note = reason
	q.Delegation.DeliverAt = nil
	q.Delegation.HeldAt = nil
	q.Delegation.HeldRemainingMS = 0
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if wasSilent && q.Source == store.QuestionSourceAskUser {
		s.showQuestionInChat(ctx, q)
	}
	s.broadcastQuestion(ctx, q)
	causedBy := cause.From(ctx)
	if causedBy.Actor == "" || causedBy.Actor == store.ActorUnknown {
		causedBy = store.Cause{Actor: store.ActorOrchestrator, Source: "escalation", ActorID: orchChatID, Confidence: store.ConfidenceCertain}
	}
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "escalated", Cause: causedBy, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("The orchestrator escalated question %s (%s) to the user: %s", q.SID, textutil.Clip(q.Prompt, 100), textutil.Clip(reason, 200)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": q.SID, "reason": reason}),
	})
	return fmt.Sprintf("Escalated %s to the user: %s. The question is now open in Decisions for human review.", q.SID, reason), nil
}

// scheduleDelegationDelivery delivers a decided delegation after d.
func (s *Service) scheduleDelegationDelivery(id string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if t := s.timers[id]; t != nil {
		t.Stop()
	}
	s.timers[id] = time.AfterFunc(d, func() {
		s.bg.Go(func(ctx context.Context) { s.DeliverDelegation(ctx, id) })
	})
}

// stopDelegationTimer cancels a pending delegation delivery. Caller holds s.mu.
func (s *Service) stopDelegationTimer(id string) {
	if t := s.timers[id]; t != nil {
		t.Stop()
		delete(s.timers, id)
	}
}

// stopAllDelegationTimers stops every pending delegation timer and prevents new ones
// from being armed once the hub begins shutting down.
func (s *Service) stopAllDelegationTimers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for id, t := range s.timers {
		if t != nil {
			t.Stop()
		}
		delete(s.timers, id)
	}
}

// hasCountdown reports whether q is in a state that counts down to an automatic step: a
// decided delegation (to its answer), or a not-reversible question waiting for the user
// (to autopilot's ladder). Hold and Resume work on either.
func hasCountdown(q store.Question) bool {
	if q.Delegation == nil {
		return false
	}
	return (q.Status == store.QuestionDelegated && q.Delegation.State == store.DelegationDecided) ||
		(q.WaitsOnUser() && q.Delegation.Stop == store.AutopilotStopNotReversible)
}

// delegationDue reports whether q is a decided delegation its countdown may answer: not
// overridden, escalated or held.
func delegationDue(q store.Question) bool {
	return q.Status == store.QuestionDelegated && q.Delegation != nil && q.Delegation.State == store.DelegationDecided && q.Delegation.HeldAt == nil
}

// DeliverDelegation is what a question's countdown does when it runs out. A decided
// delegation becomes the answer, unless overridden or held (also while its checkpoint
// was being captured, with the lock dropped); a not-reversible question that waited for
// the user goes on down autopilot's ladder (afterNotReversibleWait).
func (s *Service) DeliverDelegation(ctx context.Context, id string) {
	s.mu.Lock()
	delete(s.timers, id)
	q, err := s.store.GetQuestion(ctx, id)
	s.mu.Unlock()
	if err == nil && notReversibleWaitDue(q) {
		s.afterNotReversibleWait(ctx, id)
		return
	}
	if err != nil || !delegationDue(q) {
		return
	}
	if cpRef, cpSHA, cpWorkdir := s.captureDecisionCheckpoint(ctx, q); cpRef != "" {
		s.mu.Lock()
		if cur, gErr := s.store.GetQuestion(ctx, id); gErr == nil && delegationDue(cur) {
			cur.CheckpointRef = cpRef
			cur.CheckpointSHA = cpSHA
			cur.CheckpointWorkdir = cpWorkdir
			_ = s.store.UpdateQuestion(ctx, cur)
		}
		s.mu.Unlock()
	}
	d := q.Delegation
	causedBy := store.Cause{Actor: store.ActorOrchestrator, Source: "delegation", ActorID: d.ChatID, Confidence: store.ConfidenceCertain}
	switch d.Source {
	case AnswerSourceRecommendation:
		causedBy = store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}
	case AnswerSourceAutoPermission:
		causedBy = store.Cause{Actor: store.ActorSystem, Source: AnswerSourceAutoPermission, Confidence: store.ConfidenceCertain}
	}
	actx := cause.With(ctx, causedBy)
	// Still due, and still the same decision (not re-decided meanwhile).
	still := func(cur store.Question) bool {
		return delegationDue(cur) && cur.Delegation.OptionID == d.OptionID && cur.Delegation.Text == d.Text
	}
	if _, err := s.answerQuestionIf(actx, id, AnswerInput{OptionID: d.OptionID, Text: d.Text}, still); err != nil && !errors.Is(err, ErrClosed) {
		s.logger.Warn("delivering a delegated answer failed", "question", q.SID, "err", err)
	}
}

// ResumeDelegations re-arms decided (non-held) delegations after a hub restart, and the
// waits of not-reversible questions (from when each was asked).
func (s *Service) ResumeDelegations(ctx context.Context) {
	defer s.rearmNotReversibleWaits(ctx)
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Delegation != nil && q.Delegation.State == store.DelegationDecided && q.Delegation.DeliverAt != nil && q.Delegation.HeldAt == nil {
			s.scheduleDelegationDelivery(q.ID, max(0, time.Until(*q.Delegation.DeliverAt)))
		}
	}
}

// autoPermissionOption selects the option an Auto-mode permission countdown approves, by
// the options' structured kind: allow_once, else allow_always. A prompt whose options carry
// no allow kind has none (it waits for the user): labels are never guessed at.
func autoPermissionOption(opts []store.QuestionOption) *store.QuestionOption {
	for _, kind := range []protocol.OptionKind{protocol.OptionAllowOnce, protocol.OptionAllowAlways} {
		for i := range opts {
			if opts[i].Kind == kind {
				return &opts[i]
			}
		}
	}
	return nil
}

// autoPermissionDelay returns the active countdown duration for Auto-mode permissions,
// or 0 when disabled (Off).
func (s *Service) autoPermissionDelay(ctx context.Context) (time.Duration, int) {
	set := s.Settings(ctx)
	if set.AutoPermissionTimeoutSeconds <= 0 {
		return 0, 0
	}
	s.mu.Lock()
	override := s.autoPermTimeoutOverride
	s.mu.Unlock()
	if override > 0 {
		return override, set.AutoPermissionTimeoutSeconds
	}
	return time.Duration(set.AutoPermissionTimeoutSeconds) * time.Second, set.AutoPermissionTimeoutSeconds
}

// tryAutoPermissionCountdown schedules hub-side auto-approval for a permission prompt
// in Auto mode when not a HardStop and the configured timeout is enabled (> 0).
// Applies strictly to QuestionKindPermission.
func (s *Service) tryAutoPermissionCountdown(ctx context.Context, q store.Question) bool {
	if q.Kind != store.QuestionKindPermission || q.Status != store.QuestionOpen || q.HardStop {
		return false
	}
	if isObservedQuestion(q) {
		return false // an observed session's native prompt: only the user answers it (by adopting)
	}
	cs, err := s.store.GetChatSession(ctx, q.ChatID)
	if err != nil {
		return false
	}
	if protocol.NormalizeApprovalMode(cs.ApprovalMode) != protocol.ApprovalModeAuto {
		return false
	}
	delay, timeoutSec := s.autoPermissionDelay(ctx)
	if delay <= 0 {
		return false
	}
	opt := autoPermissionOption(q.Options)
	if opt == nil {
		return false
	}
	now := time.Now().UTC()
	deliverAt := now.Add(delay)
	causedBy := store.Cause{Actor: store.ActorSystem, Source: AnswerSourceAutoPermission, Confidence: store.ConfidenceCertain}
	rationale := fmt.Sprintf("Auto mode will approve once in %s unless denied or held.", delay.Round(time.Second))
	if delay < time.Second {
		rationale = "Auto mode will approve once shortly unless denied or held."
	}

	s.mu.Lock()
	cur, err := s.store.GetQuestion(ctx, q.ID)
	if err != nil || cur.Status != store.QuestionOpen || cur.HardStop {
		s.mu.Unlock()
		return false
	}
	cur.Status = store.QuestionDelegated
	cur.Delegation = &store.QuestionDelegation{
		State:       store.DelegationDecided,
		RequestedAt: now,
		RequestedBy: causedBy,
		Auto:        true,
		Source:      AnswerSourceAutoPermission,
		OptionID:    opt.ID,
		Label:       opt.Label,
		Rationale:   rationale,
		DecidedAt:   &now,
		DeliverAt:   &deliverAt,
	}
	err = s.store.UpdateQuestion(ctx, cur)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	s.broadcastQuestion(ctx, cur)
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "decided", Cause: causedBy, WorkerID: cur.WorkerID, ChatID: cur.ChatID,
		Summary:  fmt.Sprintf("Auto mode scheduled %q for permission %s (%s) in %s", opt.Label, cur.SID, textutil.Clip(cur.Prompt, 100), delay.Round(time.Second)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": cur.SID, "option_id": opt.ID, "source": AnswerSourceAutoPermission, "timeout_seconds": timeoutSec}),
	})
	s.scheduleDelegationDelivery(cur.ID, delay)
	return true
}

// Hold pauses a question's active hub-side delivery countdown timer and freezes
// its remaining duration across all connected clients.
func (s *Service) Hold(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	if !q.Pending() {
		s.mu.Unlock()
		return q, ErrClosed
	}
	if !hasCountdown(q) || q.Delegation.DeliverAt == nil {
		s.mu.Unlock()
		return q, errors.New("question does not have an active countdown to hold")
	}
	if q.Delegation.HeldAt != nil {
		s.mu.Unlock()
		return q, nil
	}
	now := time.Now().UTC()
	rem := max(time.Duration(0), q.Delegation.DeliverAt.Sub(now))
	q.Delegation.HeldAt = &now
	q.Delegation.HeldRemainingMS = rem.Milliseconds()
	s.stopDelegationTimer(q.ID)
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return q, err
	}
	s.broadcastQuestion(ctx, q)
	return q, nil
}

// Resume unpauses a held question's countdown timer, recomputing DeliverAt from
// the frozen remaining duration and broadcasting the update to all connected clients.
func (s *Service) Resume(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	if !q.Pending() {
		s.mu.Unlock()
		return q, ErrClosed
	}
	if !hasCountdown(q) {
		s.mu.Unlock()
		return q, errors.New("question does not have a held countdown to resume")
	}
	if q.Delegation.HeldAt == nil {
		s.mu.Unlock()
		return q, nil
	}
	now := time.Now().UTC()
	rem := time.Duration(max(int64(0), q.Delegation.HeldRemainingMS)) * time.Millisecond
	deliverAt := now.Add(rem)
	q.Delegation.HeldAt = nil
	q.Delegation.HeldRemainingMS = 0
	q.Delegation.DeliverAt = &deliverAt
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return q, err
	}
	s.broadcastQuestion(ctx, q)
	s.scheduleDelegationDelivery(q.ID, rem)
	return q, nil
}

// AcceptDelegation immediately commits a proposed (DelegationDecided) answer for a
// delegated question, cancelling any active grace timer (or held countdown), recording
// the accepting user as the actor, broadcasting the answered question, and delivering
// the answer immediately.
func (s *Service) AcceptDelegation(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)
	if causedBy.Actor == "" || causedBy.Actor == store.ActorUnknown {
		causedBy = store.Cause{Actor: store.ActorUser, Source: store.SourceUI, Confidence: store.ConfidenceCertain}
	}
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	if !q.Pending() {
		s.mu.Unlock()
		return q, ErrClosed
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.State != store.DelegationDecided {
		s.mu.Unlock()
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
		s.mu.Unlock()
		return q, errors.New("proposed decision has no answer to commit")
	}
	s.stopDelegationTimer(q.ID)
	now := time.Now().UTC()
	d.State = store.DelegationDelivered
	d.DeliverAt = nil
	d.HeldAt = nil
	d.HeldRemainingMS = 0
	a := &store.QuestionAnswer{
		OptionID: optID,
		Label:    label,
		Text:     text,
		By:       causedBy,
		At:       now,
	}
	q.Answer = a
	q.Status = store.QuestionAnswered
	q.SnoozedUntil = nil
	q.ClosedAt = &now
	if err := s.store.UpdateQuestion(ctx, q); err != nil {
		s.mu.Unlock()
		return q, err
	}
	s.mu.Unlock()
	s.broadcastQuestion(ctx, q)
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "accepted", Cause: causedBy, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("%s accepted proposed answer for question %s (%s): %s", textutil.Capitalize(cause.DescribeActor(causedBy)), q.SID, textutil.Clip(q.Prompt, 120), answerChoiceText(a)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": q.SID, "option_id": a.OptionID, "source": d.Source}),
	})
	s.DeliverAnswer(ctx, q)
	return s.questionByID(ctx, q.ID), nil
}

// SetAutoPermissionDelay replaces the Auto-mode permission countdown with d while one is
// set (AutoPermissionTimeoutSeconds > 0); 0 restores it. For tests.
func (s *Service) SetAutoPermissionDelay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoPermTimeoutOverride = d
}

// DelegationTimers counts the pending delegation delivery timers.
func (s *Service) DelegationTimers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.timers)
}

// HasDelegationTimer reports whether question id has a pending delivery timer.
func (s *Service) HasDelegationTimer(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timers[id] != nil
}

// StopDelegationTimer stops question id's pending delivery timer (a test then runs the
// delivery itself with DeliverDelegation).
func (s *Service) StopDelegationTimer(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopDelegationTimer(id)
}
