package question

import (
	"crypto/sha256"
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// The second corpus source is an agent's own session transcripts (Claude Code's
// project files, Codex's rollouts), parsed by internal/worker/observe into the events an
// observed session gives. No question was raised for these turns, so a row's label does
// not depend on any detector: it says whether the user's next message reads as an
// answer (CorpusAsk, with the kind of answer) or as a new, long instruction
// (CorpusNotAsk).

// CorpusAnswer is the kind of answer a reply gives.
type CorpusAnswer string

const (
	CorpusAnswerYes  CorpusAnswer = "yes"
	CorpusAnswerNo   CorpusAnswer = "no"
	CorpusAnswerPick CorpusAnswer = "pick"
	// CorpusAnswerOther: the reply answers without deciding ("your call", "not sure").
	CorpusAnswerOther CorpusAnswer = "other"
)

// corpusAnswers lists every kind in the order a summary prints them.
var corpusAnswers = []CorpusAnswer{CorpusAnswerYes, CorpusAnswerNo, CorpusAnswerPick, CorpusAnswerOther}

var (
	// corpusWeakOpenerRe matches an acknowledgement that may open an answer ("ok, do
	// it") or stand as one alone ("sure").
	corpusWeakOpenerRe = regexp.MustCompile(`^(?:ok|okay|k|sure|alright|fine|absolutely|definitely|correct|right|exactly|please)(?: |$)`)
	corpusYesRe        = regexp.MustCompile(`^(?:y|yes|yep|yeah|yup|agree|agreed|approved?|sounds good|lgtm|sgtm|go|go ahead|go for it|do it|do that|do so|do this|implement it|implement this|implement that|push it|ship it|merge it|commit it|fix it|fix them|fix that|apply it|run it|try it|proceed|continue|keep going|please do|make it so|let's do it|lets do it|let's do that|lets do that)(?: |$)`)
	corpusNoRe         = regexp.MustCompile(`^(?:n|no|nope|nah|don't|do not|not yet|not now|hold off|skip it|skip that|leave it|never ?mind)(?: |$)`)
	// corpusBareNoRe is a no that is also how an instruction opens ("stop the hub and
	// ..."): it counts only in a reply of a few words.
	corpusBareNoRe = regexp.MustCompile(`^(?:stop|wait|skip)(?: |$)`)
	corpusPickRe   = regexp.MustCompile(`^(?:option [a-z0-9]|the (?:first|second|third|last|former|latter)|first|second|third|both|either|neither|all (?:of them|three|of the above)|go with|let's go with|lets go with|i'd go with|i prefer|i'd prefer|(?:now )?(?:do|implement|fix|take|start with) (?:both|all|(?:option |item |items )?[1-9a-e]))(?: |$)`)
	// corpusBarePickRe is a pick that is a lone letter or digit: it counts only in a
	// reply of a few words ("b", "2 please"), since "a" and "1" open other sentences.
	corpusBarePickRe = regexp.MustCompile(`^(?:[1-9]|[a-e])(?: |$)`)
	// corpusPlainAnswerRe opens a reply that answers however long it goes on ("Yes.
	// Other than …", "agree, but …").
	corpusPlainAnswerRe = regexp.MustCompile(`^(?:yes|yep|yeah|agree|agreed|no|nope)(?: |$)`)
	corpusOtherRe       = regexp.MustCompile(`^(?:your call|up to you|you decide|you choose|you pick|whatever you (?:think|prefer|recommend)|whichever|i don't care|doesn't matter|not sure|i don't know|idk|what do you (?:think|recommend|suggest)|which (?:do|would) you (?:recommend|suggest|pick))(?: |$)`)
)

const (
	// corpusAnswerWords bounds a reply read as an answer by how it opens, and
	// corpusBareAnswerWords one that is an acknowledgement or a lone letter or digit.
	corpusAnswerWords     = 25
	corpusBareAnswerWords = 3
)

// corpusAnswerOf reads reply as an answer to a question: a yes, a no, a pick of an
// option, or a reply that leaves the decision open. ok is false when it reads as none.
func corpusAnswerOf(reply string) (CorpusAnswer, bool) {
	words := corpusReplyWords(reply)
	if len(words) == 0 {
		return "", false
	}
	s := strings.Join(words, " ")
	if len(words) > corpusAnswerWords {
		switch {
		case !corpusPlainAnswerRe.MatchString(s):
			return "", false
		case corpusNoRe.MatchString(s):
			return CorpusAnswerNo, true
		}
		return CorpusAnswerYes, true
	}
	weak := false
	for {
		m := corpusWeakOpenerRe.FindString(s)
		if m == "" {
			break
		}
		weak, s = true, s[len(m):]
	}
	switch {
	case corpusBarePickRe.MatchString(s):
		if len(words) <= corpusBareAnswerWords {
			return CorpusAnswerPick, true
		}
	case corpusBareNoRe.MatchString(s):
		if len(words) <= corpusBareAnswerWords {
			return CorpusAnswerNo, true
		}
	case corpusPickRe.MatchString(s):
		return CorpusAnswerPick, true
	case corpusYesRe.MatchString(s):
		return CorpusAnswerYes, true
	case corpusNoRe.MatchString(s):
		return CorpusAnswerNo, true
	case corpusOtherRe.MatchString(s):
		return CorpusAnswerOther, true
	}
	if weak && len(words) <= corpusBareAnswerWords {
		return CorpusAnswerYes, true
	}
	return "", false
}

// corpusReplyLabel labels a turn no question was raised for by the user's next message.
func corpusReplyLabel(reply string) (CorpusLabel, CorpusAnswer, string) {
	if a, ok := corpusAnswerOf(reply); ok {
		return CorpusAsk, a, "next message reads as an answer: " + string(a)
	}
	if len(corpusReplyWords(reply)) >= corpusLongReplyWords {
		return CorpusNotAsk, "", "next message is a long prompt"
	}
	return CorpusUnlabelled, "", "next message says neither"
}

// corpusInjectedRe matches the start of a "user" record the agent's harness wrote, not
// the user: a tagged block (a reminder, a shell command typed at the prompt and its
// output, a hook's output, a notification), the caveat before local commands, the
// summary a compacted session continues from, a message an orchestrator relays from
// another session under a rule or a "<<<" mark.
var corpusInjectedRe = regexp.MustCompile(`(?i)^(?:<[a-z][a-z0-9_-]*>|caveat: the messages below|this session is being continued from a previous conversation|[─━═]{3}|<<<)`)

// corpusReminderRe matches a reminder block the harness puts in a user's message.
var corpusReminderRe = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)

