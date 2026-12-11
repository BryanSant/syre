package question

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Questions (PRD §5.8b). Every question an agent asks — Syre's ask_user tool and the
// agents' own question and permission prompts — becomes a persistent hub object in one
// fleet-wide queue, sorted by blocking impact then age. A question stays open until it is
// answered: reloads, side conversations and abandoned tool calls don't dismiss it.
//
// ask_user is validated (context, why_now, per-option consequences, rationale for a
// recommendation); under-specified calls are sent back to the agent with what to add.
// The answer goes back to the agent's pending tool call; if the agent's MCP client gave
// up waiting, it is delivered as a "[Syre]" note before (or as) its next turn.

// ElicitationID is the id of the chat elicitation (the inline card) that shows question
// questionID.
func ElicitationID(questionID string) string { return "q-" + questionID }

// --- ask_user input and validation ------------------------------------------------------

// AskOption is one ask_user option. A bare string is accepted (as the label) so the
// validation can say exactly what is missing instead of failing on the schema.
type AskOption struct {
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

func (o *AskOption) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*o = AskOption{Label: s}
		return nil
	}
	type plain AskOption
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*o = AskOption(p)
	return nil
}

type AskUserInput struct {
	Question      string      `json:"question"`
	Context       string      `json:"context,omitempty"`
	WhyNow        string      `json:"why_now,omitempty"`
	Options       []AskOption `json:"options,omitempty"`
	Rationale     string      `json:"rationale,omitempty"`
	AllowText     *bool       `json:"allow_text,omitzero"`
	Category      string      `json:"category,omitempty"`
	Impact        string      `json:"impact,omitempty"`
	Reversibility string      `json:"reversibility,omitempty"`
	Blocks        []string    `json:"blocks,omitempty"`
}

// askUserSchema is ask_user's input schema. context, why_now and the per-option
// consequence are required by Syre's own validation (with a precise error), not by
// the schema, so an agent always learns exactly what to add.
var askUserSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"question": map[string]any{"type": "string"},
		"context":  map[string]any{"type": "string", "description": "REQUIRED. Issue/PR/files with titles, what you're doing and found."},
		"why_now":  map[string]any{"type": "string", "description": "REQUIRED. What is blocked and what happens next for each choice."},
		"options": map[string]any{
			"type":        "array",
			"description": "Omit for a free-form answer",
			"items": map[string]any{"anyOf": []any{
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"label":       map[string]any{"type": "string"},
						"consequence": map[string]any{"type": "string", "description": "REQUIRED. Outcome if picked"},
						"recommended": map[string]any{"type": "boolean"},
					},
					"required": []any{"label"},
				},
				map[string]any{"type": "string"},
			}},
		},
		"rationale":     map[string]any{"type": "string", "description": "REQUIRED with a recommended option: why"},
		"allow_text":    map[string]any{"type": "boolean", "description": "Also accept free-form answer"},
		"category":      map[string]any{"type": "string", "description": "implementation, tooling, architecture, product, risk or policy"},
		"impact":        map[string]any{"type": "string", "enum": []any{"low", "medium", "high"}},
		"reversibility": map[string]any{"type": "string", "enum": []any{"reversible", "hard_to_reverse"}},
		"blocks": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": "What else waits on the answer"},
	},
	"required": []any{"question"},
}

const askUserDescription = "Ask the user ONE self-contained decision in Syre and wait for the answer. " +
	"Prefer yes/no with one option recommended and a rationale. If returned still open, STOP your turn immediately; Syre resumes you when answered."

// recommendedSuffixes are label decorations agents use for a recommendation.
var recommendedSuffixes = []string{"(recommended)", "[recommended]", "- recommended", "(recommend)"}

// normalizeAskInput trims fields and strips "(recommended)" decorations into the
// option's Recommended flag.
func normalizeAskInput(in AskUserInput) AskUserInput {
	in.Question = strings.TrimSpace(in.Question)
	in.Context = strings.TrimSpace(in.Context)
	in.WhyNow = strings.TrimSpace(in.WhyNow)
	in.Rationale = strings.TrimSpace(in.Rationale)
	in.Category = strings.ToLower(strings.TrimSpace(in.Category))
	in.Impact = strings.ToLower(strings.TrimSpace(in.Impact))
	in.Reversibility = strings.ToLower(strings.TrimSpace(in.Reversibility))
	opts := make([]AskOption, 0, len(in.Options))
	for _, o := range in.Options {
		o.Label = strings.TrimSpace(o.Label)
		o.Consequence = strings.TrimSpace(o.Consequence)
		low := strings.ToLower(o.Label)
		for _, sfx := range recommendedSuffixes {
			if strings.HasSuffix(low, sfx) {
				o.Label = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(o.Label[:len(o.Label)-len(sfx)]), "-–—:"))
				o.Recommended = true
				break
			}
		}
		if o.Label != "" {
			opts = append(opts, o)
		}
	}
	in.Options = opts
	var blocks []string
	for _, b := range in.Blocks {
		if b = strings.TrimSpace(b); b != "" {
			blocks = append(blocks, b)
		}
	}
	in.Blocks = blocks
	return in
}

// askValidationError lists what an under-specified question is missing.
type askValidationError struct {
	missing []string // field names (for metrics)
	lines   []string // what to add
}

func (e *askValidationError) Error() string {
	var b strings.Builder
	b.WriteString("Question not shown to the user: it needs more so they can answer without guessing. Add:\n")
	for _, l := range e.lines {
		b.WriteString("- " + l + "\n")
	}
	b.WriteString("Then call ask_user again. Ask one decision; say what you would do and why; name issues with their titles, not just ids.")
	return b.String()
}

// validateAsk checks a normalized ask_user input. nil means it may be shown.
func validateAsk(in AskUserInput) *askValidationError {
	e := &askValidationError{}
	add := func(field, line string) {
		e.missing = append(e.missing, field)
		e.lines = append(e.lines, line)
	}
	if in.Question == "" {
		add("question", "question: the one decision you need, as a question")
	}
	if in.Context == "" {
		add("context", "context: what this is about — the issue/PR/files with their titles and what you're doing (the user may not have watched this session)")
	}
	if in.WhyNow == "" {
		add("why_now", "why_now: what is blocked until the user answers, and what you'll do next with each answer")
	}
	if len(in.Options) == 1 {
		add("options", "options: give at least two choices (e.g. yes/no), or none for a free-form answer")
	}
	var noCons []string
	recommended := ""
	nRec := 0
	for i, o := range in.Options {
		if o.Consequence == "" {
			noCons = append(noCons, fmt.Sprintf("%d (%q)", i+1, o.Label))
		}
		if o.Recommended {
			nRec++
			recommended = o.Label
		}
	}
	if len(noCons) > 0 {
		add("consequence", "consequence for option "+strings.Join(noCons, ", ")+": what happens if the user picks it")
	}
	if nRec > 1 {
		add("recommended", "recommended: recommend at most one option")
	}
	if nRec == 1 && in.Rationale == "" {
		add("rationale", fmt.Sprintf("rationale: why you recommend %q", recommended))
	}
	if in.Impact != "" && in.Impact != store.QuestionImpactLow && in.Impact != store.QuestionImpactMedium && in.Impact != store.QuestionImpactHigh {
		add("impact", fmt.Sprintf("impact: %q must be \"low\", \"medium\", or \"high\"", in.Impact))
	}
	if in.Reversibility != "" && in.Reversibility != store.QuestionReversibilityReversible && in.Reversibility != store.QuestionReversibilityHardToReverse {
		add("reversibility", fmt.Sprintf("reversibility: %q must be \"reversible\" or \"hard_to_reverse\"", in.Reversibility))
	}
	if len(e.lines) == 0 {
		return nil
	}
	return e
}

// --- formatting -------------------------------------------------------------------------

// questionDetail renders a question's context block for the inline chat card.
func questionDetail(q store.Question) string {
	var parts []string
	if q.Context != "" {
		parts = append(parts, "**Context:** "+q.Context)
	}
	if q.WhyNow != "" {
		parts = append(parts, "**Why now:** "+q.WhyNow)
	}
	if rec := recommendedOption(q); rec != nil && q.Rationale != "" {
		parts = append(parts, fmt.Sprintf("**Recommended:** %s — %s", rec.Label, q.Rationale))
	}
	return strings.Join(parts, "\n\n")
}

func elicitationOptions(q store.Question) []protocol.AgentElicitationOption {
	out := make([]protocol.AgentElicitationOption, 0, len(q.Options))
	for _, o := range q.Options {
		kind := o.Kind
		if kind == "" {
			kind = protocol.OptionChoice
		}
		out = append(out, protocol.AgentElicitationOption{ID: o.ID, Label: o.Label, Kind: kind, Consequence: o.Consequence, Recommended: o.Recommended})
	}
	return out
}

