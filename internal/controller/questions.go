package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// questionPart is the Hub state of the question queue.
type questionPart struct {
	// questions is the question queue's in-memory state.
	questions questionState
	// startOrchestratorChat creates an Orchestrator chat (the Server's createChat) for a
	// delegated question no live Orchestrator chat can take; nil fails the delegation.
	startOrchestratorChat func(ctx context.Context) (store.ChatSession, error)
	// delegationTargetMu serializes delegationTarget, so concurrent delegations with no
	// chat to take them share the one it starts.
	delegationTargetMu sync.Mutex
	// AskUserTimeout bounds how long the ask_user MCP tool waits (default 30m).
	AskUserTimeout time.Duration
	// KaPath is the ka CLI used to resolve issue references ("" = ka on PATH).
	KaPath string
	// kaShowFn and ghPRFn replace ka/gh in tests.
	kaShowFn func(ctx context.Context, id string) ([]byte, error)
	ghPRFn   func(ctx context.Context, repo, number string) ([]byte, error)
}

// init creates the question queue's state and registers the question tools of a chat's
// MCP server: ask_user, and for an Orchestrator chat the delegated-question tools.
func (p *questionPart) init(h *Hub) {
	p.questions.init()
	h.addChatTools(h.addQuestionChatTools)
}

// addQuestionChatTools registers ask_user on a chat's MCP server and, for an
// Orchestrator chat, answer_question and escalate_to_human.
func (h *Hub) addQuestionChatTools(srv *mcp.Server, c chatMCPContext) {
	chatID := c.cs.ID
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ask_user",
		Description: askUserDescription,
		InputSchema: askUserSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in askUserInput) (*mcp.CallToolResult, any, error) {
		ans, err := h.askUser(ctx, chatID, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ans}}}, nil, nil
	})
	if !c.cs.FleetTools {
		return
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "answer_question",
		Description: "Decide a question the user delegated to you: an option (label or 1-based number) or text, and a rationale the user sees. " +
			"Only for questions Syre handed to you.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in answerQuestionInput) (*mcp.CallToolResult, any, error) {
		res, err := h.decideDelegated(ctx, chatID, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "escalate_to_human",
		Description: "Hand a delegated question back to the user when uncertain instead of guessing.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in escalateQuestionInput) (*mcp.CallToolResult, any, error) {
		res, err := h.escalateDelegated(ctx, chatID, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res}}}, nil, nil
	})
}

// stop stops any pending delegation timers so they cannot fire after Shutdown.
func (*questionPart) stop(h *Hub) { h.stopAllDelegationTimers() }

// Questions (PRD §5.8b). Every question an agent asks — Syre's ask_user tool and the
// agents' own question and permission prompts — becomes a persistent hub object in one
// fleet-wide queue, sorted by blocking impact then age. A question stays open until it is
// answered: reloads, side conversations and abandoned tool calls don't dismiss it.
//
// ask_user is validated (context, why_now, per-option consequences, rationale for a
// recommendation); under-specified calls are sent back to the agent with what to add.
// The answer goes back to the agent's pending tool call; if the agent's MCP client gave
// up waiting, it is delivered as a "[Syre]" note before (or as) its next turn.

// questionState is the hub's in-memory question state.
type questionState struct {
	// mu serializes read-modify-write of question rows. Lock order: a chat's rt.mu may be
	// held when taking mu (hooks inside emitChatEvent), never the reverse.
	mu sync.Mutex
	// threadText: hidden side-conversation chat id -> the answerer's messages of the
	// running turn.
	threadText map[string][]threadMsg
	// summaryWaiters: hidden chat id -> waiter for the summary turn's text.
	summaryWaiters map[string]chan string
	// timers for decided delegations (question id -> timer).
	timers map[string]*time.Timer
	// reverting: question id -> a checkpoint revert is in flight (one at a time).
	reverting map[string]bool
	// closed is set by Hub.Shutdown so no new delegation timers are armed.
	closed bool
	// autoPermTimeoutOverride overrides the Auto-mode permission countdown duration in tests
	// (only when AutoPermissionTimeoutSeconds > 0).
	autoPermTimeoutOverride time.Duration
	// refCache caches resolved references briefly.
	refCache map[string]refCacheEntry
}

func (qs *questionState) init() {
	if qs.threadText == nil {
		qs.threadText = map[string][]threadMsg{}
		qs.summaryWaiters = map[string]chan string{}
		qs.timers = map[string]*time.Timer{}
		qs.reverting = map[string]bool{}
		qs.refCache = map[string]refCacheEntry{}
	}
}

// questionElicitationID is the chat elicitation id showing question id inline.
func questionElicitationID(questionID string) string { return "q-" + questionID }

// --- ask_user input and validation ------------------------------------------------------

// askOption is one ask_user option. A bare string is accepted (as the label) so the
// validation can say exactly what is missing instead of failing on the schema.
type askOption struct {
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

func (o *askOption) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*o = askOption{Label: s}
		return nil
	}
	type plain askOption
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*o = askOption(p)
	return nil
}