// corpusUserPrompt is what the user typed in a user message of a transcript: the text
// without the harness's reminder blocks and the bracketed notes an orchestrator opens a
// message with ("[Orchestrator: item 3 is idle] agree"). noted says such a note was
// dropped; ok is false when the harness wrote all of it.
func corpusUserPrompt(text string) (prompt string, noted, ok bool) {
	text = strings.TrimSpace(corpusReminderRe.ReplaceAllString(text, ""))
	for strings.HasPrefix(text, "[") {
		end := corpusBracketEnd(text)
		if end < 0 {
			return "", true, false // a note cut short: none of it is the user's
		}
		noted, text = true, strings.TrimSpace(text[end:])
	}
	if text == "" || corpusInjectedRe.MatchString(text) {
		return "", noted, false
	}
	return text, noted, true
}

// corpusBracketEnd is the index after the bracket that closes the one text opens with,
// -1 when none does.
func corpusBracketEnd(text string) int {
	depth := 0
	for i, r := range text {
		switch r {
		case '[':
			depth++
		case ']':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// corpusCutMark ends a text observe cut short, and corpusCutBytes is the least such a
// text is long: a cut reply has lost its closing, the part the detector reads.
const (
	corpusCutMark  = "…"
	corpusCutBytes = 32 << 10
)

// TranscriptCorpusRows is one row per turn of an agent's own session that ended normally
// with a final message: evs is the session's events in order, as internal/worker/observe
// parses a transcript (side chains, meta records, compaction summaries, tool results and
// slash commands are not in it). The label comes from the user's next prompt; a turn the
// harness started next (a background job's notification, an injected record) or that
// nothing follows is unlabelled. Rows carry the final message's id as TurnID.
func TranscriptCorpusRows(evs []protocol.AgentChatEvent) []CorpusRow {
	var rows []CorpusRow
	for i, e := range evs {
		if e.Kind != protocol.EventTurnEnd || (e.StopReason != "" && e.StopReason != protocol.StopEndTurn) {
			continue
		}
		msg, ok := transcriptFinalMessage(evs[:i])
		if !ok || strings.HasSuffix(msg.Text, corpusCutMark) && len(msg.Text) >= corpusCutBytes {
			continue
		}
		row := CorpusRow{Origin: CorpusOriginTranscript, TurnID: msg.MessageID, At: e.At, Tail: corpusTail(msg.Text), Detector: corpusDetect(msg.Text)}
		if strings.TrimSpace(row.Tail) == "" {
			continue
		}
		row.Label, row.Why = CorpusUnlabelled, "no later turn"
		for _, next := range evs[i+1:] {
			if next.Kind == protocol.EventUserMessage {
				if prompt, noted, ok := corpusUserPrompt(next.Text); ok {
					row.Label, row.Answer, row.Why = corpusReplyLabel(prompt)
					if noted && row.Label == CorpusNotAsk {
						// A long text after an orchestrator's note is as likely the
						// note's own payload as a prompt of the user's.
						row.Label, row.Why = CorpusUnlabelled, "long text after a harness note"
					}
					row.Reply = textutil.Clip(prompt, 240)
					break
				}
				// A record of the harness's: the user's own prompt may follow it,
				// unless the agent answers it first.
				continue
			}
			if next.Kind == protocol.EventNotice || next.Kind == protocol.EventMessage || next.Kind == protocol.EventToolCall || next.Kind == protocol.EventTurnEnd {
				row.Why = "next turn started by the harness"
				break
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// transcriptFinalMessage is the message the turn ending after evs closed with: the last
// thing the agent did, not a remark before a tool call that ended the turn.
func transcriptFinalMessage(evs []protocol.AgentChatEvent) (protocol.AgentChatEvent, bool) {
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Kind == protocol.EventMessage {
			return e, strings.TrimSpace(e.Text) != ""
		}
		if e.Kind == protocol.EventStatus || e.Kind == protocol.EventUsage || e.Kind == protocol.EventTitle || e.Kind == protocol.EventRateLimit {
			continue
		}
		break
	}
	return protocol.AgentChatEvent{}, false
}

// CorpusSplit is the part of a corpus a row falls in. Rules are tuned on the tune part
// only; the held-out part says whether a change generalizes.
type CorpusSplit string

const (
	CorpusSplitAll     CorpusSplit = "all"
	CorpusSplitTune    CorpusSplit = "tune"
	CorpusSplitHeldOut CorpusSplit = "heldout"
)

// corpusTuneShare is the share of files in the tune split, of 256.
const corpusTuneShare = 179 // 70%

// Split is the split r falls in: by a hash of the file (or chat) it came from, so a
// session is never on both sides.
func (r CorpusRow) Split() CorpusSplit {
	h := sha256.Sum256([]byte(textutil.FirstNonBlank(r.File, r.Chat)))
	if int(h[0]) < corpusTuneShare {
		return CorpusSplitTune
	}
	return CorpusSplitHeldOut
}

// FilterProseCorpus is the rows of split (all of them for CorpusSplitAll).
func FilterProseCorpus(rows []CorpusRow, split CorpusSplit) []CorpusRow {
	if split == CorpusSplitAll {
		return rows
	}
	var out []CorpusRow
	for _, r := range rows {
		if r.Split() == split {
			out = append(out, r)
		}
	}
	return out
}