// questionText renders a question for an agent (side conversations, delegation).
func questionText(q store.Question) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Question %s: %s\n", q.SID, q.Prompt)
	if p := q.Permission; p != nil {
		if p.Summary != "" {
			fmt.Fprintf(&b, "Summary: %s\n", p.Summary)
		}
		if p.Command != "" {
			fmt.Fprintf(&b, "Command: %s\n", p.Command)
		}
		if len(p.Paths) > 0 {
			fmt.Fprintf(&b, "Paths: %s\n", strings.Join(p.Paths, ", "))
		}
		if p.URL != "" {
			fmt.Fprintf(&b, "URL: %s\n", p.URL)
		}
		if p.Cwd != "" {
			fmt.Fprintf(&b, "Directory: %s\n", p.Cwd)
		}
		if p.Note != "" {
			fmt.Fprintf(&b, "Note: %s\n", p.Note)
		}
	}
	if q.Context != "" {
		fmt.Fprintf(&b, "Context: %s\n", q.Context)
	}
	if q.WhyNow != "" {
		fmt.Fprintf(&b, "Why now: %s\n", q.WhyNow)
	}
	for i, o := range q.Options {
		fmt.Fprintf(&b, "Option %d: %s", i+1, o.Label)
		if o.Recommended {
			b.WriteString(" (recommended)")
		}
		if o.Consequence != "" {
			fmt.Fprintf(&b, " — %s", o.Consequence)
		}
		b.WriteString("\n")
	}
	if q.Rationale != "" {
		fmt.Fprintf(&b, "Rationale for the recommendation: %s\n", q.Rationale)
	}
	if q.AllowText {
		b.WriteString("A free-form answer is also accepted.\n")
	}
	for _, r := range q.Refs {
		if r.Resolved && r.Title != "" {
			fmt.Fprintf(&b, "Reference %s: %s", r.Ref, r.Title)
			if r.Status != "" {
				fmt.Fprintf(&b, " [%s]", r.Status)
			}
			if r.Excerpt != "" {
				fmt.Fprintf(&b, " — %s", textutil.Clip(r.Excerpt, 300))
			}
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// recommendedOption returns the question's recommended option, if any.
func recommendedOption(q store.Question) *store.QuestionOption {
	for i := range q.Options {
		if q.Options[i].Recommended || (q.Recommendation != "" && q.Options[i].ID == q.Recommendation) {
			return &q.Options[i]
		}
	}
	return nil
}

// answerChoiceText describes an answer in one line ("No, keep the strict criteria" or the text).
func answerChoiceText(a *store.QuestionAnswer) string {
	switch {
	case a == nil:
		return ""
	case a.Label != "" && a.Text != "":
		return fmt.Sprintf("%q (note: %s)", a.Label, a.Text)
	case a.Label != "":
		return fmt.Sprintf("%q", a.Label)
	default:
		return fmt.Sprintf("%q", a.Text)
	}
}

// isAutoActor reports whether actor is an automatic answerer (orchestrator or autopilot system).
func isAutoActor(actor string) bool {
	return actor == store.ActorOrchestrator || actor == store.ActorSystem
}

// isAutoAnswered reports whether q was answered automatically (delegation or autopilot)
// and can be overridden by the user.
func isAutoAnswered(q store.Question) bool {
	if q.Status != store.QuestionAnswered || q.Answer == nil {
		return false
	}
	return isAutoActor(q.Answer.By.Actor) || (q.Delegation != nil && q.Delegation.Auto)
}

// isSilentAutopilotQuestion reports whether q is a Level 2 full_autopilot question
// currently waiting on the orchestrator fallback (never shown in Needs You).
func isSilentAutopilotQuestion(q store.Question) bool {
	return q.Status == store.QuestionDelegated &&
		q.Delegation != nil &&
		q.Delegation.AutonomyLevel == store.QuestionAutonomyFullAutopilot &&
		q.Delegation.State != store.DelegationFailed &&
		q.Delegation.State != store.DelegationEscalated
}

// answerResultText is the tool result an agent receives for an answered question.
func answerResultText(q store.Question) string {
	a := q.Answer
	var b strings.Builder
	switch {
	case a.By.Actor == store.ActorSystem && q.Delegation != nil && q.Delegation.Source == AnswerSourceRecommendation:
		fmt.Fprintf(&b, "Syre auto-answered with your recommendation (autopilot): %s.", answerChoiceText(a))
		if q.Delegation.Rationale != "" {
			fmt.Fprintf(&b, " Rationale: %s", q.Delegation.Rationale)
		}
		b.WriteString(" The user may still override it; Syre will tell you if they do.")
	case a.By.Actor == store.ActorOrchestrator:
		fmt.Fprintf(&b, "The orchestrator answered on the user's behalf (the user delegated this question): %s.", answerChoiceText(a))
		if q.Delegation != nil && q.Delegation.Rationale != "" {
			fmt.Fprintf(&b, " Its rationale: %s", q.Delegation.Rationale)
		}
		b.WriteString(" The user may still override it; Syre will tell you if they do.")
	default:
		if a.Label != "" {
			fmt.Fprintf(&b, "The user chose: %q.", a.Label)
			if a.Text != "" {
				fmt.Fprintf(&b, "\nTheir note: %s", a.Text)
			}
		} else {
			fmt.Fprintf(&b, "The user answered: %s", a.Text)
		}
	}
	if a.Summary != "" {
		fmt.Fprintf(&b, "\nSide conversation: %s", a.Summary)
	}
	return b.String()
}

// answerNoteText is the "[Syre]" note for an answer the agent's tool call no longer waits for.
func answerNoteText(q store.Question) string {
	a := q.Answer
	if a.Reverted {
		prev := ""
		if q.Delegation != nil {
			switch q.Delegation.Source {
			case AnswerSourceRecommendation:
				prev = fmt.Sprintf(" Syre had auto-answered %q;", textutil.FirstNonBlank(q.Delegation.Label, q.Delegation.Text))
			case AnswerSourceAutoPermission:
				prev = fmt.Sprintf(" Auto mode had approved %q;", textutil.FirstNonBlank(q.Delegation.Label, q.Delegation.Text))
			default:
				prev = fmt.Sprintf(" The orchestrator had answered %q on the user's behalf;", textutil.FirstNonBlank(q.Delegation.Label, q.Delegation.Text))
			}
		}
		s := fmt.Sprintf("Checkout reverted to pre-decision checkpoint (%s) for question %s (%q).%s The user now answers %s.",
			textutil.FirstNonBlank(gitutil.ShortSHA(q.CheckpointSHA), q.CheckpointRef), q.SID, textutil.Clip(q.Prompt, 200), prev, answerChoiceText(a))
		if a.Summary != "" {
			s += " Side conversation: " + a.Summary
		}
		return s + " Continue fresh from this reverted checkout state with the user's answer."
	}
	if a.Correction {
		prev := ""
		if q.Delegation != nil {
			if q.Delegation.Source == AnswerSourceRecommendation {
				prev = fmt.Sprintf(" Syre had auto-answered %q;", textutil.FirstNonBlank(q.Delegation.Label, q.Delegation.Text))
			} else {
				prev = fmt.Sprintf(" The orchestrator had answered %q on the user's behalf;", textutil.FirstNonBlank(q.Delegation.Label, q.Delegation.Text))
			}
		}
		s := fmt.Sprintf("Correction to your question %s (%q):%s the user overrides it with %s.", q.SID, textutil.Clip(q.Prompt, 200), prev, answerChoiceText(a))
		if a.Summary != "" {
			s += " Side conversation: " + a.Summary
		}
		return s + " Undo anything you did based on the earlier answer if needed, then continue with this one."
	}
	return fmt.Sprintf("Answer to your earlier question %s (%q): %s Continue with this answer; don't ask it again.",
		q.SID, textutil.Clip(q.Prompt, 200), answerResultText(q))
}

// normalizedPrompt is the dedupe key of a question: prompt and option labels, folded.
func normalizedPrompt(prompt string, labels []string) string {
	f := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	parts := []string{f(prompt)}
	for _, l := range labels {
		parts = append(parts, f(l))
	}
	return strings.Join(parts, "\x1f")
}

func optionLabels(opts []store.QuestionOption) []string {
	out := make([]string, len(opts))
	for i, o := range opts {
		out[i] = o.Label
	}
	return out
}

// --- ask_user ---------------------------------------------------------------------------

// AskUser is the ask_user MCP tool: validate, create (or re-attach to) the question,
// show it in the chat and the queue, and wait for the answer. The returned error is a
// tool error the agent sees (under-specified question).
func (s *Service) AskUser(ctx context.Context, chatID string, raw AskUserInput) (string, error) {
	text, _, err := s.AskUserAnswer(ctx, chatID, raw)
	return text, err
}

// AskUserAnswer is AskUser that also returns the answer when the call got one.
func (s *Service) AskUserAnswer(ctx context.Context, chatID string, raw AskUserInput) (string, *store.QuestionAnswer, error) {
	text, qid, err := s.AskUserWait(ctx, chatID, raw)
	if err != nil || qid == "" {
		return text, nil, err
	}
	if q, err := s.store.GetQuestion(context.WithoutCancel(ctx), qid); err == nil && q.Status == store.QuestionAnswered && q.Answer != nil && q.Answer.DeliveredAt != nil && q.Answer.Delivery == store.DeliveryTool {
		return text, q.Answer, nil
	}
	return text, nil, nil
}

// AskUserWait runs ask_user and returns the tool result text and, when the call ended
// with an answer, the question id.
func (s *Service) AskUserWait(ctx context.Context, chatID string, raw AskUserInput) (string, string, error) {
	cs, q, reused, err := s.createAsk(ctx, chatID, raw)
	if err != nil {
		return "", "", err
	}
	if text, qid, ok := s.answerAskAtOnce(ctx, q, reused); ok {
		return text, qid, nil
	}
	w := s.registerAsk(chatID, q.ID)
	s.showAsk(ctx, cs, q, reused)
	return s.askOutcome(ctx, q, s.waitAsk(ctx, w, cs.Agent))
}

// createAsk validates an ask_user call (an under-specified one is recorded as a reject
// and its error goes back to the agent) and creates its question, or re-attaches to the
// chat's open one with the same prompt and options (reused).
func (s *Service) createAsk(ctx context.Context, chatID string, raw AskUserInput) (store.ChatSession, store.Question, bool, error) {
	in := normalizeAskInput(raw)
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil {
		return cs, store.Question{}, false, errors.New("chat not found")
	}
	if verr := validateAsk(in); verr != nil {
		if err := s.store.AddQuestionReject(context.WithoutCancel(ctx), store.QuestionReject{
			ChatID: chatID, Agent: cs.Agent, Missing: strings.Join(verr.missing, ","),
		}); err != nil {
			s.logger.Warn("record question reject failed", "chat_id", chatID, "err", err)
		}
		return cs, store.Question{}, false, verr
	}
	allowText := len(in.Options) == 0
	if in.AllowText != nil {
		allowText = *in.AllowText || len(in.Options) == 0
	}
	opts := make([]store.QuestionOption, 0, len(in.Options))
	recID := ""
	for i, o := range in.Options {
		id := fmt.Sprintf("option_%d", i+1)
		opts = append(opts, store.QuestionOption{ID: id, Label: o.Label, Consequence: o.Consequence, Recommended: o.Recommended})
		if o.Recommended {
			recID = id
		}
	}
	q := store.Question{
		ChatID: chatID, WorkerID: cs.WorkerID, Agent: cs.Agent, AccountID: cs.AccountID,
		Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: in.Question, Context: in.Context, WhyNow: in.WhyNow, Options: opts, AllowText: allowText,
		Recommendation: recID, Rationale: in.Rationale, Category: in.Category, Impact: in.Impact, Reversibility: in.Reversibility, Blocks: in.Blocks,
	}
	q, reused, err := s.CreateOrReuse(ctx, cs, q)
	return cs, q, reused, err
}

// answerAskAtOnce answers an ask_user call without waiting: an identical re-ask whose
// answer arrived but was not delivered yet gets it, and a new question that Level 2
// (full_autopilot) answers with its recommendation commits with zero grace, never
// entering Needs You or showing an inline card. ok reports that it answered.
func (s *Service) answerAskAtOnce(ctx context.Context, q store.Question, reused bool) (text, questionID string, ok bool) {
	if reused && q.Status == store.QuestionAnswered {
		if cur, ok := s.claimDelivery(ctx, q.ID, store.DeliveryTool); ok {
			return answerResultText(cur), q.ID, true
		}
	}
	if !reused && q.Status == store.QuestionOpen {
		if answered, ok := s.TryImmediateAutopilot(ctx, q, true); ok {
			s.bg.Go(func(bctx context.Context) { s.Enrich(bctx, answered.ID) })
			return answerResultText(answered), answered.ID, true
		}
	}
	return "", "", false
}

// askWaiter is an ask_user call waiting on its question's card in a chat.
type askWaiter struct {
	rt   Runtime
	elID string
	ask  *PendingAsk
}

// registerAsk makes the call the waiter of question questionID's card in chatID; a
// previous call for the same card is superseded by this one.
func (s *Service) registerAsk(chatID, questionID string) askWaiter {
	w := askWaiter{rt: s.chats.Runtime(chatID), elID: ElicitationID(questionID), ask: NewPendingAsk(questionID)}
	w.rt.Locked(func(st RuntimeState) {
		if old := st.Asks[w.elID]; old != nil {
			old.Answer <- AskAnswer{Reason: AskSuperseded}
		}
		st.Asks[w.elID] = w.ask
	})
	return w
}

// showAsk shows a waiting ask_user question: its card in the chat, the chat's asking
// activity and, for a new question, its follow-ups (AfterCreated). A new question that
// full autopilot hands to the Orchestrator is delegated first instead and never shown,
// so it never appears in Needs You.
func (s *Service) showAsk(ctx context.Context, cs store.ChatSession, q store.Question, reused bool) {
	if !reused {
		level, _ := s.EffectiveAutonomy(ctx, q)
		if level == store.QuestionAutonomyFullAutopilot {
			if _, derr := s.DelegateWithLevel(cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}), q.ID, true, level); derr == nil {
				s.bg.Go(func(bctx context.Context) { s.Enrich(bctx, q.ID) })
				return
			}
		}
	}
	s.showQuestionInChat(ctx, q)
	// The hub knows best that the agent now waits for the user (its tool call shows as
	// running to the worker).
	s.activity.Set(protocol.SessionActivity{ChatID: q.ChatID, WorkerID: cs.WorkerID, State: protocol.ActivityAsking,
		Tool: "ask_user", Label: textutil.Clip(q.Prompt, 160), Source: protocol.ActivitySourceHub})
	if !reused {
		s.AfterCreated(q)
	}
}