type askUserInput struct {
	Question      string      `json:"question"`
	Context       string      `json:"context,omitempty"`
	WhyNow        string      `json:"why_now,omitempty"`
	Options       []askOption `json:"options,omitempty"`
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
func normalizeAskInput(in askUserInput) askUserInput {
	in.Question = strings.TrimSpace(in.Question)
	in.Context = strings.TrimSpace(in.Context)
	in.WhyNow = strings.TrimSpace(in.WhyNow)
	in.Rationale = strings.TrimSpace(in.Rationale)
	in.Category = strings.ToLower(strings.TrimSpace(in.Category))
	in.Impact = strings.ToLower(strings.TrimSpace(in.Impact))
	in.Reversibility = strings.ToLower(strings.TrimSpace(in.Reversibility))
	opts := make([]askOption, 0, len(in.Options))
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
func validateAsk(in askUserInput) *askValidationError {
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
	case a.By.Actor == store.ActorSystem && q.Delegation != nil && q.Delegation.Source == QuestionAnswerSourceRecommendation:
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
			case QuestionAnswerSourceRecommendation:
				prev = fmt.Sprintf(" Syre had auto-answered %q;", textutil.FirstNonBlank(q.Delegation.Label, q.Delegation.Text))
			case QuestionAnswerSourceAutoPermission:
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
			if q.Delegation.Source == QuestionAnswerSourceRecommendation {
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

// askUser is the ask_user MCP tool: validate, create (or re-attach to) the question,
// show it in the chat and the queue, and wait for the answer. The returned error is a
// tool error the agent sees (under-specified question).
func (h *Hub) askUser(ctx context.Context, chatID string, raw askUserInput) (string, error) {
	text, _, err := h.askUserAnswer(ctx, chatID, raw)
	return text, err
}

// askUserAnswer is askUser that also returns the answer when the call got one.
func (h *Hub) askUserAnswer(ctx context.Context, chatID string, raw askUserInput) (string, *store.QuestionAnswer, error) {
	text, qid, err := h.askUserWait(ctx, chatID, raw)
	if err != nil || qid == "" {
		return text, nil, err
	}
	if q, err := h.store.GetQuestion(context.WithoutCancel(ctx), qid); err == nil && q.Status == store.QuestionAnswered && q.Answer != nil && q.Answer.DeliveredAt != nil && q.Answer.Delivery == store.DeliveryTool {
		return text, q.Answer, nil
	}
	return text, nil, nil
}

// askUserWait runs ask_user and returns the tool result text and, when the call ended
// with an answer, the question id.
func (h *Hub) askUserWait(ctx context.Context, chatID string, raw askUserInput) (string, string, error) {
	in := normalizeAskInput(raw)
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return "", "", errors.New("chat not found")
	}
	if verr := validateAsk(in); verr != nil {
		if err := h.store.AddQuestionReject(context.WithoutCancel(ctx), store.QuestionReject{
			ChatID: chatID, Agent: cs.Agent, Missing: strings.Join(verr.missing, ","),
		}); err != nil {
			h.logger.Warn("record question reject failed", "chat_id", chatID, "err", err)
		}
		return "", "", verr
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
	q, reused, err := h.createOrReuseQuestion(ctx, cs, q)
	if err != nil {
		return "", "", err
	}
	// An identical re-ask after the answer arrived but before it was delivered gets it now.
	if reused && q.Status == store.QuestionAnswered {
		if cur, ok := h.claimDelivery(ctx, q.ID, store.DeliveryTool); ok {
			return answerResultText(cur), q.ID, nil
		}
	}
	// Level 2 (full_autopilot) with recommendation-first commits immediately with zero
	// grace wait and never enters Needs You or shows an inline elicitation.
	if !reused && q.Status == store.QuestionOpen {
		if answered, ok := h.tryImmediateAutopilot(ctx, q, true); ok {
			h.goBackground(func(bctx context.Context) { h.enrichQuestion(bctx, answered.ID) })
			return answerResultText(answered), answered.ID, nil
		}
	}

	elID := questionElicitationID(q.ID)
	ask := &pendingAsk{answer: make(chan askAnswer, 1), questionID: q.ID}
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	if old := rt.asks[elID]; old != nil {
		// A previous call for the same card is superseded by this one.
		old.answer <- askAnswer{reason: "superseded"}
	}
	rt.asks[elID] = ask
	rt.mu.Unlock()
	silentAutopilot := false
	if !reused {
		level, _ := h.effectiveQuestionAutonomy(ctx, q)
		if level == store.QuestionAutonomyFullAutopilot {
			// Full autopilot falling back to orchestrator: transition to delegated before
			// broadcasting so the question never appears in Needs You.
			if _, derr := h.delegateQuestionWithLevel(cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}), q.ID, true, level); derr == nil {
				silentAutopilot = true
				h.goBackground(func(bctx context.Context) { h.enrichQuestion(bctx, q.ID) })
			}
		}
	}
	if !silentAutopilot {
		h.showQuestionInChat(ctx, q)
		// The hub knows best that the agent now waits for the user (its tool call shows as
		// running to the worker).
		h.setActivity(protocol.SessionActivity{ChatID: chatID, WorkerID: cs.WorkerID, State: protocol.ActivityAsking,
			Tool: "ask_user", Label: textutil.Clip(q.Prompt, 160), Source: protocol.ActivitySourceHub})
		if !reused {
			h.afterQuestionCreated(q)
		}
	}

	timer := time.NewTimer(h.askWait(cs.Agent))
	defer timer.Stop()
	var ans askAnswer
	received := false
	select {
	case ans = <-ask.answer:
		received = true
	case <-timer.C:
		ans = askAnswer{reason: "timeout"}
	case <-ctx.Done():
		ans = askAnswer{reason: "abandoned"}
	case <-h.ctx.Done():
		ans = askAnswer{reason: "shutdown"}
	}
	if !received {
		rt.mu.Lock()
		taken := rt.asks[elID] != ask
		if !taken {
			delete(rt.asks, elID)
		}
		rt.mu.Unlock()
		if taken {
			// Someone took this waiter out to answer it: whoever did sends exactly once,
			// so the answer is (about to be) in the channel.
			select {
			case a := <-ask.answer:
				ans = a
			case <-time.After(2 * time.Second):
			}
		}
	}
	if ans.final {
		return ans.text, q.ID, nil
	}
	switch ans.reason {
	case "superseded":
		return "This call was replaced by a newer identical question; the answer goes there.", "", nil
	case "cancelled":
		return "no answer: " + textutil.FirstNonBlank(ans.text, "the question was cancelled"), "", nil
	}
	// The agent stops waiting (timeout, its MCP client gave up, hub shutdown): the
	// question stays open, and an answer that arrived in the meantime is returned now.
	if cur, ok := h.claimDelivery(context.WithoutCancel(ctx), q.ID, store.DeliveryTool); ok {
		return answerResultText(cur), q.ID, nil
	}
	h.markAbandoned(context.WithoutCancel(ctx), q.ID)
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
func (h *Hub) askWait(agent string) time.Duration {
	t := h.askTimeout()
	if lim, ok := agentMCPCallLimits[agent]; ok && lim < t {
		return lim
	}
	return t
}

func (h *Hub) askTimeout() time.Duration {
	if h.AskUserTimeout > 0 {
		return h.AskUserTimeout
	}
	return defaultAskUserTimeout
}

// mcpToolTimeoutSeconds is the MCP tool-call timeout handed to managed agents: longer
// than the hub's own ask_user wait, so the hub always answers first.
func (h *Hub) mcpToolTimeoutSeconds() int {
	return int((h.askTimeout() + 10*time.Minute) / time.Second)
}

// createOrReuseQuestion stores q, or returns the open question of the same chat with the
// same prompt and options (re-asks map to the same card; blocked time keeps running).
func (h *Hub) createOrReuseQuestion(ctx context.Context, cs store.ChatSession, q store.Question) (store.Question, bool, error) {
	ctx = context.WithoutCancel(ctx)
	// What a new question carries is read before taking the hub-wide questions lock (it
	// depends only on the chat and the question).
	q.Rejections = h.recentRejects(ctx, cs.ID)
	q.Blocks = appendUniqueStrings(q.Blocks, h.derivedBlocks(ctx, cs)...)
	q.Refs = h.questionRefs(ctx, q.Prompt, q.Context, q.WhyNow, q.Rationale, strings.Join(optionLabels(q.Options), " "))
	q.GroupKey = questionGroupKey(q, cs)
	key := normalizedPrompt(q.Prompt, optionLabels(q.Options))

	h.questions.mu.Lock()
	existing, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: cs.ID, Limit: 50})
	if err != nil {
		h.questions.mu.Unlock()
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
		err := h.store.UpdateQuestion(ctx, e)
		h.questions.mu.Unlock()
		if err != nil {
			return e, false, err
		}
		h.broadcastQuestion(ctx, e)
		return e, true, nil
	}
	created, err := h.store.CreateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		return q, false, err
	}
	return created, false, nil
}

