package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Prose question detection (SYR-5X5NK): when an agent ends a turn normally without
// calling ask_user or raising a native elicitation, inspect the scrubbed closing tail
// of its final message. If it is asking the user a question or explicitly waiting for
// confirmation/input, create a persistent Needs-you question (source = "prose") that
// auto-closes on reply and can be dismissed with one click if it was a false positive.

const (
	proseRuleQuestionMark  = "question_mark"
	proseRuleHandoffPhrase = "handoff_phrase"
	proseTurnPrefix        = "prose:"
)

// proseMatch is the extracted question and surrounding closing context from a turn's prose.
type proseMatch struct {
	Prompt  string
	Context string
	Rule    string
}

var (
	proseInlineCodeRe   = regexp.MustCompile("`[^`\n]+`")
	proseMarkdownLinkRe = regexp.MustCompile(`\[([^\]]+)\]\([^)\s]+(?:\s+"[^"]*")?\)`)
	proseURLRe          = regexp.MustCompile(`https?://\S+`)
	proseListLineRe     = regexp.MustCompile(`^\s*(?:[-*+•]|\d+[.)]|[A-Za-z][.)]|Option\s+[A-Za-z0-9]+[:.) -])\s+`)
	proseHeadingRe      = regexp.MustCompile(`^\s*#{1,6}\s+`)
	proseLeadMarkerRe   = regexp.MustCompile(`^\s*(?:[-*+•]|\d+[.)])\s+`)
	proseSelfAnswerRe   = regexp.MustCompile(`(?i)^[\s*_"'(\[]*(?:yes|no|nope|yeah|yep|not\s+quite|not\s+really|not\s+exactly|mostly|partially|short\s+answer|in\s+short|because)(?:\b|[.,:;!—-])`)
	// proseAsideParaRe matches low-confidence closing aside paragraphs starting with
	// "Note:", "FYI:", "Aside:", "Side note:", or "P.S.:" (with optional markdown emphasis).
	proseAsideParaRe = regexp.MustCompile(`(?i)^[\s*_"'(\[]*(?:note|fyi|aside|side\s+note|p\.?s\.?)[\s*_"'(\]]*[:—–-]`)
	// proseSoftClosingOfferRe matches polite optional closing offers like
	// "let me know if you'd like me to..." that don't block the agent on a decision.
	proseSoftClosingOfferRe = regexp.MustCompile(`(?i)\blet me know if (?:you(?:'d|’d| would) like|you want|you need|you have any|there(?:'s|’s| is) anything|anything else)\b`)
	// proseStrongHandoffRes are explicit blocking / confirmation handoff phrases that
	// always warrant a Needs You card even inside an aside paragraph.
	proseStrongHandoffRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bplease confirm\b`),
		regexp.MustCompile(`(?i)\bconfirm (?:if|whether|before|how|which|that you(?:'d|’d| would)?)\b`),
		regexp.MustCompile(`(?i)\b(?:waiting|paused|holding|stopped) (?:for|on) your (?:input|confirmation|approval|decision|reply|answer|response|go-ahead|feedback)\b`),
		regexp.MustCompile(`(?i)\bawaiting your (?:input|confirmation|approval|decision|reply|answer|response|go-ahead|feedback)\b`),
		regexp.MustCompile(`(?i)\b(?:tell|advise) me (?:which|how|whether|if|what)\b`),
		regexp.MustCompile(`(?i)\b(?:reply|respond) with\b`),
		regexp.MustCompile(`(?i)\bgive (?:me )?(?:the )?go-ahead\b`),
		regexp.MustCompile(`(?i)\bbefore i (?:proceed|continue|run|push|merge|delete|deploy|commit|apply|make (?:this|these|that|those) changes?)\b`),
	}
	// proseSoftHandoffRe matches general "let me know ..." handoffs that should trigger
	// when open-ended/blocking ("Let me know how you'd like to proceed.") but not for
	// soft closing asides ("Note: ... let me know if you'd like me to...").
	proseSoftHandoffRe = regexp.MustCompile(`(?i)\blet me know (?:if|whether|how|which|what|when|before|once|your)\b`)
)

type prosePara struct {
	raw       string // original prose with code blocks & blockquotes removed (for display)
	scrubbed  string // inline code, URLs and link targets scrubbed (for matching)
	isList    bool
	isHeading bool
}

// detectProseQuestion inspects the scrubbed closing tail of an assistant's final message
// and reports whether it appears to be asking the user for a decision, answer, or
// confirmation.
func detectProseQuestion(text string) (proseMatch, bool) {
	paras := splitProseParagraphs(text)
	if len(paras) == 0 {
		return proseMatch{}, false
	}

	// Build the closing tail: always include the last non-empty prose paragraph; walk back
	// up to 2 more paragraphs when the trailing block is a list (e.g. options after a
	// question) or a short aside/recommendation (e.g. "I think option A is safer.").
	const (
		maxTailParas = 3
		shortParaMax = 240
		maxTailChars = 900
	)
	start := len(paras) - 1
	totalChars := len(paras[start].scrubbed)
	for start > 0 && (len(paras)-start) < maxTailParas {
		cur := paras[start]
		prev := paras[start-1]
		if prev.isHeading {
			break
		}
		if !cur.isList && len(cur.scrubbed) > shortParaMax {
			break
		}
		if totalChars+len(prev.scrubbed) > maxTailChars {
			break
		}
		start--
		totalChars += len(prev.scrubbed)
	}
	tail := paras[start:]

	// Collect sentences across the closing tail, keeping only the last ~4 sentences (or
	// all sentences of a short/list tail) so early rhetorical questions don't trigger.
	type sentence struct {
		scrubbed  string
		raw       string
		paraIdx   int
		isHeading bool
	}
	var sents []sentence
	for i, p := range tail {
		if p.isHeading {
			continue
		}
		// Split once, on the raw text, and scrub each sentence: splitting the raw and the
		// scrubbed text apart pairs the wrong sentences once inline code holds a '?' or '.'.
		for _, r := range splitSentences(p.raw) {
			sents = append(sents, sentence{scrubbed: scrubProse(r), raw: r, paraIdx: i, isHeading: p.isHeading})
		}
	}
	if len(sents) == 0 {
		return proseMatch{}, false
	}

	// Bound the inspected sentence window from the end when the tail is plain prose
	// without an options list.
	hasList := false
	for _, p := range tail {
		if p.isList {
			hasList = true
			break
		}
	}
	winStart := 0
	if !hasList && len(sents) > 4 {
		winStart = len(sents) - 4
	}
	window := sents[winStart:]

	// Rule A: any sentence in the closing window ends with a question mark (ignoring
	// trailing emphasis/quotes/brackets, mid-sentence parentheticals, markdown headings,
	// and rhetorical questions immediately answered by the agent itself).
	for i := len(window) - 1; i >= 0; i-- {
		if window[i].isHeading {
			continue
		}
		if endsWithQuestionMark(window[i].scrubbed) {
			if i+1 < len(window) && proseSelfAnswerRe.MatchString(window[i+1].scrubbed) {
				continue
			}
			prompt := cleanPromptSentence(window[i].raw)
			if !hasLetter(prompt) {
				continue
			}
			return proseMatch{
				Prompt:  oneLine(prompt, 240),
				Context: proseContext(tail, prompt),
				Rule:    proseRuleQuestionMark,
			}, true
		}
	}

	// Rule B: unmistakable handoff-without-'?' phrases in the final paragraph (or last 2
	// sentences of the tail). Low-confidence soft closing asides ("Note:/FYI:/Aside:" or
	// "let me know if you'd like me to...") are ignored unless paired with an explicit
	// blocker or confirmation request.
	handoffStart := max(0, len(window)-2)
	for i := len(window) - 1; i >= handoffStart; i-- {
		s := window[i]
		paraScrubbed := tail[s.paraIdx].scrubbed
		if !matchesHandoffSentence(s.scrubbed, paraScrubbed) {
			continue
		}
		prompt := cleanPromptSentence(s.raw)
		if !hasLetter(prompt) {
			continue
		}
		return proseMatch{
			Prompt:  oneLine(prompt, 240),
			Context: proseContext(tail, prompt),
			Rule:    proseRuleHandoffPhrase,
		}, true
	}

	return proseMatch{}, false
}

// splitProseParagraphs strips fenced code blocks and blockquotes and splits the remaining
// text into non-empty paragraphs with scrubbed copies for matching.
func splitProseParagraphs(text string) []prosePara {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var paras []prosePara
	var cur []string
	var inFence string // "```" or "~~~"

	flush := func() {
		if len(cur) == 0 {
			return
		}
		raw := strings.TrimSpace(strings.Join(cur, "\n"))
		cur = cur[:0]
		if raw == "" {
			return
		}
		scrubbed := scrubProse(raw)
		if !hasLetter(scrubbed) {
			return
		}
		paras = append(paras, prosePara{
			raw:      raw,
			scrubbed: scrubbed,
			isList:   isListParagraph(raw),
		})
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inFence != "" {
			if strings.HasPrefix(trimmed, inFence) {
				inFence = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") {
			flush()
			inFence = "```"
			continue
		}
		if strings.HasPrefix(trimmed, "~~~") {
			flush()
			inFence = "~~~"
			continue
		}
		if trimmed == "" {
			flush()
			continue
		}
		// Skip blockquotes (quoted error output, user messages, or excerpts).
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		// Keep markdown headings in their own paragraph so section titles ending in '?'
		// (FAQ / Q&A headings) are never confused with questions posed to the user.
		if proseHeadingRe.MatchString(trimmed) {
			flush()
			scrubbed := scrubProse(trimmed)
			if hasLetter(scrubbed) {
				paras = append(paras, prosePara{
					raw:       trimmed,
					scrubbed:  scrubbed,
					isHeading: true,
				})
			}
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return paras
}

func scrubProse(s string) string {
	s = proseMarkdownLinkRe.ReplaceAllString(s, "$1")
	s = proseInlineCodeRe.ReplaceAllString(s, " ")
	s = proseURLRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func isListParagraph(raw string) bool {
	lines := strings.Split(raw, "\n")
	listLines := 0
	nonEmpty := 0
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		nonEmpty++
		if proseListLineRe.MatchString(l) {
			listLines++
		}
	}
	return nonEmpty > 0 && listLines >= 1 && (listLines == nonEmpty || listLines >= 2)
}

// maskProse is s with what scrubProse drops (inline code, URLs, markdown links) masked
// rune for rune, newlines kept: the same positions, with no punctuation inside code or
// links to split a sentence on.
func maskProse(s string) string {
	mask := func(m string) string {
		return strings.Map(func(r rune) rune {
			if r == '\n' {
				return r
			}
			return 'x'
		}, m)
	}
	for _, re := range []*regexp.Regexp{proseMarkdownLinkRe, proseInlineCodeRe, proseURLRe} {
		s = re.ReplaceAllStringFunc(s, mask)
	}
	return s
}

// splitSentences breaks a paragraph into sentence-like chunks while preserving list lines
// and avoiding splits on common abbreviations or version numbers. Punctuation inside
// inline code, URLs and links does not end a sentence.
func splitSentences(p string) []string {
	var out []string
	maskLines := strings.Split(maskProse(p), "\n")
	for li, line := range strings.Split(p, "\n") {
		// Masked spans start and end on non-space, so trimming both keeps them aligned.
		masked := []rune(strings.TrimSpace(maskLines[li]))
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Split within a line on sentence-ending punctuation (. ! ?) followed by optional
		// closing quotes/brackets/emphasis and whitespace, deciding on the masked line and
		// cutting the raw one.
		raw := []rune(line)
		runes := masked
		start := 0
		parenDepth := 0
		for i := 0; i < len(runes); i++ {
			switch runes[i] {
			case '(':
				parenDepth++
			case ')':
				if parenDepth > 0 {
					parenDepth--
				}
			}
			if runes[i] != '?' && runes[i] != '!' && runes[i] != '.' {
				continue
			}
			// Ignore punctuation inside parentheses if more text follows inside the parens
			// (e.g. "I fixed the test (why did it fail? race condition) and checks pass.").
			if parenDepth > 0 {
				// Allow splitting only if the closing ')' comes right after this punctuation
				// and ends the sentence (handled once ')' closes).
				continue
			}
			if runes[i] == '.' && isNonSentencePeriod(runes, i) {
				continue
			}
			end := i + 1
			for end < len(runes) && isTrailingPunct(runes[end]) {
				end++
			}
			if end == len(runes) || unicode.IsSpace(runes[end]) {
				seg := strings.TrimSpace(string(raw[start:end]))
				if seg != "" {
					out = append(out, seg)
				}
				start = end
				i = end - 1
			}
		}
		if start < len(runes) {
			if seg := strings.TrimSpace(string(raw[start:])); seg != "" {
				out = append(out, seg)
			}
		}
	}
	return out
}

func isTrailingPunct(r rune) bool {
	switch r {
	case '*', '_', '~', ')', ']', '"', '\'', '”', '’':
		return true
	}
	return false
}

// isNonSentencePeriod reports whether the '.' at runes[i] is part of a decimal/version
// number, numbered list marker ("1. "), or short abbreviation ("e.g.", "i.e.", "vs.").
func isNonSentencePeriod(runes []rune, i int) bool {
	// Digit before and after: "1.2"
	if i > 0 && i+1 < len(runes) && unicode.IsDigit(runes[i-1]) && unicode.IsDigit(runes[i+1]) {
		return true
	}
	// Numbered list prefix at start of line: "1. "
	if i > 0 && unicode.IsDigit(runes[i-1]) {
		j := i - 1
		for j >= 0 && unicode.IsDigit(runes[j]) {
			j--
		}
		if j < 0 {
			return true
		}
	}
	// Ellipsis "..."
	if (i > 0 && runes[i-1] == '.') || (i+1 < len(runes) && runes[i+1] == '.') {
		return true
	}
	// Common short abbreviations: e.g., i.e., etc., vs., Mr., Dr.
	j := i - 1
	for j >= 0 && (unicode.IsLetter(runes[j]) || runes[j] == '.') {
		j--
	}
	word := strings.ToLower(string(runes[j+1 : i+1]))
	switch word {
	case "e.g.", "i.e.", "etc.", "vs.", "mr.", "mrs.", "ms.", "dr.", "st.", "no.", "fig.":
		return true
	}
	return false
}

func endsWithQuestionMark(s string) bool {
	t := strings.TrimSpace(s)
	for len(t) > 0 {
		r := []rune(t)
		last := r[len(r)-1]
		if isTrailingPunct(last) {
			t = strings.TrimSpace(string(r[:len(r)-1]))
			continue
		}
		return last == '?'
	}
	return false
}

func matchesStrongHandoffPhrase(s string) bool {
	for _, re := range proseStrongHandoffRes {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func matchesHandoffSentence(sentence, paragraph string) bool {
	if matchesStrongHandoffPhrase(sentence) {
		return true
	}
	if !proseSoftHandoffRe.MatchString(sentence) {
		return false
	}
	if proseAsideParaRe.MatchString(paragraph) || proseSoftClosingOfferRe.MatchString(sentence) {
		return false
	}
	return true
}

func cleanPromptSentence(s string) string {
	s = strings.TrimSpace(s)
	s = proseHeadingRe.ReplaceAllString(s, "")
	s = proseLeadMarkerRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	// Strip outer wrapping markdown emphasis like "**Should I continue?**".
	for _, wrap := range []string{"**", "__", "*", "_"} {
		if strings.HasPrefix(s, wrap) && strings.HasSuffix(s, wrap) && len(s) > 2*len(wrap) {
			s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, wrap), wrap))
		}
	}
	return strings.TrimSpace(s)
}

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// proseContext builds Context from the closing tail when it adds information beyond the
// single extracted prompt sentence (e.g. option bullets or a trailing recommendation).
func proseContext(tail []prosePara, prompt string) string {
	parts := make([]string, 0, len(tail))
	for _, p := range tail {
		if p.raw != "" {
			parts = append(parts, p.raw)
		}
	}
	full := strings.TrimSpace(strings.Join(parts, "\n\n"))
	if full == "" || oneLine(cleanPromptSentence(full), 240) == oneLine(prompt, 240) {
		return ""
	}
	const maxContextRunes = 1200
	if r := []rune(full); len(r) > maxContextRunes {
		return "…" + strings.TrimSpace(string(r[len(r)-maxContextRunes+1:]))
	}
	return full
}

// --- hub integration --------------------------------------------------------------------

// turnAssistantText returns the final assistant prose of ev's turn (before ev.Seq).
func (h *Hub) turnAssistantText(ctx context.Context, chatID string, ev protocol.AgentChatEvent) string {
	evs, err := h.store.ListChatEventsBefore(ctx, chatID, ev.Seq, 100)
	if err != nil || len(evs) == 0 {
		return ""
	}
	// Walk backward from the event right before turn_end, stopping at the start of this turn.
	var (
		lastMsg string
		deltas  []string
	)
	for i := len(evs) - 1; i >= 0; i-- {
		ce := evs[i]
		if ev.TurnID != "" && ce.TurnID != "" && ce.TurnID != ev.TurnID {
			break
		}
		if ce.Kind == protocol.EventTurnEnd || ce.Kind == protocol.EventUserMessage || ce.Kind == protocol.EventError {
			break
		}
		if ce.Kind != protocol.EventMessage && ce.Kind != protocol.EventMessageDelta {
			continue
		}
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(ce.JSON), &body) != nil || body.Text == "" {
			continue
		}
		if ce.Kind == protocol.EventMessage {
			lastMsg = body.Text
			break
		}
		deltas = append(deltas, body.Text)
	}
	if lastMsg != "" {
		return lastMsg
	}
	if len(deltas) == 0 {
		return ""
	}
	var b strings.Builder
	for i := len(deltas) - 1; i >= 0; i-- {
		b.WriteString(deltas[i])
	}
	return b.String()
}

// detectAndCreateProseQuestion inspects a completed agent turn and, if its closing prose
// asks the user a question without an existing open ask_user/elicitation question, creates
// a Needs-you question with source = "prose".
func (h *Hub) detectAndCreateProseQuestion(ctx context.Context, cs store.ChatSession, ev protocol.AgentChatEvent) {
	if cs.QuestionID != "" || cs.Backend != store.ChatBackendAgent {
		return
	}
	if ev.StopReason != "" && ev.StopReason != protocol.StopEndTurn {
		return
	}
	if cs.Origin == store.ChatOriginReview {
		return
	}
	text := h.turnAssistantText(ctx, cs.ID, ev)
	if strings.TrimSpace(text) == "" {
		return
	}
	match, ok := detectProseQuestion(text)
	if !ok {
		return
	}

	ctx = context.WithoutCancel(ctx)
	h.questions.mu.Lock()
	existing, err := h.store.ListQuestions(ctx, store.QuestionFilter{
		ChatID:   cs.ID,
		Statuses: []string{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	})
	if err != nil {
		h.questions.mu.Unlock()
		return
	}
	var staleProse []store.Question
	for _, e := range existing {
		if e.Source != store.QuestionSourceProse {
			// An explicit ask_user or native elicitation is already open: don't duplicate.
			h.questions.mu.Unlock()
			return
		}
		staleProse = append(staleProse, e)
	}
	now := time.Now().UTC()
	for _, old := range staleProse {
		old.Status = store.QuestionExpired
		old.ClosedAt = &now
		if old.Delegation != nil && old.Delegation.State == store.DelegationPending {
			old.Delegation.State, old.Delegation.Note = store.DelegationFailed, "replaced by a newer reply"
		}
		h.stopDelegationTimer(old.ID)
		if err := h.store.UpdateQuestion(ctx, old); err != nil {
			h.logger.Warn("expire prior prose question failed", "question", old.SID, "err", err)
		}
	}

	q := store.Question{
		ChatID:    cs.ID,
		TaskID:    cs.TaskID,
		WorkerID:  cs.WorkerID,
		Agent:     cs.Agent,
		AccountID: cs.AccountID,
		Kind:      store.QuestionKindQuestion,
		Source:    store.QuestionSourceProse,
		Prompt:    match.Prompt,
		Context:   match.Context,
		AllowText: true,
		Category:  proseTurnPrefix + match.Rule,
	}
	if ev.TurnID != "" {
		q.ElicitationID = proseTurnPrefix + ev.TurnID
	}
	q.Blocks = h.derivedBlocks(ctx, cs)
	q.Refs = h.questionRefs(ctx, q.Prompt, q.Context)
	q.GroupKey = questionGroupKey(q, cs)
	created, err := h.store.CreateQuestion(ctx, q)
	h.questions.mu.Unlock()

	for _, old := range staleProse {
		h.broadcastQuestion(ctx, old)
		h.discardThread(ctx, old.ID)
	}
	if err != nil {
		h.logger.Warn("store prose question failed", "chat_id", cs.ID, "err", err)
		return
	}
	h.afterQuestionCreated(created)
	h.markChatWaitingForQuestion(ctx, created)
}

// closeProseQuestionsOnTurnStart closes any open prose questions on chatID when a new turn
// starts, and expires any abandoned ask_user questions when the user sends a new message.
// A direct user reply marks prose questions answered (delivered via chat); a system-initiated
// turn expires prose questions.
func (h *Hub) closeProseQuestionsOnTurnStart(ctx context.Context, chatID, text string, cause store.Cause) {
	ctx = context.WithoutCancel(ctx)
	h.questions.mu.Lock()
	existing, err := h.store.ListQuestions(ctx, store.QuestionFilter{
		ChatID:   chatID,
		Statuses: []string{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	})
	if err != nil || len(existing) == 0 {
		h.questions.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	userReply := strings.TrimSpace(text) != "" && cause.Actor != store.ActorSystem
	var closed []store.Question
	for _, q := range existing {
		switch {
		case q.Source == store.QuestionSourceProse:
			if userReply {
				q.Status = store.QuestionAnswered
				q.Answer = &store.QuestionAnswer{
					By:          cause,
					At:          now,
					Text:        strings.TrimSpace(text),
					Delivery:    store.DeliveryChat,
					DeliveredAt: &now,
				}
				if q.Delegation != nil && q.Delegation.State == store.DelegationPending {
					q.Delegation.State = store.DelegationOverridden
				}
			} else {
				q.Status = store.QuestionExpired
				if q.Delegation != nil && q.Delegation.State == store.DelegationPending {
					q.Delegation.State, q.Delegation.Note = store.DelegationFailed, "a new turn started"
				}
			}
		case q.Source == store.QuestionSourceAskUser && q.Abandoned && userReply:
			q.Status = store.QuestionExpired
			if q.Delegation != nil && q.Delegation.State == store.DelegationPending {
				q.Delegation.State, q.Delegation.Note = store.DelegationFailed, "the user sent a new message"
			}
		default:
			continue
		}
		q.SnoozedUntil = nil
		q.ClosedAt = &now
		h.stopDelegationTimer(q.ID)
		if err := h.store.UpdateQuestion(ctx, q); err != nil {
			h.logger.Warn("close question on turn start failed", "question", q.SID, "err", err)
			continue
		}
		closed = append(closed, q)
	}
	h.questions.mu.Unlock()
	for _, q := range closed {
		h.broadcastQuestion(ctx, q)
		h.resolveQuestionCard(ctx, q)
		h.discardThread(ctx, q.ID)
	}
}

// errQuestionNotDismissible is returned when trying to dismiss an active non-prose question.
var errQuestionNotDismissible = errors.New("only prose or abandoned questions can be dismissed")

func isQuestionDismissible(q store.Question) bool {
	return q.Source == store.QuestionSourceProse || (q.Source == store.QuestionSourceAskUser && q.Abandoned)
}

// dismissQuestion closes a guessed prose question or an abandoned ask_user question
// without messaging the agent and records dismissal telemetry.
func (h *Hub) dismissQuestion(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	cause := causeFrom(ctx)
	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	if !isQuestionDismissible(q) {
		h.questions.mu.Unlock()
		return q, errQuestionNotDismissible
	}
	if !q.Pending() {
		h.questions.mu.Unlock()
		return q, errQuestionClosed
	}
	now := time.Now().UTC()
	q.Status = store.QuestionDismissed
	q.SnoozedUntil = nil
	q.ClosedAt = &now
	if q.Delegation != nil && q.Delegation.State == store.DelegationPending {
		q.Delegation.State, q.Delegation.Note = store.DelegationFailed, "dismissed by the user"
	}
	h.stopDelegationTimer(q.ID)
	if err := h.store.UpdateQuestion(ctx, q); err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	h.questions.mu.Unlock()
	h.broadcastQuestion(ctx, q)
	h.resolveQuestionCard(ctx, q)
	if q.Source != store.QuestionSourceAskUser {
		h.settleParkedChatIfDone(ctx, q.ChatID)
	}
	h.discardThread(ctx, q.ID)
	kindLabel := "prose question"
	if q.Source != store.QuestionSourceProse {
		kindLabel = "abandoned question"
	}
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind:     store.EventKindQuestion,
		Action:   "dismissed",
		Cause:    cause,
		WorkerID: q.WorkerID,
		ChatID:   q.ChatID,
		Summary:  fmt.Sprintf("%s dismissed %s %s (%s)", capitalize(describeActor(cause)), kindLabel, q.SID, oneLine(q.Prompt, 120)),
		MetaJSON: auditMeta(map[string]any{"question_sid": q.SID, "source": q.Source, "abandoned": q.Abandoned, "category": q.Category, "prompt": oneLine(q.Prompt, 240)}),
	})
	return q, nil
}

// deliverProseAnswer sends an answered prose question's reply as a normal user turn in its
// chat (with any side-conversation summary prepended). The answer is only marked delivered
// once the turn went out: when the machine is offline or the send fails it stays
// undelivered and goes as a note with the chat's next prompt.
func (h *Hub) deliverProseAnswer(ctx context.Context, q store.Question) {
	cs, err := h.store.GetChatSession(ctx, q.ChatID)
	if err != nil {
		return
	}
	if h.workerConnFor(cs.WorkerID) == nil {
		h.logger.Warn("prose question answer waits for the chat's next prompt: worker not connected", "question", q.SID)
		return
	}
	cur, ok := h.claimDelivery(ctx, q.ID, store.DeliveryChat)
	if !ok {
		return
	}
	content := proseAnswerMessage(cur)
	if content == "" {
		return
	}
	dctx := withCause(ctx, cur.Answer.By)
	if err := h.sendAgentChat(dctx, cs, chatSendRequest{SessionID: cs.ID, Content: content}); err != nil {
		h.logger.Warn("prose question answer delivery failed; it goes with the chat's next prompt", "question", cur.SID, "chat_id", cs.ID, "err", err)
		if back, ok := h.unclaimDelivery(ctx, cur.ID, store.DeliveryChat); ok {
			h.broadcastQuestion(ctx, back)
		}
		return
	}
	h.broadcastQuestion(ctx, cur)
}

func proseAnswerMessage(q store.Question) string {
	if q.Answer == nil {
		return ""
	}
	if q.Answer.By.Actor == store.ActorOrchestrator {
		return strings.TrimSpace(answerResultText(q))
	}
	text := strings.TrimSpace(q.Answer.Text)
	if text == "" {
		text = strings.TrimSpace(q.Answer.Label)
	}
	if q.Answer.Summary != "" {
		text = fmt.Sprintf("%s\n\n(Side conversation summary: %s)", text, q.Answer.Summary)
	}
	return strings.TrimSpace(text)
}