// waitAsk waits for w's answer until the agent's call limit (askWait), the call's ctx or
// the hub's lifetime ends. A waiter someone took out to answer gets that answer.
func (s *Service) waitAsk(ctx context.Context, w askWaiter, agent string) AskAnswer {
	timer := time.NewTimer(s.askWait(agent))
	defer timer.Stop()
	var ans AskAnswer
	select {
	case ans = <-w.ask.Answer:
		return ans
	case <-timer.C:
		ans = AskAnswer{Reason: AskTimeout}
	case <-ctx.Done():
		ans = AskAnswer{Reason: AskAbandoned}
	case <-s.life.Done():
		ans = AskAnswer{Reason: AskShutdown}
	}
	var taken bool
	w.rt.Locked(func(st RuntimeState) {
		taken = st.Asks[w.elID] != w.ask
		if !taken {
			delete(st.Asks, w.elID)
		}
	})
	if taken {
		// Someone took this waiter out to answer it: whoever did sends exactly once,
		// so the answer is (about to be) in the channel.
		select {
		case a := <-w.ask.Answer:
			ans = a
		case <-time.After(2 * time.Second):
		}
	}
	return ans
}

// askOutcome is the tool result of an ask_user call that ended with ans, and the
// question id when it carries the answer.
func (s *Service) askOutcome(ctx context.Context, q store.Question, ans AskAnswer) (string, string, error) {
	if ans.Final {
		return ans.Text, q.ID, nil
	}
	switch ans.Reason {
	case AskSuperseded:
		return "This call was replaced by a newer identical question; the answer goes there.", "", nil
	case AskCanceled:
		return "no answer: " + textutil.FirstNonBlank(ans.Text, "the question was cancelled"), "", nil
	case AskAnswered, AskTimeout, AskAbandoned, AskShutdown:
	}
	// The agent stops waiting (timeout, its MCP client gave up, hub shutdown): the
	// question stays open, and an answer that arrived in the meantime is returned now.
	if cur, ok := s.claimDelivery(context.WithoutCancel(ctx), q.ID, store.DeliveryTool); ok {
		return answerResultText(cur), q.ID, nil
	}
	s.markAbandoned(context.WithoutCancel(ctx), q.ID)
	return askUserStillOpenText(q.SID), "", nil
}

// askUserStillOpenText is returned when ask_user hits an MCP call limit or ctx.Done()
// without an answer: it instructs the agent to hard-stop its turn and wait for Syre to
// resume the session automatically once the user answers.
func askUserStillOpenText(sid string) string {
	return fmt.Sprintf("The question is still open in Syre (%s): the user has not answered yet. "+
		"STOP your turn immediately. Do not continue, guess, ask again, or do further work; "+
		"Syre will resume your session automatically when the user answers.", sid)
}

// agentMCPCallLimits are MCP tool-call limits agents impose that Syre can't raise
// from the session (Antigravity: 180 s unless
// its user config says otherwise; muse: per-server tool_timeout_sec in settings,
// verified live on 1.4.25 to wait past 135 s without timing out, upper bound
// undocumented so held to 120 s). ask_user returns "still open" just before them, so
// the agent gets a clear answer instead of a timeout error. copilot needs none (its
// worker passes the timeout in a launch MCP config); neither does grok (6000 s default,
// not settable per session; grok 2.0, though it runs Cursor's agent host, measured
// 2026-11-30 to wait 200 s without the cursor-agent 60 s cut). claude: observed
// 2026-12-04 failing two Orchestrator ask_user calls with "transport dropped mid-call"
// after 120 s and 360 s although it ran with MCP_TOOL_TIMEOUT=2400000 and the hub and
// relay set no deadline; the cause inside the CLI is unknown, so the wait stays under
// the shortest cut seen. See docs/research/agent-cli-capabilities.md.
var agentMCPCallLimits = map[string]time.Duration{
	"agy":    170 * time.Second,
	"claude": 100 * time.Second,
	"muse":   120 * time.Second,
}

// askWait is how long ask_user waits for the user in a chat of agent.
func (s *Service) askWait(agent string) time.Duration {
	t := s.askTimeout()
	if lim, ok := agentMCPCallLimits[agent]; ok && lim < t {
		return lim
	}
	return t
}

// CreateOrReuse stores q, or returns the open question of the same chat with the
// same prompt and options (re-asks map to the same card; blocked time keeps running).
func (s *Service) CreateOrReuse(ctx context.Context, cs store.ChatSession, q store.Question) (store.Question, bool, error) {
	ctx = context.WithoutCancel(ctx)
	// What a new question carries is read before taking the hub-wide questions lock (it
	// depends only on the chat and the question).
	q.Rejections = s.recentRejects(ctx, cs.ID)
	q.Blocks = appendUniqueStrings(q.Blocks, s.derivedBlocks(ctx, cs)...)
	q.Refs = s.Refs(ctx, q.Prompt, q.Context, q.WhyNow, q.Rationale, strings.Join(optionLabels(q.Options), " "))
	q.GroupKey = questionGroupKey(q, cs)
	key := normalizedPrompt(q.Prompt, optionLabels(q.Options))

	s.mu.Lock()
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: cs.ID, Limit: 50})
	if err != nil {
		s.mu.Unlock()
		return q, false, err
	}
	for _, e := range existing {
		if e.Source != q.Source || normalizedPrompt(e.Prompt, optionLabels(e.Options)) != key {
			continue
		}
		pending := e.Pending()
		undelivered := e.Status == store.QuestionAnswered && e.Answer != nil && e.Answer.DeliveredAt == nil
		if !pending && !undelivered {
			continue
		}
		e.AskCount++
		e.Abandoned = false
		if pending {
			e.SnoozedUntil = nil // a re-ask brings a snoozed question back
		}
		// Refresh what the agent may have improved in its re-ask.
		if pending {
			e.Context, e.WhyNow, e.Rationale = q.Context, q.WhyNow, q.Rationale
			e.Options, e.Recommendation, e.AllowText = q.Options, q.Recommendation, q.AllowText
			e.Impact, e.Reversibility = q.Impact, q.Reversibility
		}
		err := s.store.UpdateQuestion(ctx, e)
		s.mu.Unlock()
		if err != nil {
			return e, false, err
		}
		s.broadcastQuestion(ctx, e)
		return e, true, nil
	}
	created, err := s.store.CreateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return q, false, err
	}
	return created, false, nil
}

// recentRejects counts this chat's rejected attempts since its last question (15 min max).
func (s *Service) recentRejects(ctx context.Context, chatID string) int {
	since := time.Now().Add(-15 * time.Minute)
	if qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 1}); err == nil && len(qs) > 0 && qs[0].CreatedAt.After(since) {
		since = qs[0].CreatedAt
	}
	rs, err := s.store.ListQuestionRejects(ctx, since)
	if err != nil {
		return 0
	}
	n := 0
	for _, r := range rs {
		if r.ChatID == chatID {
			n++
		}
	}
	return n
}

// derivedBlocks lists what waits on a chat's answer beyond the chat itself.
func (s *Service) derivedBlocks(ctx context.Context, cs store.ChatSession) []string {
	var out []string
	if cs.FleetTools {
		out = append(out, "the orchestrator (fleet coordination)")
	}
	if n := s.liveTasksOf(ctx, cs); n > 0 {
		out = append(out, fmt.Sprintf("%d live task(s) dispatched by %s", n, cs.SID))
	}
	if issueID := strings.TrimSpace(s.work.ChatIssueID(ctx, cs)); issueID != "" {
		out = append(out, s.downstreamBlockedIssues(ctx, issueID)...)
	}
	return out
}