// recentRejects counts this chat's rejected attempts since its last question (15 min max).
func (h *Hub) recentRejects(ctx context.Context, chatID string) int {
	since := time.Now().Add(-15 * time.Minute)
	if qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 1}); err == nil && len(qs) > 0 && qs[0].CreatedAt.After(since) {
		since = qs[0].CreatedAt
	}
	rs, err := h.store.ListQuestionRejects(ctx, since)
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
func (h *Hub) derivedBlocks(ctx context.Context, cs store.ChatSession) []string {
	var out []string
	if cs.FleetTools {
		out = append(out, "the orchestrator (fleet coordination)")
	}
	if n := h.liveTasksOf(ctx, cs); n > 0 {
		out = append(out, fmt.Sprintf("%d live task(s) dispatched by %s", n, cs.SID))
	}
	if issueID := strings.TrimSpace(h.chatIssueID(ctx, cs)); issueID != "" {
		out = append(out, h.downstreamBlockedIssues(ctx, issueID)...)
	}
	return out
}

// downstreamBlockedIssues returns deterministically ordered "issue <SID>" labels for all
// non-terminal (not done/canceled) downstream issues transitively blocked by issueID.
func (h *Hub) downstreamBlockedIssues(ctx context.Context, issueID string) []string {
	root, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return nil
	}
	edges, err := h.store.ListIssueEdgesByProject(ctx, root.ProjectID)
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
			tk, err := h.store.GetIssue(ctx, nextID)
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
func (h *Hub) liveTasksOf(ctx context.Context, cs store.ChatSession) int {
	tasks, err := h.store.ListTasks(ctx, "", "", 500)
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
func (h *Hub) showQuestionInChat(ctx context.Context, q store.Question) {
	h.emitChatEvent(ctx, q.ChatID, protocol.AgentChatEvent{
		Kind: protocol.EventElicitation,
		Elicitation: &protocol.AgentElicitation{
			ID: questionElicitationID(q.ID), Kind: protocol.ElicitQuestion, Title: q.Prompt, Detail: questionDetail(q),
			Options: elicitationOptions(q), AllowText: q.AllowText, QuestionID: q.ID,
		},
	}, hubchat.EmitOpts{})
}

// afterQuestionCreated runs the asynchronous follow-ups of a new question: reference
// enrichment, autonomy rules (Level 1 auto_override, Level 2 full_autopilot), and the
// per-category auto-delegation rules. It never delays the question itself.
func (h *Hub) afterQuestionCreated(q store.Question) {
	ctx := context.WithoutCancel(h.ctx)
	// A new question from the session is new activity: its snoozed questions come back.
	h.wakeSnoozed(ctx, q.ChatID, q.ID, "a new question from the session")
	h.goBackground(func(ctx context.Context) {
		h.enrichQuestion(ctx, q.ID)
	})

	// Permission prompts are governed strictly by the session's permission mode
	// (Plan/Ask/Auto/Full Access), never by Decision Autopilot.
	if q.Kind == store.QuestionKindPermission {
		if !q.HardStop && h.tryAutoPermissionCountdown(ctx, q) {
			return
		}
		if cur, err := h.store.GetQuestion(ctx, q.ID); err == nil {
			h.broadcastQuestion(ctx, cur)
		}
		return
	}

	level, s := h.effectiveQuestionAutonomy(ctx, q)
	route := decisionRouteForQuestion(q, s)
	if q.Status == store.QuestionOpen && route != DecisionRouteHumanOnly && (level == store.QuestionAutonomyAutoOverride || level == store.QuestionAutonomyFullAutopilot) {
		grace := time.Duration(s.DelegationGraceSeconds) * time.Second
		if level == store.QuestionAutonomyFullAutopilot {
			grace = 0
		}
		if route == DecisionRouteLocalRecommendation {
			if _, ok := h.autoAnswerByRecommendation(ctx, q, level, grace, false); ok {
				return
			}
		}
		// Route to Orchestrator (explicitly routed to "orchestrator" or fallback when
		// "local_recommendation" has no recommendation). If no orchestrator is running,
		// falls through and stays open for the human.
		if _, err := h.delegateQuestionWithLevel(cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}), q.ID, true, level); err == nil {
			return
		} else {
			h.logger.Info("autonomy orchestrator routing skipped", "question", q.SID, "level", level, "route", route, "err", err)
		}
	}

	if cur, err := h.store.GetQuestion(ctx, q.ID); err == nil {
		h.broadcastQuestion(ctx, cur)
	}
	if h.autoDelegates(ctx, q) {
		h.goBackground(func(ctx context.Context) {
			if _, err := h.delegateQuestionWithLevel(cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "auto-delegate", Confidence: store.ConfidenceCertain}), q.ID, true, store.QuestionAutonomyAutoOverride); err != nil {
				h.logger.Info("auto-delegation skipped", "question", q.SID, "err", err)
			}
		})
	}
}

