package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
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
	settingQuestionAutoDelegate  = "question_auto_delegate"    // comma-separated categories
	settingQuestionDelegateGrace = "question_delegation_grace" // seconds
	settingQuestionAutonomyLevel = "question_autonomy_level"   // manual | auto_override | full_autopilot
	settingQuestionAnswerSource  = "question_answer_source"    // recommendation | orchestrator
	settingQuestionSafetyValve   = "question_safety_valve"     // comma-separated high-risk categories
)

// Question answer sources for automatic decisions.
const (
	QuestionAnswerSourceRecommendation = "recommendation" // use asking agent's recommendation (0 tokens, instant); fallback to orchestrator
	QuestionAnswerSourceOrchestrator   = "orchestrator"   // always delegate to orchestrator chat for review
)

// defaultSafetyValveCategories always halt and ask the user even in Level 1/Level 2.
var defaultSafetyValveCategories = []string{"risk", "policy"}

// defaultDelegationGrace is how long the orchestrator's decision waits for an override.
var defaultDelegationGrace = 30 * time.Second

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
	// AutoDelegate lists question categories the orchestrator decides without asking
	// (e.g. "permission" for the agents' routine tool approvals). Default none.
	AutoDelegate []string `json:"auto_delegate"`
	// DelegationGraceSeconds is how long a delegated or Level 1 decision waits before
	// reaching the agent, so the user can override it.
	DelegationGraceSeconds int `json:"delegation_grace_seconds"`
}