// downstreamBlockedIssues returns deterministically ordered "issue <SID>" labels for all
// non-terminal (not done/canceled) downstream issues transitively blocked by issueID.
func (s *Service) downstreamBlockedIssues(ctx context.Context, issueID string) []string {
	root, err := s.store.GetIssue(ctx, issueID)
	if err != nil {
		return nil
	}
	edges, err := s.store.ListIssueEdgesByProject(ctx, root.ProjectID)
	if err != nil || len(edges) == 0 {
		return nil
	}
	dependents := make(map[string][]string, len(edges))
	for _, e := range edges {
		dependents[e.BlockedByID] = append(dependents[e.BlockedByID], e.IssueID)
	}
	if len(dependents[root.ID]) == 0 {
		return nil
	}
	visited := map[string]bool{root.ID: true}
	seenLabel := map[string]bool{}
	queue := []string{root.ID}
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nextID := range dependents[cur] {
			if visited[nextID] {
				continue
			}
			visited[nextID] = true
			tk, err := s.store.GetIssue(ctx, nextID)
			if err != nil {
				continue
			}
			if tk.Status == store.IssueStatusDone || tk.Status == store.IssueStatusCanceled {
				continue
			}
			label := "issue " + textutil.FirstNonBlank(tk.SID, tk.ID)
			if !seenLabel[label] {
				seenLabel[label] = true
				out = append(out, label)
			}
			queue = append(queue, nextID)
		}
	}
	sort.Strings(out)
	return out
}

func appendUniqueStrings(dst []string, extra ...string) []string {
	if len(extra) == 0 {
		return dst
	}
	seen := make(map[string]bool, len(dst)+len(extra))
	out := make([]string, 0, len(dst)+len(extra))
	for _, s := range dst {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range extra {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// liveTasksOf counts the live tasks cs dispatched (not the one that backs cs itself).
func (s *Service) liveTasksOf(ctx context.Context, cs store.ChatSession) int {
	tasks, err := s.store.ListTasks(ctx, "", "", 500)
	if err != nil {
		return 0
	}
	n := 0
	for _, t := range tasks {
		if t.ParentChatID == cs.ID && t.ID != cs.TaskID && !protocol.IsTerminalTaskStatus(t.Status) {
			n++
		}
	}
	return n
}

// questionGroupKey groups a question with others about the same issue, else the same chat.
func questionGroupKey(q store.Question, cs store.ChatSession) string {
	for _, r := range q.Refs {
		if r.Kind == "issue" {
			return "issue:" + r.Ref
		}
	}
	if q.TaskID != "" {
		return "task:" + q.TaskID
	}
	return "chat:" + cs.ID
}

// showQuestionInChat emits the question's elicitation in its chat (inline card).
func (s *Service) showQuestionInChat(ctx context.Context, q store.Question) {
	s.chats.Emit(ctx, q.ChatID, protocol.AgentChatEvent{
		Kind: protocol.EventElicitation,
		Elicitation: &protocol.AgentElicitation{
			ID: ElicitationID(q.ID), Kind: protocol.ElicitQuestion, Title: q.Prompt, Detail: questionDetail(q),
			Options: elicitationOptions(q), AllowText: q.AllowText, QuestionID: q.ID,
		},
	}, hubchat.EmitOpts{})
}

// AfterCreated runs the asynchronous follow-ups of a new question: reference
// enrichment, autonomy rules (Level 1 auto_override, Level 2 full_autopilot), and the
// per-category auto-delegation rules. It never delays the question itself.
func (s *Service) AfterCreated(q store.Question) {
	ctx := context.WithoutCancel(s.life)
	// Observed (external) session questions are read-only until adopted: enrich references
	// and broadcast, but never auto-delegate or run autopilot on sessions Syre does not own.
	// That holds for a permission-kind one too (a native prompt whose call is known): no
	// permission mode and no Auto countdown answers it, since answering adopts the session
	// and closes the user's CLI. This return comes before the permission branch below, and
	// tryAutoPermissionCountdown and answerQuestionIf each refuse an observed question
	// themselves.
	if isObservedQuestion(q) {
		s.bg.Go(func(ctx context.Context) {
			s.Enrich(ctx, q.ID)
		})
		if cur, err := s.store.GetQuestion(ctx, q.ID); err == nil {
			s.broadcastQuestion(ctx, cur)
		}
		return
	}
	// A new question from the session is new activity: its snoozed questions come back.
	s.wakeSnoozed(ctx, q.ChatID, q.ID, "a new question from the session")
	s.bg.Go(func(ctx context.Context) {
		s.Enrich(ctx, q.ID)
	})

	// Permission prompts are governed strictly by the session's permission mode
	// (Plan/Ask/Auto/Full Access), never by Decision Autopilot.
	if q.Kind == store.QuestionKindPermission {
		if !q.HardStop && s.tryAutoPermissionCountdown(ctx, q) {
			return
		}
		if cur, err := s.store.GetQuestion(ctx, q.ID); err == nil {
			s.broadcastQuestion(ctx, cur)
		}
		return
	}

	level, set := s.EffectiveAutonomy(ctx, q)
	route := decisionRouteForQuestion(q, set)
	if q.Status == store.QuestionOpen && route != DecisionRouteHumanOnly && (level == store.QuestionAutonomyAutoOverride || level == store.QuestionAutonomyFullAutopilot) {
		grace := time.Duration(set.DelegationGraceSeconds) * time.Second
		if level == store.QuestionAutonomyFullAutopilot {
			grace = 0
		}
		// A prose question's recommended option is Syre's reading of the agent's prose
		// ("Go ahead"), not a recommendation the agent made through ask_user: nothing
		// answers it by itself. A policy that auto-answers a prose confirm goes here.
		if route == DecisionRouteLocalRecommendation && q.Source != store.QuestionSourceProse {
			if _, ok := s.AutoAnswerByRecommendation(ctx, q, level, grace, false); ok {
				return
			}
		}
		// Route to Orchestrator (explicitly routed to "orchestrator" or fallback when
		// "local_recommendation" has no recommendation). If no orchestrator is running,
		// falls through and stays open for the human.
		if _, err := s.DelegateWithLevel(cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}), q.ID, true, level); err == nil {
			return
		} else {
			s.logger.Info("autonomy orchestrator routing skipped", "question", q.SID, "level", level, "route", route, "err", err)
		}
	}

	if cur, err := s.store.GetQuestion(ctx, q.ID); err == nil {
		s.broadcastQuestion(ctx, cur)
	}
	if s.AutoDelegates(ctx, q) {
		s.bg.Go(func(ctx context.Context) {
			if _, err := s.DelegateWithLevel(cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "auto-delegate", Confidence: store.ConfidenceCertain}), q.ID, true, store.QuestionAutonomyAutoOverride); err != nil {
				s.logger.Info("auto-delegation skipped", "question", q.SID, "err", err)
			}
		})
	}
}

// markAbandoned records that the agent's tool call stopped waiting for a question.
func (s *Service) markAbandoned(ctx context.Context, id string) {
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err == nil && q.Pending() && !q.Abandoned {
		q.Abandoned = true
		err = s.store.UpdateQuestion(ctx, q)
	}
	s.mu.Unlock()
	if err == nil {
		s.broadcastQuestion(ctx, q)
	}
}

// claimDelivery marks an answered question's answer as delivered by `how`; false when
// there is no ready, undelivered answer (another path delivered it, or the summary is
// still being written).
func (s *Service) claimDelivery(ctx context.Context, id, how string) (store.Question, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || q.Status != store.QuestionAnswered || q.Answer == nil || q.Answer.DeliveredAt != nil || q.Answer.Preparing {
		return q, false
	}
	now := time.Now().UTC()
	q.Answer.Delivery, q.Answer.DeliveredAt = how, &now
	if q.Delegation != nil && q.Delegation.State == store.DelegationDecided && isAutoActor(q.Answer.By.Actor) {
		q.Delegation.State = store.DelegationDelivered
	}
	if err := s.store.UpdateQuestion(ctx, q); err != nil {
		return q, false
	}
	return q, true
}

// unclaimDelivery undoes claimDelivery(how) after the send it was claimed for failed, so
// the answer is delivered later (as a note) instead of shown delivered and lost.
func (s *Service) unclaimDelivery(ctx context.Context, id, how string) (store.Question, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || q.Answer == nil || q.Answer.DeliveredAt == nil || q.Answer.Delivery != how {
		return q, false
	}
	q.Answer.Delivery, q.Answer.DeliveredAt = "", nil
	if q.Delegation != nil && q.Delegation.State == store.DelegationDelivered && isAutoActor(q.Answer.By.Actor) {
		q.Delegation.State = store.DelegationDecided
	}
	if err := s.store.UpdateQuestion(ctx, q); err != nil {
		return q, false
	}
	return q, true
}

// --- answering --------------------------------------------------------------------------

// ErrClosed is returned when answering a question that no longer waits.
var ErrClosed = errors.New("this question is no longer open")

// AnswerInput is an answer from the UI, an operator, or the orchestrator.
type AnswerInput struct {
	OptionID string `json:"option_id,omitempty"`
	// OptionIDs are the options picked of a question that takes any number of them (a
	// prose "multi").
	OptionIDs []string `json:"option_ids,omitempty"`
	Text      string   `json:"text,omitempty"`
}

// findOption is q's option named by ref: its id, its label (any case) or its 1-based
// number ("2", "option 2"). nil when none is.
func findOption(q store.Question, ref string) *store.QuestionOption {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	low := strings.ToLower(ref)
	for i := range q.Options {
		o := &q.Options[i]
		n := strconv.Itoa(i + 1)
		if o.ID == ref || strings.EqualFold(o.Label, ref) || low == n || low == "option "+n {
			return o
		}
	}
	return nil
}

// resolveAnswer is the answer in names for q (choice and text only): an option it has,
// typed text where q takes it, or both. A question that takes any number of its options
// (a prose "multi") is answered with the options picked, kept in the question's order.
func resolveAnswer(q store.Question, in AnswerInput) (*store.QuestionAnswer, error) {
	a := &store.QuestionAnswer{Text: strings.TrimSpace(in.Text)}
	picked := in.OptionIDs
	if isMultiQuestion(q) && in.OptionID != "" {
		picked = append([]string{in.OptionID}, picked...)
	}
	switch {
	case len(picked) > 0 && !isMultiQuestion(q):
		return nil, errors.New("this question takes one option")
	case len(picked) > 0:
		chosen := map[string]bool{}
		for _, ref := range picked {
			o := findOption(q, ref)
			if o == nil {
				return nil, fmt.Errorf("unknown option %q", ref)
			}
			chosen[o.ID] = true
		}
		var labels []string
		for _, o := range q.Options {
			if chosen[o.ID] {
				a.OptionIDs = append(a.OptionIDs, o.ID)
				labels = append(labels, o.Label)
			}
		}
		a.Label = strings.Join(labels, "; ")
		return a, nil
	}
	if in.OptionID != "" {
		o := findOption(q, in.OptionID)
		if o == nil {
			return nil, fmt.Errorf("unknown option %q", in.OptionID)
		}
		a.OptionID, a.Label = o.ID, o.Label
	}
	if a.OptionID == "" && a.Text == "" {
		return nil, errors.New("choose an option or type an answer")
	}
	if a.OptionID == "" && !q.AllowText && len(q.Options) > 0 {
		return nil, errors.New("this question needs one of its options")
	}
	return a, nil
}