// markAbandoned records that the agent's tool call stopped waiting for a question.
func (h *Hub) markAbandoned(ctx context.Context, id string) {
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err == nil && q.Pending() && !q.Abandoned {
		q.Abandoned = true
		err = h.store.UpdateQuestion(ctx, q)
	}
	h.questions.mu.Unlock()
	if err == nil {
		h.broadcastQuestion(ctx, q)
	}
}

// claimDelivery marks an answered question's answer as delivered by `how`; false when
// there is no ready, undelivered answer (another path delivered it, or the summary is
// still being written).
func (h *Hub) claimDelivery(ctx context.Context, id, how string) (store.Question, bool) {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil || q.Status != store.QuestionAnswered || q.Answer == nil || q.Answer.DeliveredAt != nil || q.Answer.Preparing {
		return q, false
	}
	now := time.Now().UTC()
	q.Answer.Delivery, q.Answer.DeliveredAt = how, &now
	if q.Delegation != nil && q.Delegation.State == store.DelegationDecided && isAutoActor(q.Answer.By.Actor) {
		q.Delegation.State = store.DelegationDelivered
	}
	if err := h.store.UpdateQuestion(ctx, q); err != nil {
		return q, false
	}
	return q, true
}

// unclaimDelivery undoes claimDelivery(how) after the send it was claimed for failed, so
// the answer is delivered later (as a note) instead of shown delivered and lost.
func (h *Hub) unclaimDelivery(ctx context.Context, id, how string) (store.Question, bool) {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil || q.Answer == nil || q.Answer.DeliveredAt == nil || q.Answer.Delivery != how {
		return q, false
	}
	q.Answer.Delivery, q.Answer.DeliveredAt = "", nil
	if q.Delegation != nil && q.Delegation.State == store.DelegationDelivered && isAutoActor(q.Answer.By.Actor) {
		q.Delegation.State = store.DelegationDecided
	}
	if err := h.store.UpdateQuestion(ctx, q); err != nil {
		return q, false
	}
	return q, true
}

// --- answering --------------------------------------------------------------------------

// errQuestionClosed is returned when answering a question that no longer waits.
var errQuestionClosed = errors.New("this question is no longer open")

// questionAnswerInput is an answer from the UI, an operator, or the orchestrator.
type questionAnswerInput struct {
	OptionID string `json:"option_id,omitempty"`
	Text     string `json:"text,omitempty"`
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
// typed text where q takes it, or both.
func resolveAnswer(q store.Question, in questionAnswerInput) (*store.QuestionAnswer, error) {
	a := &store.QuestionAnswer{Text: strings.TrimSpace(in.Text)}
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

// answerQuestion records an answer with the cause in ctx and delivers it (after writing
// the side-conversation summary, when there was one). Answering a question the
// orchestrator already answered on the user's behalf is an override: a correction note.
func (h *Hub) answerQuestion(ctx context.Context, id string, in questionAnswerInput) (store.Question, error) {
	return h.answerQuestionIf(ctx, id, in, nil)
}

// answerQuestionIf is answerQuestion that answers only while still(q) holds, checked under
// the questions lock with the answer (nil: always): a caller that read the question
// earlier and dropped the lock (a fired countdown) re-checks it there.
func (h *Hub) answerQuestionIf(ctx context.Context, id string, in questionAnswerInput, still func(store.Question) bool) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	correction := false
	switch {
	case still != nil && !still(q):
		h.questions.mu.Unlock()
		return q, errQuestionClosed
	case q.Pending():
	case isAutoAnswered(q) && !isAutoActor(causedBy.Actor):
		// Overriding an automatic or orchestrator decision: before delivery it is simply
		// replaced; after, the agent gets a correction note.
		correction = q.Answer.DeliveredAt != nil
	default:
		h.questions.mu.Unlock()
		return q, errQuestionClosed
	}
	a, err := resolveAnswer(q, in)
	if err != nil {
		h.questions.mu.Unlock()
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
		h.stopDelegationTimer(q.ID)
	}
	needSummary := q.Thread != nil && !q.Thread.Discarded && h.threadHasUserMessages(ctx, q.ID)
	a.Preparing = needSummary
	q.Answer = a
	q.Status = store.QuestionAnswered
	q.SnoozedUntil = nil
	now := time.Now().UTC()
	q.ClosedAt = &now
	if err := h.store.UpdateQuestion(ctx, q); err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	h.questions.mu.Unlock()
	h.broadcastQuestion(ctx, q)
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "answered", Cause: causedBy, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("%s answered question %s (%s): %s", textutil.Capitalize(cause.DescribeActor(causedBy)), q.SID, textutil.Clip(q.Prompt, 120), answerChoiceText(a)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": q.SID, "option_id": a.OptionID, "clarified": needSummary}),
	})
	if needSummary {
		h.goBackground(func(bctx context.Context) {
			summary := h.threadSummary(bctx, q)
			h.questions.mu.Lock()
			cur, err := h.store.GetQuestion(bctx, q.ID)
			if err == nil && cur.Answer != nil {
				cur.Answer.Summary, cur.Answer.Preparing = summary, false
				err = h.store.UpdateQuestion(bctx, cur)
			}
			h.questions.mu.Unlock()
			if err == nil {
				h.broadcastQuestion(bctx, cur)
				h.deliverAnswer(bctx, cur)
			}
		})
		return q, nil
	}
	h.deliverAnswer(ctx, q)
	return h.questionByID(ctx, q.ID), nil
}