func (h *Hub) questionSettings(ctx context.Context) QuestionSettings {
	out := QuestionSettings{
		AutonomyLevel:          store.QuestionAutonomyManual,
		AnswerSource:           QuestionAnswerSourceRecommendation,
		SafetyValveCategories:  append([]string(nil), defaultSafetyValveCategories...),
		AutoDelegate:           []string{},
		DelegationGraceSeconds: int(defaultDelegationGrace / time.Second),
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
	for _, c := range strings.Split(saved[settingQuestionAutoDelegate], ",") {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" {
			out.AutoDelegate = append(out.AutoDelegate, c)
		}
	}
	if n, err := strconv.Atoi(saved[settingQuestionDelegateGrace]); err == nil && n >= 0 {
		out.DelegationGraceSeconds = n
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
	var cats []string
	for _, c := range s.AutoDelegate {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" && !slices.Contains(cats, c) {
			cats = append(cats, c)
		}
	}
	if s.DelegationGraceSeconds < 0 || s.DelegationGraceSeconds > 3600 {
		return s, errors.New("delegation_grace_seconds must be between 0 and 3600")
	}
	if err := h.store.SetSettings(ctx, map[string]string{
		settingQuestionAutonomyLevel: level,
		settingQuestionAnswerSource:  source,
		settingQuestionSafetyValve:   strings.Join(safety, ","),
		settingQuestionAutoDelegate:  strings.Join(cats, ","),
		settingQuestionDelegateGrace: strconv.Itoa(s.DelegationGraceSeconds),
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

// projectForQuestion resolves the project (and optional ticket) associated with q.
func (h *Hub) projectForQuestion(ctx context.Context, q store.Question) (projectID string, ticket *store.Ticket) {
	var ticketID string
	if q.TaskID != "" {
		if tk, err := h.store.GetTask(ctx, q.TaskID); err == nil {
			projectID = tk.ProjectID
			ticketID = tk.TicketID
		}
	}
	if (projectID == "" || ticketID == "") && q.ChatID != "" {
		if cs, err := h.store.GetChatSession(ctx, q.ChatID); err == nil {
			if ticketID == "" {
				ticketID = cs.TicketID
			}
			if projectID == "" && cs.TaskID != "" {
				if tk, err := h.store.GetTask(ctx, cs.TaskID); err == nil {
					projectID = tk.ProjectID
					if ticketID == "" {
						ticketID = tk.TicketID
					}
				}
			}
		}
	}
	if ticketID != "" {
		if t, err := h.store.GetTicket(ctx, ticketID); err == nil {
			ticket = &t
			if projectID == "" {
				projectID = t.ProjectID
			}
		}
	}
	if projectID == "" {
		for _, r := range q.Refs {
			if r.Kind == "ticket" && r.Ref != "" {
				id := resolveRef(ctx, h.store, ids.Ticket, r.Ref)
				if t, err := h.store.GetTicket(ctx, id); err == nil {
					if ticket == nil {
						ticket = &t
					}
					projectID = t.ProjectID
					break
				}
			}
		}
	}
	return projectID, ticket
}

// effectiveQuestionAutonomy resolves the effective autonomy level for q:
// safety-valve categories always halt (manual); otherwise per-ticket -> per-project -> global default.
func (h *Hub) effectiveQuestionAutonomy(ctx context.Context, q store.Question) (string, QuestionSettings) {
	s := h.questionSettings(ctx)
	if isSafetyValveCategory(q, s) {
		return store.QuestionAutonomyManual, s
	}
	projectID, ticket := h.projectForQuestion(ctx, q)
	if ticket != nil {
		if lvl := store.NormalizeQuestionAutonomy(ticket.Autonomy.QuestionAutonomy); lvl != "" && store.ValidQuestionAutonomy(lvl) {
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

// autoDelegates reports whether a new question matches an auto-delegate rule.
func (h *Hub) autoDelegates(ctx context.Context, q store.Question) bool {
	if q.Category == "" {
		return false
	}
	s := h.questionSettings(ctx)
	if isSafetyValveCategory(q, s) {
		return false
	}
	return slices.Contains(s.AutoDelegate, strings.ToLower(strings.TrimSpace(q.Category)))
}

// tryImmediateAutopilot checks if q should be auto-answered immediately with zero grace
// wait (Level 2 full_autopilot with recommendation-first and a recommendation present).
// When immediateTool is true (called inside askUserWait before registering a waiter), the
// answer is marked delivered via DeliveryTool so the caller returns it synchronously
// without ever showing the question in chat or Needs You.
func (h *Hub) tryImmediateAutopilot(ctx context.Context, q store.Question, immediateTool bool) (store.Question, bool) {
	level, s := h.effectiveQuestionAutonomy(ctx, q)
	if level != store.QuestionAutonomyFullAutopilot {
		return q, false
	}
	if s.AnswerSource == QuestionAnswerSourceOrchestrator {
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
	orch, ok := h.orchestratorChat(ctx)
	if !ok {
		return store.Question{}, errors.New("there is no orchestrator chat to decide; open the orchestrator first")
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
	if q.ChatID == orch.ID {
		h.questions.mu.Unlock()
		return q, errors.New("the orchestrator asked this question itself; answer it yourself")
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
	b.WriteString("Decide from what you know and the context below; you may check the fleet first. The user can override you.\n\n")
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
	Question  string `json:"question" jsonschema:"The question's sid (q-…) or id"`
	Option    string `json:"option,omitempty" jsonschema:"The option you choose: its exact label or its number (1-based)"`
	Text      string `json:"text,omitempty" jsonschema:"A free-form answer (when the question accepts one), or a note with the option"`
	Rationale string `json:"rationale" jsonschema:"Why you chose it, in one or two sentences (shown to the user as the receipt)"`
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

// deliverDelegation turns a decided delegation into the answer, unless overridden.
func (h *Hub) deliverDelegation(ctx context.Context, id string) {
	h.questions.mu.Lock()
	delete(h.questions.timers, id)
	q, err := h.store.GetQuestion(ctx, id)
	h.questions.mu.Unlock()
	if err != nil || q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.State != store.DelegationDecided {
		return
	}
	d := q.Delegation
	cause := store.Cause{Actor: store.ActorOrchestrator, Source: "delegation", ActorID: d.ChatID, Confidence: store.ConfidenceCertain}
	if d.Source == QuestionAnswerSourceRecommendation {
		cause = store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}
	}
	actx := withCause(ctx, cause)
	if _, err := h.answerQuestion(actx, id, questionAnswerInput{OptionID: d.OptionID, Text: d.Text}); err != nil {
		h.logger.Warn("delivering a delegated answer failed", "question", q.SID, "err", err)
	}
}

// resumeDelegations re-arms decided delegations after a hub restart.
func (h *Hub) resumeDelegations(ctx context.Context) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionDelegated}, Limit: 200})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Delegation != nil && q.Delegation.State == store.DelegationDecided && q.Delegation.DeliverAt != nil {
			h.scheduleDelegationDelivery(q.ID, max(0, time.Until(*q.Delegation.DeliverAt)))
		}
	}
}