// Answer records an answer with the cause in ctx and delivers it (after writing
// the side-conversation summary, when there was one). Answering a question the
// orchestrator already answered on the user's behalf is an override: a correction note.
func (s *Service) Answer(ctx context.Context, id string, in AnswerInput) (store.Question, error) {
	return s.answerQuestionIf(ctx, id, in, nil)
}

// answerQuestionIf is Answer that answers only while still(q) holds, checked under
// the questions lock with the answer (nil: always): a caller that read the question
// earlier and dropped the lock (a fired countdown) re-checks it there.
func (s *Service) answerQuestionIf(ctx context.Context, id string, in AnswerInput, still func(store.Question) bool) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	if isObservedQuestion(q) {
		s.mu.Unlock()
		return q, ErrObservedNeedsAdopt
	}
	correction := false
	switch {
	case still != nil && !still(q):
		s.mu.Unlock()
		return q, ErrClosed
	case q.Pending():
	case isAutoAnswered(q) && !isAutoActor(causedBy.Actor):
		// Overriding an automatic or orchestrator decision: before delivery it is simply
		// replaced; after, the agent gets a correction note.
		correction = q.Answer.DeliveredAt != nil
	default:
		s.mu.Unlock()
		return q, ErrClosed
	}
	a, err := resolveAnswer(q, in)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	a.By, a.At, a.Correction = causedBy, time.Now().UTC(), correction
	if q.Delegation != nil && !isAutoActor(causedBy.Actor) {
		switch q.Delegation.State {
		case store.DelegationPending, store.DelegationDecided, store.DelegationDelivered:
			q.Delegation.State = store.DelegationOverridden
		}
		q.Delegation.HeldAt = nil
		q.Delegation.HeldRemainingMS = 0
		s.stopDelegationTimer(q.ID)
	}
	needSummary := q.Thread != nil && !q.Thread.Discarded && s.threadHasUserMessages(ctx, q.ID)
	a.Preparing = needSummary
	q.Answer = a
	q.Status = store.QuestionAnswered
	q.SnoozedUntil = nil
	now := time.Now().UTC()
	q.ClosedAt = &now
	if err := s.store.UpdateQuestion(ctx, q); err != nil {
		s.mu.Unlock()
		return q, err
	}
	s.mu.Unlock()
	s.broadcastQuestion(ctx, q)
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "answered", Cause: causedBy, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("%s answered question %s (%s): %s", textutil.Capitalize(cause.DescribeActor(causedBy)), q.SID, textutil.Clip(q.Prompt, 120), answerChoiceText(a)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": q.SID, "option_id": a.OptionID, "clarified": needSummary}),
	})
	if needSummary {
		s.bg.Go(func(bctx context.Context) {
			summary := s.threadSummary(bctx, q)
			s.mu.Lock()
			cur, err := s.store.GetQuestion(bctx, q.ID)
			if err == nil && cur.Answer != nil {
				cur.Answer.Summary, cur.Answer.Preparing = summary, false
				err = s.store.UpdateQuestion(bctx, cur)
			}
			s.mu.Unlock()
			if err == nil {
				s.broadcastQuestion(bctx, cur)
				s.DeliverAnswer(bctx, cur)
			}
		})
		return q, nil
	}
	s.DeliverAnswer(ctx, q)
	return s.questionByID(ctx, q.ID), nil
}

func (s *Service) questionByID(ctx context.Context, id string) store.Question {
	q, _ := s.store.GetQuestion(ctx, id)
	return q
}

// DeliverAnswer sends an answered question's answer to the agent: its own pending prompt
// (worker elicitations), its pending ask_user call, or a note before its next turn.
func (s *Service) DeliverAnswer(ctx context.Context, q store.Question) {
	ctx = context.WithoutCancel(ctx)
	defer s.discardThread(ctx, q.ID)
	if q.Answer == nil || q.Answer.Correction {
		s.scheduleAnswerNotes(ctx, q.ChatID)
		return
	}
	switch q.Source {
	case store.QuestionSourceElicitation:
		cs, err := s.store.GetChatSession(ctx, q.ChatID)
		if err != nil {
			return
		}
		if !s.links.Linked(cs.WorkerID) {
			s.logger.Warn("could not forward an answer to the worker: not connected", "question", q.SID)
			return
		}
		cur, ok := s.claimDelivery(ctx, q.ID, store.DeliveryWorker)
		if !ok {
			return
		}
		if s.links.Send(cs.WorkerID, protocol.MsgAgentChatRespond, protocol.AgentChatRespond{
			ChatID: cs.ID, ElicitationID: cur.ElicitationID, OptionID: cur.Answer.OptionID, Text: cur.Answer.Text,
		}) != nil {
			s.logger.Warn("could not forward an answer to the worker", "question", cur.SID)
			s.unclaimDelivery(ctx, cur.ID, store.DeliveryWorker)
		}
		return
	case store.QuestionSourceProse:
		s.deliverProseAnswer(ctx, q)
		return
	case store.QuestionSourceAskUser, store.QuestionSourceObserved:
		// Below: to the ask_user call that waits, else as a note before the next turn (an
		// observed prompt's answer that adopt-reply could not send at once).
	}
	elID := ElicitationID(q.ID)
	var ask *PendingAsk
	s.chats.Runtime(q.ChatID).Locked(func(st RuntimeState) {
		ask = st.Asks[elID]
		if ask != nil {
			delete(st.Asks, elID)
		}
	})
	if ask != nil {
		if cur, ok := s.claimDelivery(ctx, q.ID, store.DeliveryTool); ok {
			ask.Answer <- AskAnswer{Final: true, Text: answerResultText(cur)}
		} else {
			ask.Answer <- AskAnswer{Reason: AskCanceled, Text: "the question was answered elsewhere"}
		}
		s.resolveQuestionCard(ctx, q)
		return
	}
	// Nobody waits: the agent's MCP client gave up. Deliver as a note.
	s.resolveQuestionCard(ctx, q)
	s.markAbandonedAnswered(ctx, q.ID)
	s.scheduleAnswerNotes(ctx, q.ChatID)
}

func (s *Service) markAbandonedAnswered(ctx context.Context, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q, err := s.store.GetQuestion(ctx, id); err == nil && !q.Abandoned {
		q.Abandoned = true
		_ = s.store.UpdateQuestion(ctx, q)
	}
}

// resolveQuestionCard closes the question's inline card in its chat.
func (s *Service) resolveQuestionCard(ctx context.Context, q store.Question) {
	if q.Source != store.QuestionSourceAskUser {
		return
	}
	s.chats.Emit(ctx, q.ChatID, protocol.AgentChatEvent{
		Kind:        protocol.EventElicitationOK,
		Elicitation: &protocol.AgentElicitation{ID: ElicitationID(q.ID), Kind: protocol.ElicitQuestion, Title: q.Prompt, QuestionID: q.ID},
	}, hubchat.EmitOpts{})
}

// scheduleAnswerNotes delivers a chat's undelivered answers now if its engine turn is
// idle (as a turn); otherwise they go with its next prompt or when its turn ends.
func (s *Service) scheduleAnswerNotes(ctx context.Context, chatID string) {
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil || cs.QuestionID != "" || !s.chats.TurnIdle(cs) || !s.links.Linked(cs.WorkerID) {
		return
	}
	s.bg.Go(func(bctx context.Context) { s.deliverAnswerNotesTurn(bctx, chatID) })
}

// deliverAnswerNotesTurn starts a turn in a turn-idle chat carrying its undelivered answers.
func (s *Service) deliverAnswerNotesTurn(ctx context.Context, chatID string) {
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil || !s.chats.TurnIdle(cs) || !s.links.Linked(cs.WorkerID) {
		return
	}
	note := s.TakeAnswerNotes(ctx, chatID)
	if note == "" {
		return
	}
	dctx := cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "question", Confidence: store.ConfidenceCertain})
	if err := s.chats.Send(dctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: note}); err != nil {
		s.logger.Warn("answer note delivery failed", "chat_id", chatID, "err", err)
	}
}

// TakeAnswerNotes claims every undelivered answer of a chat and renders them as one
// "[Syre]" note ("" when there is none).
func (s *Service) TakeAnswerNotes(ctx context.Context, chatID string) string {
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, UndeliveredOnly: true, Statuses: []store.QuestionStatus{store.QuestionAnswered}, Limit: 20})
	if err != nil || len(qs) == 0 {
		return ""
	}
	sort.Slice(qs, func(i, j int) bool { return qs[i].CreatedAt.Before(qs[j].CreatedAt) })
	var lines []string
	for _, q := range qs {
		// ask_user and prose answers go as notes; an agent's own prompt (elicitation) only
		// takes its answer while it waits, so only a correction of one is told later.
		if q.Source == store.QuestionSourceElicitation && (q.Answer == nil || !q.Answer.Correction) {
			continue
		}
		cur, ok := s.claimDelivery(ctx, q.ID, store.DeliveryNote)
		if !ok {
			continue
		}
		lines = append(lines, answerNoteText(cur))
		s.broadcastQuestion(ctx, cur)
	}
	if len(lines) == 0 {
		return ""
	}
	return hubchat.NotePrefix + " " + strings.Join(lines, "\n"+hubchat.NotePrefix+" ")
}

// --- cancel / expire --------------------------------------------------------------------

// closeQuestion ends a pending question without an answer (cancelled or expired).
func (s *Service) closeQuestion(ctx context.Context, id string, status store.QuestionStatus, why string) {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || !q.Pending() {
		s.mu.Unlock()
		return
	}
	err = s.closeQuestionLocked(ctx, &q, status, why)
	s.mu.Unlock()
	if err != nil {
		return
	}
	s.afterQuestionClosed(ctx, q)
}