func (h *Hub) questionByID(ctx context.Context, id string) store.Question {
	q, _ := h.store.GetQuestion(ctx, id)
	return q
}

// deliverAnswer sends an answered question's answer to the agent: its own pending prompt
// (worker elicitations), its pending ask_user call, or a note before its next turn.
func (h *Hub) deliverAnswer(ctx context.Context, q store.Question) {
	ctx = context.WithoutCancel(ctx)
	defer h.discardThread(ctx, q.ID)
	if q.Answer == nil || q.Answer.Correction {
		h.scheduleAnswerNotes(ctx, q.ChatID)
		return
	}
	switch q.Source {
	case store.QuestionSourceElicitation:
		cs, err := h.store.GetChatSession(ctx, q.ChatID)
		if err != nil {
			return
		}
		wc := h.workerConnFor(cs.WorkerID)
		if wc == nil {
			h.logger.Warn("could not forward an answer to the worker: not connected", "question", q.SID)
			return
		}
		cur, ok := h.claimDelivery(ctx, q.ID, store.DeliveryWorker)
		if !ok {
			return
		}
		if !h.sendWorkerJSON(wc, protocol.MsgAgentChatRespond, protocol.AgentChatRespond{
			ChatID: cs.ID, ElicitationID: cur.ElicitationID, OptionID: cur.Answer.OptionID, Text: cur.Answer.Text,
		}) {
			h.logger.Warn("could not forward an answer to the worker", "question", cur.SID)
			h.unclaimDelivery(ctx, cur.ID, store.DeliveryWorker)
		}
		return
	case store.QuestionSourceProse:
		h.deliverProseAnswer(ctx, q)
		return
	}
	elID := questionElicitationID(q.ID)
	rt := h.chatRT(q.ChatID)
	rt.mu.Lock()
	ask := rt.asks[elID]
	if ask != nil {
		delete(rt.asks, elID)
	}
	rt.mu.Unlock()
	if ask != nil {
		if cur, ok := h.claimDelivery(ctx, q.ID, store.DeliveryTool); ok {
			ask.answer <- askAnswer{final: true, text: answerResultText(cur)}
		} else {
			ask.answer <- askAnswer{reason: "cancelled", text: "the question was answered elsewhere"}
		}
		h.resolveQuestionCard(ctx, q)
		return
	}
	// Nobody waits: the agent's MCP client gave up. Deliver as a note.
	h.resolveQuestionCard(ctx, q)
	h.markAbandonedAnswered(ctx, q.ID)
	h.scheduleAnswerNotes(ctx, q.ChatID)
}

func (h *Hub) markAbandonedAnswered(ctx context.Context, id string) {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	if q, err := h.store.GetQuestion(ctx, id); err == nil && !q.Abandoned {
		q.Abandoned = true
		_ = h.store.UpdateQuestion(ctx, q)
	}
}

// resolveQuestionCard closes the question's inline card in its chat.
func (h *Hub) resolveQuestionCard(ctx context.Context, q store.Question) {
	if q.Source != store.QuestionSourceAskUser {
		return
	}
	h.emitChatEvent(ctx, q.ChatID, protocol.AgentChatEvent{
		Kind:        protocol.EventElicitationOK,
		Elicitation: &protocol.AgentElicitation{ID: questionElicitationID(q.ID), Kind: protocol.ElicitQuestion, Title: q.Prompt, QuestionID: q.ID},
	}, hubchat.EmitOpts{})
}

// scheduleAnswerNotes delivers a chat's undelivered answers now if its engine turn is
// idle (as a turn); otherwise they go with its next prompt or when its turn ends.
func (h *Hub) scheduleAnswerNotes(ctx context.Context, chatID string) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil || cs.QuestionID != "" || !h.chatTurnIdle(cs) || h.workerConnFor(cs.WorkerID) == nil {
		return
	}
	h.goBackground(func(bctx context.Context) { h.deliverAnswerNotesTurn(bctx, chatID) })
}

// deliverAnswerNotesTurn starts a turn in a turn-idle chat carrying its undelivered answers.
func (h *Hub) deliverAnswerNotesTurn(ctx context.Context, chatID string) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil || !h.chatTurnIdle(cs) || h.workerConnFor(cs.WorkerID) == nil {
		return
	}
	note := h.takeAnswerNotes(ctx, chatID)
	if note == "" {
		return
	}
	dctx := cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "question", Confidence: store.ConfidenceCertain})
	if err := h.sendAgentChat(dctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: note}); err != nil {
		h.logger.Warn("answer note delivery failed", "chat_id", chatID, "err", err)
	}
}

// takeAnswerNotes claims every undelivered answer of a chat and renders them as one
// "[Syre]" note ("" when there is none).
func (h *Hub) takeAnswerNotes(ctx context.Context, chatID string) string {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, UndeliveredOnly: true, Statuses: []string{store.QuestionAnswered}, Limit: 20})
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
		cur, ok := h.claimDelivery(ctx, q.ID, store.DeliveryNote)
		if !ok {
			continue
		}
		lines = append(lines, answerNoteText(cur))
		h.broadcastQuestion(ctx, cur)
	}
	if len(lines) == 0 {
		return ""
	}
	return eventNotePrefix + " " + strings.Join(lines, "\n"+eventNotePrefix+" ")
}

// --- cancel / expire --------------------------------------------------------------------

// closeQuestion ends a pending question without an answer (cancelled or expired).
func (h *Hub) closeQuestion(ctx context.Context, id, status, why string) {
	ctx = context.WithoutCancel(ctx)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil || !q.Pending() {
		h.questions.mu.Unlock()
		return
	}
	err = h.closeQuestionLocked(ctx, &q, status, why)
	h.questions.mu.Unlock()
	if err != nil {
		return
	}
	h.afterQuestionClosed(ctx, q)
}