// closeQuestionLocked ends pending q without an answer and stores it: a pending
// delegation fails with why, a hold and the countdown end. Caller holds s.mu.
func (s *Service) closeQuestionLocked(ctx context.Context, q *store.Question, status store.QuestionStatus, why string) error {
	now := time.Now().UTC()
	q.Status = status
	q.SnoozedUntil = nil
	q.ClosedAt = &now
	if q.Delegation != nil {
		if q.Delegation.State == store.DelegationPending {
			q.Delegation.State, q.Delegation.Note = store.DelegationFailed, why
		}
		q.Delegation.HeldAt = nil
		q.Delegation.HeldRemainingMS = 0
	}
	s.stopDelegationTimer(q.ID)
	return s.store.UpdateQuestion(ctx, *q)
}

// afterQuestionClosed tells everyone a question closed without an answer: browsers, its
// inline card, a chat parked on it, and its side conversation.
func (s *Service) afterQuestionClosed(ctx context.Context, q store.Question) {
	s.broadcastQuestion(ctx, q)
	if isObservedQuestion(q) {
		s.settleObservedTaskIfDone(ctx, q.TaskID)
		s.discardThread(ctx, q.ID)
		return
	}
	s.resolveQuestionCard(ctx, q)
	if q.Source != store.QuestionSourceAskUser {
		s.settleParkedChatIfDone(ctx, q.ChatID)
	}
	s.discardThread(ctx, q.ID)
}

// EndChatQuestions handles a chat's pending questions when its pending tool calls are
// ended: cancelled (the user stopped the turn, the chat was deleted) or kept open as
// abandoned (the engine restarted), with the answer delivered as a note later.
func (s *Service) EndChatQuestions(ctx context.Context, chatID string, cancel bool, why string) {
	s.mu.Lock()
	s.forgetProseAwait("chat:" + chatID)
	s.mu.Unlock()
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}})
	if err != nil {
		return
	}
	for _, q := range qs {
		if cancel || q.Source == store.QuestionSourceElicitation {
			status := store.QuestionCanceled
			if !cancel {
				status = store.QuestionExpired
			}
			s.closeQuestion(ctx, q.ID, status, why)
			continue
		}
		if q.Source == store.QuestionSourceProse {
			continue
		}
		s.markAbandoned(ctx, q.ID)
	}
}

var syreIssueSIDRe = regexp.MustCompile(`(?i)\b(i[0-9a-hjkmnp-tv-z]{5,12})\b`)

// IsSettledIssueStatus reports whether an issue status is terminal/settled for the
// purpose of auto-expiring stale abandoned/prose questions.
func IsSettledIssueStatus(status store.IssueStatus) bool {
	switch status {
	case store.IssueStatusReview, store.IssueStatusDone, store.IssueStatusCanceled:
		return true
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusFailed:
		return false
	}
	return false
}

// questionIssueRefs returns the issue references q names in its refs (named) and the Syre
// issue IDs mentioned in its prompt/context/why_now/rationale (mentioned), de-duplicated and
// normalized so Syre IDs are lower-case. A mention may be an ordinary word that happens to
// look like an ID; callers ignore mentions that name no issue.
func questionIssueRefs(q store.Question) (named, mentioned []string) {
	seen := map[string]bool{}
	add := func(out *[]string, ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return
		}
		norm := ids.Normalize(ref)
		if seen[norm] {
			return
		}
		seen[norm] = true
		*out = append(*out, norm)
	}
	for _, r := range q.Refs {
		if r.Kind == "issue" {
			add(&named, r.Ref)
		}
	}
	for _, text := range []string{q.Prompt, q.Context, q.WhyNow, q.Rationale} {
		for _, m := range syreIssueSIDRe.FindAllStringSubmatch(text, -1) {
			add(&mentioned, m[1])
		}
	}
	return named, mentioned
}

// ExpireSettledIssueQuestions auto-expires open abandoned or prose questions when all
// issues they reference have moved to settled states (review, done, canceled).
func (s *Service) ExpireSettledIssueQuestions(ctx context.Context, settled store.Issue) {
	if s == nil || s.store == nil || !IsSettledIssueStatus(settled.Status) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithoutCancel(ctx)
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    500,
	})
	if err != nil || len(qs) == 0 {
		return
	}
	settledSID := ids.Normalize(settled.SID)
	for _, q := range qs {
		if !q.Pending() || (!q.Abandoned && q.Source != store.QuestionSourceProse) {
			continue
		}
		named, mentioned := questionIssueRefs(q)
		if len(named)+len(mentioned) == 0 {
			continue
		}
		matchesSettled := false
		allSettled := true
		for i, ref := range append(named, mentioned...) {
			if ref == settled.ID || (settledSID != "" && ref == settledSID) {
				matchesSettled = true
				continue
			}
			id, err := s.store.ResolveID(ctx, ids.Issue, ref)
			if err != nil && i >= len(named) {
				continue // a mention that names no issue ("inspect") is just a word
			}
			if id == settled.ID {
				matchesSettled = true
				continue
			}
			tk, err := s.store.GetIssue(ctx, id)
			if err != nil || !IsSettledIssueStatus(tk.Status) {
				allSettled = false
				break
			}
		}
		if matchesSettled && allSettled {
			s.closeQuestion(ctx, q.ID, store.QuestionExpired, "referenced issues settled")
		}
	}
}

// --- worker elicitations ----------------------------------------------------------------

// ForElicitation mirrors an agent's own question or permission prompt as a
// question (so it is in the fleet queue and shown through the same card) and returns
// its id. Replays of the same elicitation reuse the question.
func (s *Service) ForElicitation(ctx context.Context, cs store.ChatSession, el *protocol.AgentElicitation) string {
	if el == nil || el.ID == "" || (el.Kind != protocol.ElicitQuestion && el.Kind != protocol.ElicitPermission) {
		return ""
	}
	ctx = context.WithoutCancel(ctx)
	if el.Kind == protocol.ElicitPermission {
		protocol.NormalizePermission(el)
	}
	q := store.Question{
		ChatID: cs.ID, WorkerID: cs.WorkerID, Agent: cs.Agent, AccountID: cs.AccountID,
		Source: store.QuestionSourceElicitation, ElicitationID: el.ID, Prompt: strings.TrimSpace(el.Title),
		AllowText: el.AllowText, Kind: store.QuestionKindQuestion,
	}
	if q.Prompt == "" {
		q.Prompt = "The agent needs a decision"
	}
	if el.Kind == protocol.ElicitPermission {
		q.Kind, q.Category = store.QuestionKindPermission, "permission"
		q.HardStop = el.HardStop
		q.HardStopReason = strings.TrimSpace(el.HardStopReason)
		q.Permission = toStorePermission(el.Permission)
	} else {
		q.Context = el.Detail
	}
	for _, o := range el.Options {
		q.Options = append(q.Options, store.QuestionOption{ID: o.ID, Label: o.Label, Kind: o.Kind, Consequence: o.Consequence})
	}
	// Read before taking the hub-wide questions lock, which only covers the replay check
	// and the insert.
	q.Blocks = s.derivedBlocks(ctx, cs)
	q.Refs = s.Refs(ctx, q.Prompt, q.Context)
	q.GroupKey = questionGroupKey(q, cs)
	s.mu.Lock()
	existing, _ := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: cs.ID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	for _, e := range existing {
		if e.ElicitationID == el.ID {
			s.mu.Unlock()
			return e.ID
		}
	}
	created, err := s.store.CreateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		s.logger.Warn("store question failed", "chat_id", cs.ID, "err", err)
		return ""
	}
	// The call the user allowed on the session's own prompt before it was adopted: answered
	// here, once, in place of the permission mode's handling.
	if s.allowPreapproved(ctx, cs, created) {
		return created.ID
	}
	s.AfterCreated(created)
	return created.ID
}

func agentLabel(cs store.ChatSession) string {
	if cs.Agent != "" {
		return textutil.Capitalize(cs.Agent)
	}
	return "The agent"
}

func toStorePermission(p *protocol.AgentPermission) *store.QuestionPermission {
	if p == nil {
		return nil
	}
	return &store.QuestionPermission{
		Action:  p.Action,
		Summary: p.Summary,
		Command: p.Command,
		Paths:   p.Paths,
		URL:     p.URL,
		Tool:    p.Tool,
		Cwd:     p.Cwd,
		Note:    p.Note,
		Raw:     p.Raw,
	}
}

// OnElicitationResolved closes the question of a worker elicitation that ended without
// a Syre answer (answered in the agent, or its turn ended).
func (s *Service) OnElicitationResolved(ctx context.Context, chatID, elicitationID string) {
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Source == store.QuestionSourceElicitation && q.ElicitationID == elicitationID {
			s.closeQuestion(ctx, q.ID, store.QuestionExpired, "the agent no longer needs an answer")
		}
	}
}

// ExpireElicitationQuestions closes a chat's pending worker-elicitation questions when its
// turn ended (the agent's prompt is gone).
func (s *Service) ExpireElicitationQuestions(ctx context.Context, chatID string) {
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Source == store.QuestionSourceElicitation {
			s.closeQuestion(ctx, q.ID, store.QuestionExpired, "the agent's turn ended")
		}
	}
}

// PendingChatQuestion returns the newest open/delegated question for chatID, if any.
// Safe to call while holding the chat's rt.mu.
func (s *Service) PendingChatQuestion(ctx context.Context, chatID string) (store.Question, bool) {
	if s == nil || s.store == nil || chatID == "" {
		return store.Question{}, false
	}
	qs, err := s.store.ListQuestions(context.WithoutCancel(ctx), store.QuestionFilter{
		ChatID:   chatID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    1,
	})
	if err != nil || len(qs) == 0 {
		return store.Question{}, false
	}
	return qs[0], true
}

// HasPending reports whether chatID has any open/delegated question
// (ask_user, prose, or worker elicitation/permission).
func (s *Service) HasPending(ctx context.Context, chatID string) bool {
	_, ok := s.PendingChatQuestion(ctx, chatID)
	return ok
}

// HasPendingHubQuestion reports whether chatID has any open/delegated hub-owned
// question (ask_user or prose) that survives a worker disconnect/reconnect.
func (s *Service) HasPendingHubQuestion(ctx context.Context, chatID string) bool {
	if s == nil || s.store == nil || chatID == "" {
		return false
	}
	qs, err := s.store.ListQuestions(context.WithoutCancel(ctx), store.QuestionFilter{
		ChatID:   chatID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	})
	if err != nil {
		return false
	}
	for _, q := range qs {
		if q.Source == store.QuestionSourceAskUser || q.Source == store.QuestionSourceProse {
			return true
		}
	}
	return false
}