// closeQuestionLocked ends pending q without an answer and stores it: a pending
// delegation fails with why, a hold and the countdown end. Caller holds h.questions.mu.
func (h *Hub) closeQuestionLocked(ctx context.Context, q *store.Question, status, why string) error {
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
	h.stopDelegationTimer(q.ID)
	return h.store.UpdateQuestion(ctx, *q)
}

// afterQuestionClosed tells everyone a question closed without an answer: browsers, its
// inline card, a chat parked on it, and its side conversation.
func (h *Hub) afterQuestionClosed(ctx context.Context, q store.Question) {
	h.broadcastQuestion(ctx, q)
	h.resolveQuestionCard(ctx, q)
	if q.Source != store.QuestionSourceAskUser {
		h.settleParkedChatIfDone(ctx, q.ChatID)
	}
	h.discardThread(ctx, q.ID)
}

// endChatQuestions handles a chat's pending questions when its pending tool calls are
// ended: cancelled (the user stopped the turn, the chat was deleted) or kept open as
// abandoned (the engine restarted), with the answer delivered as a note later.
func (h *Hub) endChatQuestions(ctx context.Context, chatID string, cancel bool, why string) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []string{store.QuestionOpen, store.QuestionDelegated}})
	if err != nil {
		return
	}
	for _, q := range qs {
		if cancel || q.Source == store.QuestionSourceElicitation {
			status := store.QuestionCancelled
			if !cancel {
				status = store.QuestionExpired
			}
			h.closeQuestion(ctx, q.ID, status, why)
			continue
		}
		if q.Source == store.QuestionSourceProse {
			continue
		}
		h.markAbandoned(ctx, q.ID)
	}
}

var syreIssueSIDRe = regexp.MustCompile(`(?i)\b(i[0-9a-hjkmnp-tv-z]{5,12})\b`)

// isSettledIssueStatus reports whether an issue status is terminal/settled for the
// purpose of auto-expiring stale abandoned/prose questions.
func isSettledIssueStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.IssueStatusReview, store.IssueStatusDone, store.IssueStatusCanceled:
		return true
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

// expireSettledIssueQuestions auto-expires open abandoned or prose questions when all
// issues they reference have moved to settled states (review, done, canceled).
func (h *Hub) expireSettledIssueQuestions(ctx context.Context, settled store.Issue) {
	if h == nil || h.store == nil || !isSettledIssueStatus(settled.Status) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithoutCancel(ctx)
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{
		Statuses: []string{store.QuestionOpen, store.QuestionDelegated},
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
			id, err := h.store.ResolveID(ctx, ids.Issue, ref)
			if err != nil && i >= len(named) {
				continue // a mention that names no issue ("inspect") is just a word
			}
			if id == settled.ID {
				matchesSettled = true
				continue
			}
			tk, err := h.store.GetIssue(ctx, id)
			if err != nil || !isSettledIssueStatus(tk.Status) {
				allSettled = false
				break
			}
		}
		if matchesSettled && allSettled {
			h.closeQuestion(ctx, q.ID, store.QuestionExpired, "referenced issues settled")
		}
	}
}

// --- worker elicitations ----------------------------------------------------------------

// questionForElicitation mirrors an agent's own question or permission prompt as a
// question (so it is in the fleet queue and shown through the same card) and returns
// its id. Replays of the same elicitation reuse the question.
func (h *Hub) questionForElicitation(ctx context.Context, cs store.ChatSession, el *protocol.AgentElicitation) string {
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
	q.Blocks = h.derivedBlocks(ctx, cs)
	q.Refs = h.questionRefs(ctx, q.Prompt, q.Context)
	q.GroupKey = questionGroupKey(q, cs)
	h.questions.mu.Lock()
	existing, _ := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: cs.ID, Statuses: []string{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	for _, e := range existing {
		if e.ElicitationID == el.ID {
			h.questions.mu.Unlock()
			return e.ID
		}
	}
	created, err := h.store.CreateQuestion(ctx, q)
	h.questions.mu.Unlock()
	if err != nil {
		h.logger.Warn("store question failed", "chat_id", cs.ID, "err", err)
		return ""
	}
	h.afterQuestionCreated(created)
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

// onElicitationResolved closes the question of a worker elicitation that ended without
// a Syre answer (answered in the agent, or its turn ended).
func (h *Hub) onElicitationResolved(ctx context.Context, chatID, elicitationID string) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []string{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Source == store.QuestionSourceElicitation && q.ElicitationID == elicitationID {
			h.closeQuestion(ctx, q.ID, store.QuestionExpired, "the agent no longer needs an answer")
		}
	}
}

// expireElicitationQuestions closes a chat's pending worker-elicitation questions when its
// turn ended (the agent's prompt is gone).
func (h *Hub) expireElicitationQuestions(ctx context.Context, chatID string) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []string{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Source == store.QuestionSourceElicitation {
			h.closeQuestion(ctx, q.ID, store.QuestionExpired, "the agent's turn ended")
		}
	}
}

// pendingChatQuestion returns the newest open/delegated question for chatID, if any.
// Safe to call while holding the chat's rt.mu.
func (h *Hub) pendingChatQuestion(ctx context.Context, chatID string) (store.Question, bool) {
	if h == nil || h.store == nil || chatID == "" {
		return store.Question{}, false
	}
	qs, err := h.store.ListQuestions(context.WithoutCancel(ctx), store.QuestionFilter{
		ChatID:   chatID,
		Statuses: []string{store.QuestionOpen, store.QuestionDelegated},
		Limit:    1,
	})
	if err != nil || len(qs) == 0 {
		return store.Question{}, false
	}
	return qs[0], true
}

// hasPendingQuestions reports whether chatID has any open/delegated question
// (ask_user, prose, or worker elicitation/permission).
func (h *Hub) hasPendingQuestions(ctx context.Context, chatID string) bool {
	_, ok := h.pendingChatQuestion(ctx, chatID)
	return ok
}