// SetAskingActivity sets a chat's activity to ActivityAsking for an open question.
func (s *Service) SetAskingActivity(cs store.ChatSession, q store.Question) {
	tool := ""
	if q.Source == store.QuestionSourceAskUser {
		tool = "ask_user"
	}
	s.activity.Set(protocol.SessionActivity{
		ChatID:   cs.ID,
		WorkerID: cs.WorkerID,
		State:    protocol.ActivityAsking,
		Tool:     tool,
		Label:    textutil.Clip(q.Prompt, 160),
		Source:   protocol.ActivitySourceHub,
	})
}

// markChatWaitingForQuestion transitions an idle/done chat into awaiting_decision and
// ActivityAsking when a post-turn question (such as a prose question) is created.
func (s *Service) markChatWaitingForQuestion(ctx context.Context, q store.Question) {
	if q.ChatID == "" || !q.Pending() {
		return
	}
	ctx = context.WithoutCancel(ctx)
	var cs store.ChatSession
	var before protocol.ChatStatus
	parked, found := false, false
	s.chats.Runtime(q.ChatID).Locked(func(RuntimeState) {
		cur, err := s.store.GetChatSession(ctx, q.ChatID)
		if err != nil || cur.QuestionID != "" {
			return
		}
		cs, found = cur, true
		if cs.Status == protocol.ChatStatusDone || cs.Status == protocol.ChatStatusIdle {
			before = cs.Status
			cs.Status = protocol.ChatStatusAwaitingDecision
			if err := s.store.UpdateChatSession(ctx, cs); err != nil {
				found = false
				return
			}
			parked = true
		}
	})
	switch {
	case parked:
		s.updates.Broadcast(protocol.FleetKindChatSession, cs)
		s.chats.RecordTransition(ctx, cs, before, store.Cause{Actor: store.ActorAgent, Source: "question", Confidence: store.ConfidenceCertain})
		s.SetAskingActivity(cs, q)
	case found && cs.Status == protocol.ChatStatusAwaitingDecision:
		s.SetAskingActivity(cs, q)
	}
}

// settleParkedChatIfDone transitions a parked awaiting_decision chat back to done (and
// ActivityDone) once its last pending question is closed and no engine turn is running.
func (s *Service) settleParkedChatIfDone(ctx context.Context, chatID string) {
	if chatID == "" || s.HasPending(ctx, chatID) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	var cs store.ChatSession
	var before protocol.ChatStatus
	settled := false
	s.chats.Runtime(chatID).Locked(func(st RuntimeState) {
		if st.Busy || len(st.Asks) > 0 {
			return
		}
		cur, err := s.store.GetChatSession(ctx, chatID)
		if err != nil || cur.Status != protocol.ChatStatusAwaitingDecision {
			return
		}
		cs, before = cur, cur.Status
		cs.Status = protocol.ChatStatusDone
		settled = s.store.UpdateChatSession(ctx, cs) == nil
	})
	if !settled {
		return
	}
	s.updates.Broadcast(protocol.FleetKindChatSession, cs)
	if cs.QuestionID == "" {
		s.chats.RecordTransition(ctx, cs, before, cause.From(ctx))
	}
	s.activity.Set(protocol.SessionActivity{
		ChatID:   cs.ID,
		WorkerID: cs.WorkerID,
		State:    protocol.ActivityDone,
		Source:   protocol.ActivitySourceHub,
	})
}

// OnChatIdle runs when a chat's turn ended: undelivered answers go to it as a turn, and
// for orchestrator chats, delegated questions are handed over (or handed back).
func (s *Service) OnChatIdle(cs store.ChatSession) {
	if cs.QuestionID != "" || cs.Backend != store.ChatBackendAgent {
		return
	}
	s.bg.Go(func(ctx context.Context) {
		if cs.Status != protocol.ChatStatusAwaitingDecision {
			s.ExpireElicitationQuestions(ctx, cs.ID)
		}
		if cs.FleetTools && cs.Status.Idle() {
			s.OrchestratorIdle(ctx, cs)
		}
		s.deliverAnswerNotesTurn(ctx, cs.ID)
		s.work.FlushDecompositionChecks(ctx, cs.ID)
	})
}

// --- snooze -----------------------------------------------------------------------------

// Snooze moves a question down the queue until a time (it stays open).
func (s *Service) Snooze(ctx context.Context, id string, d time.Duration) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err == nil && !q.Pending() {
		err = ErrClosed
	}
	if err == nil {
		if d <= 0 {
			q.SnoozedUntil = nil
		} else {
			until := time.Now().UTC().Add(d)
			q.SnoozedUntil = &until
		}
		err = s.store.UpdateQuestion(ctx, q)
	}
	s.mu.Unlock()
	if err == nil {
		s.broadcastQuestion(ctx, q)
	}
	return q, err
}

// Snoozed questions also come back early when the asking session has new activity
// (SYR-PD03J). What counts, so that the asking turn's own streaming never undoes a
// snooze:
//   - a new turn in the asking chat (its status leaves an idle state: idle, done,
//     failed, cancelled), whoever started it;
//   - the asking chat starts waiting on the user (its status changes into awaiting_decision),
//     unless it is the snoozed question's own prompt being shown again;
//   - a new question from the asking chat, or a re-ask of the snoozed question;
//   - a comment on the asking chat's issue.
// Messages, tool calls, thoughts and usage within the turn don't count, nor does the
// asking turn ending (the agent is still waiting on the same question).

// IsSnoozed reports whether q is pending and snoozed past now.
func IsSnoozed(q store.Question, now time.Time) bool {
	return q.Pending() && q.SnoozedUntil != nil && q.SnoozedUntil.After(now)
}

// wakeSnoozedLocked clears the snooze of chatID's snoozed pending questions (except
// skipID) and returns the woken ones; the caller holds s.mu and broadcasts.
func (s *Service) wakeSnoozedLocked(ctx context.Context, chatID, skipID, why string) []store.Question {
	if chatID == "" {
		return nil
	}
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return nil
	}
	now := time.Now().UTC()
	var woken []store.Question
	for _, q := range qs {
		if q.ID == skipID || !IsSnoozed(q, now) {
			continue
		}
		q.SnoozedUntil = nil
		if err := s.store.UpdateQuestion(ctx, q); err != nil {
			s.logger.Warn("wake snoozed question failed", "question", q.SID, "err", err)
			continue
		}
		s.logger.Info("snoozed question woken", "question", q.SID, "chat_id", chatID, "why", why)
		woken = append(woken, q)
	}
	return woken
}

// wakeSnoozed is wakeSnoozedLocked that takes the lock and broadcasts the woken questions.
func (s *Service) wakeSnoozed(ctx context.Context, chatID, skipID, why string) {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	woken := s.wakeSnoozedLocked(ctx, chatID, skipID, why)
	s.mu.Unlock()
	for _, q := range woken {
		s.broadcastQuestion(ctx, q)
	}
}

// snoozeWakeOnTransition reports whether a chat status change (or a new engine turn
// starting from a parked awaiting_decision session) is activity that wakes the chat's snoozed
// questions, and which question's own prompt it is (not a wake for that one).
func snoozeWakeOnTransition(before, after protocol.ChatStatus, ev protocol.AgentChatEvent, turnStarted bool) (why, skipElicitation string, ok bool) {
	switch {
	case after == protocol.ChatStatusAwaitingDecision && before != protocol.ChatStatusAwaitingDecision:
		if ev.Elicitation != nil {
			skipElicitation = ev.Elicitation.ID
		}
		return "the session waits on the user", skipElicitation, true
	case (before.Idle() || turnStarted) && !after.Idle() && after != protocol.ChatStatusStarting && after != protocol.ChatStatusSuspended && after != protocol.ChatStatusAwaitingDecision:
		return "a new turn started", "", true
	}
	return "", "", false
}

// OnChatTransition wakes a chat's snoozed questions after a status change or new
// turn that counts as new activity (see above). The caller holds the chat lock (allowed
// before s.mu); it runs inline so a snooze set after the activity is never undone by it.
func (s *Service) OnChatTransition(ctx context.Context, cs store.ChatSession, before protocol.ChatStatus, ev protocol.AgentChatEvent, turnStarted bool) {
	if cs.QuestionID != "" {
		return // a side conversation's hidden chat
	}
	why, skipEl, ok := snoozeWakeOnTransition(before, cs.Status, ev, turnStarted)
	if !ok {
		return
	}
	skip := ""
	if id, isQ := strings.CutPrefix(skipEl, "q-"); isQ {
		skip = id
	} else if skipEl != "" {
		skip = s.ForChatElicitation(ctx, cs.ID, skipEl)
	}
	s.wakeSnoozed(ctx, cs.ID, skip, why)
}

// IssueCommented wakes the snoozed questions of the chats working issueID.
func (s *Service) IssueCommented(ctx context.Context, issueID string) {
	if issueID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}, Limit: 500})
	if err != nil {
		return
	}
	now := time.Now()
	chats := map[string]bool{}
	for _, q := range qs {
		if !IsSnoozed(q, now) || chats[q.ChatID] {
			continue
		}
		if cs, err := s.store.GetChatSession(ctx, q.ChatID); err == nil && cs.IssueID == issueID {
			chats[q.ChatID] = true
			s.wakeSnoozed(ctx, q.ChatID, "", "a comment on its issue")
		}
	}
}

// --- views and queue order --------------------------------------------------------------

// View is a question with what the UI shows around it.
type View struct {
	store.Question
	TurnID string `json:"turn_id,omitempty"` // prose questions: turn that ended with the question
	// ProseRule and ProseShape say how a prose question was read (ParseProseCategory):
	// the detector rule that found it and the kind of answer it wants.
	ProseRule  ProseRule  `json:"prose_rule,omitempty"`
	ProseShape ProseShape `json:"prose_shape,omitempty"`
	// ProseStakes says how much rides on a prose question's answer; ProseShapeSource who
	// gave it its shape (the detector's rules, the classifier, or both agreeing).
	ProseStakes      ProseStakes             `json:"prose_stakes,omitempty"`
	ProseShapeSource ProseShapeSource        `json:"prose_shape_source,omitempty"`
	ChatSID          string                  `json:"chat_sid,omitempty"`
	ChatTitle        string                  `json:"chat_title,omitempty"`
	TaskSID          string                  `json:"task_sid,omitempty"`
	TaskTitle        string                  `json:"task_title,omitempty"`
	Observed         bool                    `json:"observed,omitzero"`         // true when attached to an unadopted observed external session
	ObservedClient   string                  `json:"observed_client,omitempty"` // client app for observed sessions (e.g. "vscode-agent-host")
	AdoptEligible    bool                    `json:"adopt_eligible,omitzero"`   // true when the observed session's agent can be adopted into Syre
	IssueID          string                  `json:"issue_id,omitempty"`
	IssueSID         string                  `json:"issue_sid,omitempty"`
	ProjectID        string                  `json:"project_id,omitempty"`
	ProjectName      string                  `json:"project_name,omitempty"`
	MachineName      string                  `json:"machine_name,omitempty"`
	AccountLabel     string                  `json:"account_label,omitempty"`
	Orchestrator     bool                    `json:"orchestrator,omitzero"` // asked by an orchestrator chat
	GroupLabel       string                  `json:"group_label,omitempty"`
	Messages         []store.QuestionMessage `json:"messages"`
	// ThreadAccountLabel/ThreadMachineName say where the side conversation runs.
	ThreadAccountLabel string `json:"thread_account_label,omitempty"`
	ThreadMachineName  string `json:"thread_machine_name,omitempty"`
}

// ViewContext caches lookups while building many views.
type ViewContext struct {
	s        *Service
	chats    map[string]*store.ChatSession
	tasks    map[string]*store.Task
	workers  map[string]string
	accounts map[string]string // worker/account -> label
	loaded   bool
}

// NewViewContext is an empty lookup cache for building views.
func (s *Service) NewViewContext() *ViewContext {
	return &ViewContext{s: s, chats: map[string]*store.ChatSession{}, tasks: map[string]*store.Task{}, workers: map[string]string{}, accounts: map[string]string{}}
}

// Load reads the machines and accounts once.
func (v *ViewContext) Load(ctx context.Context) {
	if v.loaded {
		return
	}
	v.loaded = true
	if ws, err := v.s.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			v.workers[w.ID] = w.Name
		}
	}
	for _, a := range v.s.accounts.Fleet(ctx) {
		v.accounts[a.ID] = textutil.FirstNonBlank(a.Label, a.ID)
	}
}

// Chat is chat id (nil when it does not exist), read once.
func (v *ViewContext) Chat(ctx context.Context, id string) *store.ChatSession {
	if id == "" {
		return nil
	}
	if cs, ok := v.chats[id]; ok {
		return cs
	}
	var out *store.ChatSession
	if cs, err := v.s.store.GetChatSession(ctx, id); err == nil {
		out = &cs
	}
	v.chats[id] = out
	return out
}

// Task is task id (nil when it does not exist), read once.
func (v *ViewContext) Task(ctx context.Context, id string) *store.Task {
	if id == "" {
		return nil
	}
	if t, ok := v.tasks[id]; ok {
		return t
	}
	var out *store.Task
	if t, err := v.s.store.GetTask(ctx, id); err == nil {
		out = &t
	}
	v.tasks[id] = out
	return out
}

// MachineName is the name of machine id ("" when unknown); Load first.
func (v *ViewContext) MachineName(id string) string { return v.workers[id] }

func (v *ViewContext) accountLabel(accountID, agent string) string {
	if l := v.accounts[accountID]; l != "" {
		return l
	}
	return textutil.FirstNonBlank(accountID, agent)
}

func (s *Service) View(ctx context.Context, v *ViewContext, q store.Question, withMessages bool) View {
	v.Load(ctx)
	out := View{Question: q, MachineName: v.workers[q.WorkerID], Messages: []store.QuestionMessage{}}
	if q.Source == store.QuestionSourceProse {
		r, _ := ParseProseCategory(q.Category)
		out.ProseRule, out.ProseShape, out.ProseStakes, out.ProseShapeSource = r.Rule, r.Shape, r.Stakes, r.Source
	}
	out.AccountLabel = v.accountLabel(q.AccountID, q.Agent)
	if cs := v.Chat(ctx, q.ChatID); cs != nil {
		out.ChatSID, out.ChatTitle, out.Orchestrator = cs.SID, cs.Title, cs.FleetTools
		if cs.IssueID != "" {
			out.IssueID = cs.IssueID
		}
	} else if t := v.Task(ctx, q.TaskID); t != nil {
		out.TaskSID = t.SID
		out.TaskTitle = textutil.FirstNonBlank(t.Title, textutil.FirstLine(t.Prompt))
		if t.Origin == protocol.TaskOriginExternal {
			out.Observed = true
			out.ObservedClient = t.Client
			ok, _ := protocol.AdoptEligibleAgent(t.Agent)
			out.AdoptEligible = ok
		}
	}
	if projID, tk := s.projectForQuestion(ctx, q); projID != "" || tk != nil {
		if tk != nil {
			out.IssueID, out.IssueSID = tk.ID, tk.SID
		}
		if projID != "" {
			out.ProjectID = projID
			if p, err := s.store.GetProject(ctx, projID); err == nil {
				out.ProjectName = p.Name
			}
		}
	}
	// A prose question raised while its session was observed is keyed by its reply, not by
	// a turn of the chat it was adopted into.
	if turn, ok := strings.CutPrefix(q.ElicitationID, proseTurnPrefix); ok && q.Source == store.QuestionSourceProse {
		out.TurnID = turn
	}
	out.GroupLabel = textutil.FirstNonBlank(out.ChatTitle, out.TaskTitle)
	for _, r := range q.Refs {
		if r.Kind == "issue" && "issue:"+r.Ref == q.GroupKey {
			out.GroupLabel = r.Ref
			if r.Title != "" {
				out.GroupLabel += " " + r.Title
			}
		}
	}
	if q.Thread != nil {
		out.ThreadAccountLabel = v.accountLabel(q.Thread.AccountID, q.Thread.Agent)
		out.ThreadMachineName = v.workers[q.Thread.WorkerID]
	}
	if withMessages {
		if msgs, err := s.store.ListQuestionMessages(ctx, q.ID); err == nil && msgs != nil {
			out.Messages = msgs
		}
	}
	return out
}

// activeCountdownDeadline returns the active unheld DeliverAt deadline for q, if any.
func activeCountdownDeadline(q store.Question) (time.Time, bool) {
	if !q.Pending() || q.HardStop || q.Delegation == nil {
		return time.Time{}, false
	}
	if q.Delegation.State != store.DelegationDecided || q.Delegation.HeldAt != nil {
		return time.Time{}, false
	}
	if q.Delegation.DeliverAt == nil || q.Delegation.DeliverAt.IsZero() {
		return time.Time{}, false
	}
	return *q.Delegation.DeliverAt, true
}

func impactRank(impact string) int {
	switch strings.ToLower(strings.TrimSpace(impact)) {
	case store.QuestionImpactHigh:
		return 2
	case store.QuestionImpactLow:
		return 0
	default:
		return 1 // "" and "medium"
	}
}

func reversibilityRank(reversibility string) int {
	if strings.EqualFold(strings.TrimSpace(reversibility), store.QuestionReversibilityHardToReverse) {
		return 1
	}
	return 0
}

func questionWaitTime(q store.Question) time.Time {
	if !q.BlockedSince.IsZero() {
		return q.BlockedSince
	}
	return q.CreatedAt
}

// sortQueue orders pending questions deterministically (docs/design/autopilot-plan.md §3.3):
//  0. Active pending before snoozed pending before closed (closed newest first).
//  1. Imminent auto-action countdown (active unheld DeliverAt first, soonest expiry first).
//  2. Downstream blast radius (len(Blocks) descending).
//  3. Impact & reversibility (high > medium > low, then hard_to_reverse > reversible).
//  4. Wait age (BlockedSince / CreatedAt oldest first).
//  5. ID ascending (stable deterministic tie-breaker).
func sortQueue(views []View, now time.Time) {
	bucket := func(q View) int {
		switch {
		case !q.Pending():
			return 2
		case q.SnoozedUntil != nil && q.SnoozedUntil.After(now):
			return 1
		}
		return 0
	}
	sort.SliceStable(views, func(i, j int) bool {
		a, b := views[i], views[j]
		ba, bb := bucket(a), bucket(b)
		if ba != bb {
			return ba < bb
		}
		if ba == 2 {
			if !a.UpdatedAt.Equal(b.UpdatedAt) {
				return a.UpdatedAt.After(b.UpdatedAt)
			}
			return a.ID < b.ID
		}
		// Tier 1: Imminent auto-action countdown (active unheld DeliverAt, soonest first).
		da, oka := activeCountdownDeadline(a.Question)
		db, okb := activeCountdownDeadline(b.Question)
		if oka != okb {
			return oka
		}
		if oka && !da.Equal(db) {
			return da.Before(db)
		}
		// Tier 2: Downstream blast radius (len(Blocks) descending).
		if len(a.Blocks) != len(b.Blocks) {
			return len(a.Blocks) > len(b.Blocks)
		}
		// Tier 3: Impact & reversibility (high > medium > low, hard_to_reverse > reversible).
		if ia, ib := impactRank(a.Question.Impact), impactRank(b.Question.Impact); ia != ib {
			return ia > ib
		}
		if ra, rb := reversibilityRank(a.Reversibility), reversibilityRank(b.Reversibility); ra != rb {
			return ra > rb
		}
		// Tier 4: Wait age (oldest first).
		ta, tb := questionWaitTime(a.Question), questionWaitTime(b.Question)
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
		return a.ID < b.ID
	})
}

// broadcastQuestion pushes a question (with its side conversation) to every browser.
func (s *Service) broadcastQuestion(ctx context.Context, q store.Question) {
	s.updates.Broadcast(protocol.FleetKindQuestion, s.View(ctx, s.NewViewContext(), q, true))
}

// ForChatElicitation returns the question shown by a chat elicitation ("" if none).
func (s *Service) ForChatElicitation(ctx context.Context, chatID, elicitationID string) string {
	if id, ok := strings.CutPrefix(elicitationID, "q-"); ok {
		if q, err := s.store.GetQuestion(ctx, id); err == nil && q.ChatID == chatID {
			return q.ID
		}
	}
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 50})
	if err != nil {
		return ""
	}
	for _, q := range qs {
		if q.Source == store.QuestionSourceProse {
			continue
		}
		if q.ElicitationID == elicitationID && q.ElicitationID != "" {
			return q.ID
		}
	}
	return ""
}

// PendingQuestions returns the open or delegated questions of a chat.
func (s *Service) PendingQuestions(ctx context.Context, chatID string) []store.Question {
	qs, _ := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}})
	return qs
}