// hasPendingHubQuestion reports whether chatID has any open/delegated hub-owned
// question (ask_user or prose) that survives a worker disconnect/reconnect.
func (h *Hub) hasPendingHubQuestion(ctx context.Context, chatID string) bool {
	if h == nil || h.store == nil || chatID == "" {
		return false
	}
	qs, err := h.store.ListQuestions(context.WithoutCancel(ctx), store.QuestionFilter{
		ChatID:   chatID,
		Statuses: []string{store.QuestionOpen, store.QuestionDelegated},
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

// setAskingActivity sets a chat's activity to ActivityAsking for an open question.
func (h *Hub) setAskingActivity(cs store.ChatSession, q store.Question) {
	tool := ""
	if q.Source == store.QuestionSourceAskUser {
		tool = "ask_user"
	}
	h.setActivity(protocol.SessionActivity{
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
func (h *Hub) markChatWaitingForQuestion(ctx context.Context, q store.Question) {
	if q.ChatID == "" || !q.Pending() {
		return
	}
	ctx = context.WithoutCancel(ctx)
	rt := h.chatRT(q.ChatID)
	rt.mu.Lock()
	cs, err := h.store.GetChatSession(ctx, q.ChatID)
	if err != nil || cs.QuestionID != "" {
		rt.mu.Unlock()
		return
	}
	if cs.Status == protocol.ChatStatusDone || cs.Status == protocol.ChatStatusIdle {
		before := cs
		cs.Status = protocol.ChatStatusAwaitingDecision
		if err := h.store.UpdateChatSession(ctx, cs); err != nil {
			rt.mu.Unlock()
			return
		}
		rt.mu.Unlock()
		h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
		h.recordChatTransition(ctx, cs, before.Status, store.Cause{Actor: store.ActorAgent, Source: "question", Confidence: store.ConfidenceCertain})
		h.setAskingActivity(cs, q)
		return
	}
	rt.mu.Unlock()
	if cs.Status == protocol.ChatStatusAwaitingDecision {
		h.setAskingActivity(cs, q)
	}
}

// settleParkedChatIfDone transitions a parked awaiting_decision chat back to done (and
// ActivityDone) once its last pending question is closed and no engine turn is running.
func (h *Hub) settleParkedChatIfDone(ctx context.Context, chatID string) {
	if chatID == "" || h.hasPendingQuestions(ctx, chatID) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	if rt.turnActive || rt.turnID != "" || len(rt.asks) > 0 {
		rt.mu.Unlock()
		return
	}
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil || cs.Status != protocol.ChatStatusAwaitingDecision {
		rt.mu.Unlock()
		return
	}
	before := cs
	cs.Status = protocol.ChatStatusDone
	if err := h.store.UpdateChatSession(ctx, cs); err != nil {
		rt.mu.Unlock()
		return
	}
	rt.mu.Unlock()
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
	if cs.QuestionID == "" {
		h.recordChatTransition(ctx, cs, before.Status, cause.From(ctx))
	}
	h.setActivity(protocol.SessionActivity{
		ChatID:   cs.ID,
		WorkerID: cs.WorkerID,
		State:    protocol.ActivityDone,
		Source:   protocol.ActivitySourceHub,
	})
}

// onChatIdle runs when a chat's turn ended: undelivered answers go to it as a turn, and
// for orchestrator chats, delegated questions are handed over (or handed back).
func (h *Hub) onChatIdle(cs store.ChatSession) {
	if cs.QuestionID != "" || cs.Backend != store.ChatBackendAgent {
		return
	}
	h.goBackground(func(ctx context.Context) {
		if cs.Status != protocol.ChatStatusAwaitingDecision {
			h.expireElicitationQuestions(ctx, cs.ID)
		}
		if cs.FleetTools && cs.Status.Idle() {
			h.orchestratorIdle(ctx, cs)
		}
		h.deliverAnswerNotesTurn(ctx, cs.ID)
		h.flushDeferredDecompositionChecks(ctx, cs.ID)
	})
}

// --- snooze -----------------------------------------------------------------------------

// snoozeQuestion moves a question down the queue until a time (it stays open).
func (h *Hub) snoozeQuestion(ctx context.Context, id string, d time.Duration) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err == nil && !q.Pending() {
		err = errQuestionClosed
	}
	if err == nil {
		if d <= 0 {
			q.SnoozedUntil = nil
		} else {
			until := time.Now().UTC().Add(d)
			q.SnoozedUntil = &until
		}
		err = h.store.UpdateQuestion(ctx, q)
	}
	h.questions.mu.Unlock()
	if err == nil {
		h.broadcastQuestion(ctx, q)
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

// isSnoozed reports a pending question snoozed past now.
func isSnoozed(q store.Question, now time.Time) bool {
	return q.Pending() && q.SnoozedUntil != nil && q.SnoozedUntil.After(now)
}

// wakeSnoozedLocked clears the snooze of chatID's snoozed pending questions (except
// skipID) and returns the woken ones; the caller holds h.questions.mu and broadcasts.
func (h *Hub) wakeSnoozedLocked(ctx context.Context, chatID, skipID, why string) []store.Question {
	if chatID == "" {
		return nil
	}
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []string{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return nil
	}
	now := time.Now().UTC()
	var woken []store.Question
	for _, q := range qs {
		if q.ID == skipID || !isSnoozed(q, now) {
			continue
		}
		q.SnoozedUntil = nil
		if err := h.store.UpdateQuestion(ctx, q); err != nil {
			h.logger.Warn("wake snoozed question failed", "question", q.SID, "err", err)
			continue
		}
		h.logger.Info("snoozed question woken", "question", q.SID, "chat_id", chatID, "why", why)
		woken = append(woken, q)
	}
	return woken
}

// wakeSnoozed is wakeSnoozedLocked that takes the lock and broadcasts the woken questions.
func (h *Hub) wakeSnoozed(ctx context.Context, chatID, skipID, why string) {
	ctx = context.WithoutCancel(ctx)
	h.questions.mu.Lock()
	woken := h.wakeSnoozedLocked(ctx, chatID, skipID, why)
	h.questions.mu.Unlock()
	for _, q := range woken {
		h.broadcastQuestion(ctx, q)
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

// onChatTransitionWake wakes a chat's snoozed questions after a status change or new
// turn that counts as new activity (see above). The caller holds the chat lock (allowed
// before h.questions.mu); it runs inline so a snooze set after the activity is never undone by it.
func (h *Hub) onChatTransitionWake(ctx context.Context, cs store.ChatSession, before protocol.ChatStatus, ev protocol.AgentChatEvent, turnStarted bool) {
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
		skip = h.questionForChatElicitation(ctx, cs.ID, skipEl)
	}
	h.wakeSnoozed(ctx, cs.ID, skip, why)
}

// issueCommented wakes the snoozed questions of the chats working issueID.
func (h *Hub) issueCommented(ctx context.Context, issueID string) {
	if issueID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionOpen, store.QuestionDelegated}, Limit: 500})
	if err != nil {
		return
	}
	now := time.Now()
	chats := map[string]bool{}
	for _, q := range qs {
		if !isSnoozed(q, now) || chats[q.ChatID] {
			continue
		}
		if cs, err := h.store.GetChatSession(ctx, q.ChatID); err == nil && cs.IssueID == issueID {
			chats[q.ChatID] = true
			h.wakeSnoozed(ctx, q.ChatID, "", "a comment on its issue")
		}
	}
}

// --- views and queue order --------------------------------------------------------------

// QuestionView is a question with what the UI shows around it.
type QuestionView struct {
	store.Question
	TurnID       string                  `json:"turn_id,omitempty"` // prose questions: turn that ended with the question
	ChatSID      string                  `json:"chat_sid,omitempty"`
	ChatTitle    string                  `json:"chat_title,omitempty"`
	IssueID      string                  `json:"issue_id,omitempty"`
	IssueSID     string                  `json:"issue_sid,omitempty"`
	ProjectID    string                  `json:"project_id,omitempty"`
	ProjectName  string                  `json:"project_name,omitempty"`
	MachineName  string                  `json:"machine_name,omitempty"`
	AccountLabel string                  `json:"account_label,omitempty"`
	Orchestrator bool                    `json:"orchestrator,omitzero"` // asked by an orchestrator chat
	GroupLabel   string                  `json:"group_label,omitempty"`
	Messages     []store.QuestionMessage `json:"messages"`
	// ThreadAccountLabel/ThreadMachineName say where the side conversation runs.
	ThreadAccountLabel string `json:"thread_account_label,omitempty"`
	ThreadMachineName  string `json:"thread_machine_name,omitempty"`
}

// viewContext caches lookups while building many views.
type viewContext struct {
	h        *Hub
	chats    map[string]*store.ChatSession
	workers  map[string]string
	accounts map[string]string // worker/account -> label
	loaded   bool
}

func (h *Hub) newViewContext() *viewContext {
	return &viewContext{h: h, chats: map[string]*store.ChatSession{}, workers: map[string]string{}, accounts: map[string]string{}}
}

func (v *viewContext) load(ctx context.Context) {
	if v.loaded {
		return
	}
	v.loaded = true
	if ws, err := v.h.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			v.workers[w.ID] = w.Name
		}
	}
	for _, a := range v.h.fleetAccounts(ctx) {
		v.accounts[a.ID] = textutil.FirstNonBlank(a.Label, a.ID)
	}
}

func (v *viewContext) chat(ctx context.Context, id string) *store.ChatSession {
	if cs, ok := v.chats[id]; ok {
		return cs
	}
	var out *store.ChatSession
	if cs, err := v.h.store.GetChatSession(ctx, id); err == nil {
		out = &cs
	}
	v.chats[id] = out
	return out
}

func (v *viewContext) accountLabel(accountID, agent string) string {
	if l := v.accounts[accountID]; l != "" {
		return l
	}
	return textutil.FirstNonBlank(accountID, agent)
}

func (h *Hub) questionView(ctx context.Context, v *viewContext, q store.Question, withMessages bool) QuestionView {
	v.load(ctx)
	out := QuestionView{Question: q, MachineName: v.workers[q.WorkerID], Messages: []store.QuestionMessage{}}
	out.AccountLabel = v.accountLabel(q.AccountID, q.Agent)
	if cs := v.chat(ctx, q.ChatID); cs != nil {
		out.ChatSID, out.ChatTitle, out.Orchestrator = cs.SID, cs.Title, cs.FleetTools
		if cs.IssueID != "" {
			out.IssueID = cs.IssueID
		}
	}
	if projID, tk := h.projectForQuestion(ctx, q); projID != "" || tk != nil {
		if tk != nil {
			out.IssueID, out.IssueSID = tk.ID, tk.SID
		}
		if projID != "" {
			out.ProjectID = projID
			if p, err := h.store.GetProject(ctx, projID); err == nil {
				out.ProjectName = p.Name
			}
		}
	}
	if q.Source == store.QuestionSourceProse {
		out.TurnID = strings.TrimPrefix(q.ElicitationID, proseTurnPrefix)
	}
	out.GroupLabel = out.ChatTitle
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
		if msgs, err := h.store.ListQuestionMessages(ctx, q.ID); err == nil && msgs != nil {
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
func sortQueue(views []QuestionView, now time.Time) {
	bucket := func(q QuestionView) int {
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
func (h *Hub) broadcastQuestion(ctx context.Context, q store.Question) {
	h.broadcastFleetUpdate(protocol.FleetKindQuestion, h.questionView(ctx, h.newViewContext(), q, true))
}

// questionForChatElicitation returns the question shown by a chat elicitation ("" if none).
func (h *Hub) questionForChatElicitation(ctx context.Context, chatID, elicitationID string) string {
	if id, ok := strings.CutPrefix(elicitationID, "q-"); ok {
		if q, err := h.store.GetQuestion(ctx, id); err == nil && q.ChatID == chatID {
			return q.ID
		}
	}
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 50})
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

// pendingQuestions returns the open or delegated questions of a chat.
func (h *Hub) pendingQuestions(ctx context.Context, chatID string) []store.Question {
	qs, _ := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Statuses: []string{store.QuestionOpen, store.QuestionDelegated}})
	return qs
}
