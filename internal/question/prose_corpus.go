package question

import (
	"bufio"
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// The prose corpus measures the prose-question detector offline (`syre prose-corpus`,
// docs/design/agent-chat.md "Measuring the prose detector"). It reads a copy of a hub
// database: every agent-chat turn that ended normally becomes a row with the closing
// tail of the turn's final answer, what the detector says about it, and a weak label
// from what happened next. Saved as JSONL, the same rows are replayed through a later
// detector, so before and after numbers compare like with like.
//
// The labels are weak: they come from what the user did, not from reading the text. A
// dismissed card may have been a real question the user did not care about, a "yes" may
// answer something said earlier, and a turn Syre started next says nothing of whether
// the agent was asking. A sample is read by hand before the numbers are trusted.

// CorpusLabel is the weak label of a corpus row.
type CorpusLabel string

const (
	// CorpusFalsePositive: a prose question was raised and the user dismissed it.
	CorpusFalsePositive CorpusLabel = "false_positive"
	// CorpusTruePositive: a prose question was raised and answered.
	CorpusTruePositive CorpusLabel = "true_positive"
	// CorpusMissedAsk: none was raised and the user's next message was a short yes, no
	// or pick of an option.
	CorpusMissedAsk CorpusLabel = "missed_ask"
	// CorpusTrueNegative: none was raised and the next turn was started by Syre, or by a
	// long message from the user.
	CorpusTrueNegative CorpusLabel = "true_negative"
	// CorpusAsk and CorpusNotAsk label a turn of an agent's own transcript, where no
	// question was raised whatever the detector says: the user's next message reads as
	// an answer (CorpusRow.Answer says which kind), or is a long new prompt.
	CorpusAsk    CorpusLabel = "ask"
	CorpusNotAsk CorpusLabel = "not_ask"
	// CorpusUnlabelled: what happened next says nothing either way.
	CorpusUnlabelled CorpusLabel = "unlabelled"
)

// corpusLabels lists every label in the order a summary prints them.
var corpusLabels = []CorpusLabel{CorpusTruePositive, CorpusMissedAsk, CorpusAsk, CorpusFalsePositive, CorpusTrueNegative, CorpusNotAsk, CorpusUnlabelled}

// asked reports whether l says the agent was asking (ok false: the label says nothing).
func (l CorpusLabel) asked() (asked, ok bool) {
	switch l {
	case CorpusTruePositive, CorpusMissedAsk, CorpusAsk:
		return true, true
	case CorpusFalsePositive, CorpusTrueNegative, CorpusNotAsk:
		return false, true
	case CorpusUnlabelled:
	}
	return false, false
}

// CorpusOrigin is where a corpus row's reply came from.
type CorpusOrigin string

const (
	// CorpusOriginChat: a turn of a chat Syre runs.
	CorpusOriginChat CorpusOrigin = "chat"
	// CorpusOriginObserved: the reply of an observed session. The database keeps such a
	// reply's tail only on the question it raised, so these rows are all detections.
	CorpusOriginObserved CorpusOrigin = "observed"
	// CorpusOriginTranscript: a turn of an agent's own session transcript (TranscriptCorpusRows).
	CorpusOriginTranscript CorpusOrigin = "transcript"
)

// CorpusDetection is what the detector says about a row's tail.
type CorpusDetection struct {
	Matched        bool       `json:"matched"`
	Rule           ProseRule  `json:"rule,omitempty"`
	Shape          ProseShape `json:"shape,omitempty"`
	Prompt         string     `json:"prompt,omitempty"`
	Recommendation string     `json:"recommendation,omitempty"`
	Options        []string   `json:"options,omitempty"`
	// Recommended is the label of the option marked recommended.
	Recommended string `json:"recommended,omitempty"`
	// Stakes and Source are the question's stakes and who gave it its shape.
	Stakes ProseStakes      `json:"stakes,omitempty"`
	Source ProseShapeSource `json:"source,omitempty"`
}

// CorpusRow is one reply of the corpus.
type CorpusRow struct {
	Origin CorpusOrigin `json:"origin"`
	Chat   string       `json:"chat,omitempty"` // the chat's sid
	// File names the transcript a row was read from, by a hash of its path.
	File   string    `json:"file,omitempty"`
	Agent  string    `json:"agent,omitempty"`
	TurnID string    `json:"turn_id,omitempty"`
	Seq    int64     `json:"seq,omitempty"` // the turn_end event
	At     time.Time `json:"at,omitzero"`
	// Tail is the closing paragraphs of the reply (code blocks and quotes dropped): all
	// the detector reads.
	Tail  string      `json:"tail"`
	Label CorpusLabel `json:"label"`
	// Why says what the label was read from.
	Why string `json:"why,omitempty"`
	// Reply is the answer or the user's next message, clipped.
	Reply string `json:"reply,omitempty"`
	// Answer is the kind of answer Reply reads as, "" when it reads as none.
	Answer CorpusAnswer `json:"answer,omitempty"`
	// Raised is the category of the question the hub raised at the time, "" when none.
	Raised   string          `json:"raised,omitempty"`
	Detector CorpusDetection `json:"detector"`
	// Classifier is what the classifier pipeline did with the row (ClassifyProseCorpus);
	// nil when the pre-filter did not send it to the model, or the pipeline was not run.
	Classifier *CorpusClassification `json:"classifier,omitempty"`
}

// corpusTailParas is how many closing paragraphs a row keeps: one more than the
// detector walks back over, so a replay reads what the hub read.
const corpusTailParas = 4

// corpusTail is the closing paragraphs of text as the detector splits them.
func corpusTail(text string) string {
	paras := splitProseParagraphs(text)
	if len(paras) > corpusTailParas {
		paras = paras[len(paras)-corpusTailParas:]
	}
	parts := make([]string, len(paras))
	for i, p := range paras {
		parts[i] = p.raw
	}
	return strings.Join(parts, "\n\n")
}

// ReplayProseCorpus runs the current detector over rows' tails, replacing what an
// earlier detector said.
func ReplayProseCorpus(rows []CorpusRow) {
	for i := range rows {
		rows[i].Detector = corpusDetect(rows[i].Tail)
	}
}

var corpusReplyWordRe = regexp.MustCompile(`[\pL\pN']+`)

// corpusLongReplyWords is the least words of a prompt read as a new instruction.
const corpusLongReplyWords = 25

// corpusReplyWords is reply lower-cased, as its words.
func corpusReplyWords(reply string) []string {
	return corpusReplyWordRe.FindAllString(strings.ToLower(reply), -1)
}

// corpusQuestion is what the corpus reads of a stored question.
type corpusQuestion struct {
	chatID        string
	source        store.QuestionSource
	elicitationID string
	prompt        string
	context       string
	category      string
	status        store.QuestionStatus
	agent         string
	answer        *store.QuestionAnswer
	createdAt     time.Time
	closedAt      *time.Time
}

func (q corpusQuestion) answerKind() CorpusAnswer {
	a, _ := corpusAnswerOf(q.reply())
	return a
}

func (q corpusQuestion) reply() string {
	if q.answer == nil {
		return ""
	}
	return textutil.Clip(textutil.FirstNonBlank(q.answer.Text, q.answer.Label), 240)
}

// label is the weak label a raised prose question gives its reply.
func (q corpusQuestion) label() (CorpusLabel, string) {
	switch q.status {
	case store.QuestionDismissed:
		return CorpusFalsePositive, "question raised and dismissed"
	case store.QuestionAnswered:
		return CorpusTruePositive, "question raised and answered"
	case store.QuestionOpen, store.QuestionDelegated, store.QuestionExpired, store.QuestionCanceled:
	}
	return CorpusUnlabelled, "question raised, " + string(q.status)
}

// BuildProseCorpus reads the corpus from db, a hub database opened read-only (a copy:
// never a running hub's file). Rows come chat by chat in turn order, then the observed
// sessions' questions.
func BuildProseCorpus(ctx context.Context, db *sql.DB) ([]CorpusRow, error) {
	questions, err := corpusQuestions(ctx, db)
	if err != nil {
		return nil, err
	}
	byChat := map[string][]corpusQuestion{}
	for _, q := range questions {
		if q.chatID != "" {
			byChat[q.chatID] = append(byChat[q.chatID], q)
		}
	}
	// The chats CreateFromProse reads: an agent's, not a side conversation's, not a review's.
	chats, err := db.QueryContext(ctx, `SELECT id, sid, agent FROM chat_sessions
		WHERE backend = ? AND question_id = '' AND origin <> ? ORDER BY created_at, id`,
		store.ChatBackendAgent, store.ChatOriginReview)
	if err != nil {
		return nil, fmt.Errorf("read chats: %w", err)
	}
	type chat struct{ id, sid, agent string }
	var list []chat
	for chats.Next() {
		var c chat
		if err := chats.Scan(&c.id, &c.sid, &c.agent); err != nil {
			chats.Close()
			return nil, err
		}
		list = append(list, c)
	}
	chats.Close()
	if err := chats.Err(); err != nil {
		return nil, err
	}
	var rows []CorpusRow
	for _, c := range list {
		evs, err := corpusChatEvents(ctx, db, c.id)
		if err != nil {
			return nil, err
		}
		for _, r := range corpusChatRows(evs, byChat[c.id]) {
			r.Chat, r.Agent = c.sid, c.agent
			rows = append(rows, r)
		}
	}
	// An observed session's reply is kept only as the question it raised.
	for _, q := range questions {
		if !strings.HasPrefix(q.elicitationID, observedProsePrefix) {
			continue
		}
		tail := strings.TrimPrefix(textutil.FirstNonBlank(q.context, q.prompt), "…")
		label, why := q.label()
		rows = append(rows, CorpusRow{
			Origin: CorpusOriginObserved, Agent: q.agent, At: q.createdAt, Tail: corpusTail(tail),
			Label: label, Why: why, Reply: q.reply(), Answer: q.answerKind(), Raised: q.category, Detector: corpusDetect(tail),
		})
	}
	return rows, nil
}

func corpusQuestions(ctx context.Context, db *sql.DB) ([]corpusQuestion, error) {
	rs, err := db.QueryContext(ctx, `SELECT chat_id, source, elicitation_id, prompt, context, category, status,
		agent, answer_json, created_at, closed_at FROM questions ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("read questions: %w", err)
	}
	defer rs.Close()
	var out []corpusQuestion
	for rs.Next() {
		var (
			q               corpusQuestion
			answer, created string
			closed          sql.NullString
		)
		if err := rs.Scan(&q.chatID, &q.source, &q.elicitationID, &q.prompt, &q.context, &q.category, &q.status,
			&q.agent, &answer, &created, &closed); err != nil {
			return nil, err
		}
		if answer != "" {
			q.answer = &store.QuestionAnswer{}
			if json.Unmarshal([]byte(answer), q.answer) != nil {
				q.answer = nil
			}
		}
		q.createdAt = corpusTime(created)
		if closed.Valid {
			t := corpusTime(closed.String)
			q.closedAt = &t
		}
		out = append(out, q)
	}
	return out, rs.Err()
}

// corpusTime parses a stored timestamp (zero when it does not parse).
func corpusTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// corpusEvent is a chat event the corpus reads: the kinds that begin, end or speak in a turn.
type corpusEvent struct {
	seq    int64
	turnID string
	at     time.Time
	ev     protocol.AgentChatEvent
}

func corpusChatEvents(ctx context.Context, db *sql.DB, chatID string) ([]corpusEvent, error) {
	rs, err := db.QueryContext(ctx, `SELECT seq, turn_id, json, created_at FROM chat_events
		WHERE chat_id = ? AND kind IN (?, ?, ?, ?, ?, ?) ORDER BY seq`, chatID,
		protocol.EventUserMessage, protocol.EventSyreNote, protocol.EventMessage, protocol.EventMessageDelta,
		protocol.EventTurnEnd, protocol.EventError)
	if err != nil {
		return nil, fmt.Errorf("read chat events: %w", err)
	}
	defer rs.Close()
	var out []corpusEvent
	for rs.Next() {
		var (
			e           corpusEvent
			raw, stored string
		)
		if err := rs.Scan(&e.seq, &e.turnID, &raw, &stored); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &e.ev) != nil {
			continue
		}
		e.at = corpusTime(stored)
		out = append(out, e)
	}
	return out, rs.Err()
}

// corpusChatRows is one row per turn of a chat that ended normally with something said,
// the turns CreateFromProse reads. evs is the chat's events in order; questions are the
// chat's.
func corpusChatRows(evs []corpusEvent, questions []corpusQuestion) []CorpusRow {
	var rows []CorpusRow
	for i, e := range evs {
		if e.ev.Kind != protocol.EventTurnEnd || (e.ev.StopReason != "" && e.ev.StopReason != protocol.StopEndTurn) {
			continue
		}
		text := corpusTurnText(evs[:i], e.turnID)
		if strings.TrimSpace(text) == "" {
			continue
		}
		// The next turn's prompt, if the chat went on.
		var next *corpusEvent
		for j := i + 1; j < len(evs); j++ {
			if evs[j].ev.BeginsTurn() {
				next = &evs[j]
				break
			}
		}
		until := time.Time{}
		if next != nil {
			until = next.at
		}
		if corpusAskedOtherwise(questions, e.at) {
			continue
		}
		row := CorpusRow{Origin: CorpusOriginChat, TurnID: e.turnID, Seq: e.seq, At: e.at, Tail: corpusTail(text), Detector: corpusDetect(text)}
		if q, ok := corpusProseQuestionOf(questions, e.turnID, e.at, until); ok {
			row.Raised = q.category
			row.Label, row.Why = q.label()
			row.Reply, row.Answer = q.reply(), q.answerKind()
		} else {
			row.Label, row.Answer, row.Why, row.Reply = corpusUnraisedLabel(next)
		}
		rows = append(rows, row)
	}
	return rows
}

// corpusTurnText is the final answer of the turn that ends after evs, as
// Service.TurnAssistantText reads it.
func corpusTurnText(evs []corpusEvent, turnID string) string {
	var deltas []string
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if turnID != "" && e.turnID != "" && e.turnID != turnID {
			break
		}
		if e.ev.Kind == protocol.EventTurnEnd || e.ev.Kind == protocol.EventError || e.ev.BeginsTurn() {
			break
		}
		if e.ev.Text == "" {
			continue
		}
		if e.ev.Kind == protocol.EventMessage {
			return e.ev.Text
		}
		if e.ev.Kind == protocol.EventMessageDelta {
			deltas = append(deltas, e.ev.Text)
		}
	}
	slices.Reverse(deltas)
	return strings.Join(deltas, "")
}

// corpusAskedOtherwise reports whether the chat had an ask_user question or a prompt of
// the agent's own open at at: CreateFromProse raises nothing beside one.
func corpusAskedOtherwise(questions []corpusQuestion, at time.Time) bool {
	for _, q := range questions {
		if q.source == store.QuestionSourceProse || q.createdAt.After(at) {
			continue
		}
		if q.closedAt == nil || q.closedAt.After(at) {
			return true
		}
	}
	return false
}

// corpusProseQuestionOf is the prose question raised for the turn turnID that ended at
// at: the one keyed by the turn, else the one created before the next turn began (until;
// zero when the chat ended there).
func corpusProseQuestionOf(questions []corpusQuestion, turnID string, at, until time.Time) (corpusQuestion, bool) {
	for _, q := range questions {
		if q.source != store.QuestionSourceProse {
			continue
		}
		if turnID != "" && q.elicitationID == proseTurnPrefix+turnID {
			return q, true
		}
		if strings.HasPrefix(q.elicitationID, proseTurnPrefix) || strings.HasPrefix(q.elicitationID, observedProsePrefix) {
			continue
		}
		if !q.createdAt.Before(at) && (until.IsZero() || q.createdAt.Before(until)) {
			return q, true
		}
	}
	return corpusQuestion{}, false
}

// corpusUnraisedLabel labels a turn that raised no question by the prompt of the next
// turn (nil when the chat ended there).
func corpusUnraisedLabel(next *corpusEvent) (CorpusLabel, CorpusAnswer, string, string) {
	switch {
	case next == nil:
		return CorpusUnlabelled, "", "no later turn", ""
	case next.ev.Kind != protocol.EventUserMessage:
		return CorpusTrueNegative, "", "next turn started by Syre", ""
	}
	label, answer, why := corpusReplyLabel(next.ev.Text)
	switch label {
	case CorpusAsk:
		label = CorpusMissedAsk
	case CorpusNotAsk:
		label = CorpusTrueNegative
	case CorpusTruePositive, CorpusFalsePositive, CorpusMissedAsk, CorpusTrueNegative, CorpusUnlabelled:
	}
	return label, answer, "no question; " + why, textutil.Clip(next.ev.Text, 240)
}

// WriteProseCorpus writes rows as JSONL.
func WriteProseCorpus(w io.Writer, rows []CorpusRow) error {
	bw := bufio.NewWriter(w)
	for _, r := range rows {
		b, err := json.Marshal(r, json.Deterministic(true))
		if err != nil {
			return err
		}
		if _, err := bw.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// ReadProseCorpus reads rows written by WriteProseCorpus.
func ReadProseCorpus(r io.Reader) ([]CorpusRow, error) {
	var rows []CorpusRow
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for line := 1; sc.Scan(); line++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var row CorpusRow
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		rows = append(rows, row)
	}
	return rows, sc.Err()
}

// CorpusRuleStats is how one rule's matches are labelled.
type CorpusRuleStats struct {
	Rule    ProseRule
	Matches int
	// Asked and NotAsked count the matches whose label says the agent was, or was not,
	// asking; the rest are unlabelled.
	Asked, NotAsked int
	Shapes          map[ProseShape]int
}

// Precision is Asked over the labelled matches (ok false when there is none).
func (r CorpusRuleStats) Precision() (float64, bool) { return ratio(r.Asked, r.Asked+r.NotAsked) }

// CorpusSentence is a closing sentence and how many rows end with it.
type CorpusSentence struct {
	Text  string
	Count int
}

// CorpusSummary is the detector measured over a corpus.
type CorpusSummary struct {
	Rows int
	// Observed and Transcripts count the rows from observed sessions' questions and
	// from agents' own transcripts.
	Observed, Transcripts int
	Labels                map[CorpusLabel]int
	Rules                 []CorpusRuleStats // by rule name
	// Asked and NotAsked count the rows whose label says so; MatchedAsked and
	// MatchedNotAsked those of them the detector matches.
	Asked, NotAsked, MatchedAsked, MatchedNotAsked int
	// DecisionReplies counts asked rows whose reply was a yes, a no or a pick; OneClick
	// those of them the detector gives options to.
	DecisionReplies, OneClick int
	// Answers is, per kind of answer an asked row got, how the detector shaped the row
	// ("" for the rows it does not match): a yes or a no should meet a confirm, a pick
	// a choice.
	Answers map[CorpusAnswer]map[ProseShape]int
	// Unmatched are the closing sentences of the asks the detector does not match, most
	// frequent first.
	Unmatched []CorpusSentence
}

// Precision is the share of labelled matches that were asks; Recall the share of asks
// matched (ok false when there is nothing to divide by).
func (s CorpusSummary) Precision() (float64, bool) {
	return ratio(s.MatchedAsked, s.MatchedAsked+s.MatchedNotAsked)
}
func (s CorpusSummary) Recall() (float64, bool) { return ratio(s.MatchedAsked, s.Asked) }

// ShapeAccuracy is, of the matched asks answered with a yes, a no or a pick, the share
// whose shape fits the answer: confirm for a yes or a no, choice or multi for a pick.
func (s CorpusSummary) ShapeAccuracy() (float64, bool) {
	fit, all := 0, 0
	for _, a := range corpusAnswers {
		for shape, n := range s.Answers[a] {
			if shape == "" || a == CorpusAnswerOther {
				continue
			}
			all += n
			if (a == CorpusAnswerPick) == (shape == ProseShapeChoice || shape == ProseShapeMulti) && shape != ProseShapeOpen {
				fit += n
			}
		}
	}
	return ratio(fit, all)
}

func ratio(n, d int) (float64, bool) {
	if d == 0 {
		return 0, false
	}
	return float64(n) / float64(d), true
}

const corpusTopUnmatched = 25

// SummarizeProseCorpus measures rows' detections against their labels.
func SummarizeProseCorpus(rows []CorpusRow) CorpusSummary {
	sum := CorpusSummary{Rows: len(rows), Labels: map[CorpusLabel]int{}, Answers: map[CorpusAnswer]map[ProseShape]int{}}
	rules := map[ProseRule]*CorpusRuleStats{}
	unmatched := map[string]int{}
	for _, r := range rows {
		switch r.Origin {
		case CorpusOriginObserved:
			sum.Observed++
		case CorpusOriginTranscript:
			sum.Transcripts++
		case CorpusOriginChat:
		}
		sum.Labels[r.Label]++
		asked, labelled := r.Label.asked()
		if labelled && asked {
			sum.Asked++
			if r.Answer != "" {
				if sum.Answers[r.Answer] == nil {
					sum.Answers[r.Answer] = map[ProseShape]int{}
				}
				sum.Answers[r.Answer][r.Detector.Shape]++
			}
			if r.Answer == CorpusAnswerYes || r.Answer == CorpusAnswerNo || r.Answer == CorpusAnswerPick {
				sum.DecisionReplies++
				if r.Detector.Matched && len(r.Detector.Options) > 0 {
					sum.OneClick++
				}
			}
		} else if labelled {
			sum.NotAsked++
		}
		if !r.Detector.Matched {
			if labelled && asked {
				unmatched[corpusClosingSentence(r.Tail)]++
			}
			continue
		}
		rs := rules[r.Detector.Rule]
		if rs == nil {
			rs = &CorpusRuleStats{Rule: r.Detector.Rule, Shapes: map[ProseShape]int{}}
			rules[r.Detector.Rule] = rs
		}
		rs.Matches++
		rs.Shapes[r.Detector.Shape]++
		switch {
		case labelled && asked:
			rs.Asked++
			sum.MatchedAsked++
		case labelled:
			rs.NotAsked++
			sum.MatchedNotAsked++
		}
	}
	for _, rs := range rules {
		sum.Rules = append(sum.Rules, *rs)
	}
	slices.SortFunc(sum.Rules, func(a, b CorpusRuleStats) int { return cmp.Compare(a.Rule, b.Rule) })
	for text, n := range unmatched {
		sum.Unmatched = append(sum.Unmatched, CorpusSentence{Text: text, Count: n})
	}
	slices.SortFunc(sum.Unmatched, func(a, b CorpusSentence) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Text, b.Text))
	})
	if len(sum.Unmatched) > corpusTopUnmatched {
		sum.Unmatched = sum.Unmatched[:corpusTopUnmatched]
	}
	return sum
}

// corpusClosingSentence is the last sentence of tail, on one line and clipped.
func corpusClosingSentence(tail string) string {
	paras := splitProseParagraphs(tail)
	for i := len(paras) - 1; i >= 0; i-- {
		if sents := splitSentences(paras[i].raw); len(sents) > 0 {
			return textutil.Clip(sents[len(sents)-1], 160)
		}
	}
	return ""
}

// Write prints the summary as text.
func (s CorpusSummary) Write(w io.Writer) error {
	var b strings.Builder
	pct := func(v float64, ok bool) string {
		if !ok {
			return "n/a"
		}
		return fmt.Sprintf("%.0f%%", v*100)
	}
	fmt.Fprintf(&b, "rows: %d (%d from observed sessions, %d from agents' transcripts)\n", s.Rows, s.Observed, s.Transcripts)
	b.WriteString("weak labels (from what the user did next, not from reading the text):\n")
	for _, l := range corpusLabels {
		fmt.Fprintf(&b, "  %-15s %d\n", l, s.Labels[l])
	}
	fmt.Fprintf(&b, "detector: precision %s (%d of %d labelled matches were asks), recall %s (%d of %d asks matched)\n",
		pct(s.Precision()), s.MatchedAsked, s.MatchedAsked+s.MatchedNotAsked, pct(s.Recall()), s.MatchedAsked, s.Asked)
	fmt.Fprintf(&b, "one click: %d of %d asks answered with a yes, no or pick get options\n", s.OneClick, s.DecisionReplies)
	b.WriteString("answers of the asks against the shape the detector gave (rows, unmatched, confirm, choice, multi, open):\n")
	for _, a := range corpusAnswers {
		sh, n := s.Answers[a], 0
		for _, c := range sh {
			n += c
		}
		fmt.Fprintf(&b, "  %-6s %5d %5d %5d %5d %5d %5d\n", a, n, sh[""], sh[ProseShapeConfirm], sh[ProseShapeChoice], sh[ProseShapeMulti], sh[ProseShapeOpen])
	}
	fmt.Fprintf(&b, "shape accuracy: %s of the matched asks answered yes, no or pick (confirm for yes and no, choice or multi for a pick)\n", pct(s.ShapeAccuracy()))
	b.WriteString("per rule (matches, asks, not asks, precision, share of all asks, shapes):\n")
	for _, r := range s.Rules {
		shapes := make([]string, 0, len(r.Shapes))
		for shape, n := range r.Shapes {
			shapes = append(shapes, fmt.Sprintf("%s=%d", shape, n))
		}
		slices.Sort(shapes)
		fmt.Fprintf(&b, "  %-16s %5d %5d %5d  %-4s  %-4s  %s\n", r.Rule, r.Matches, r.Asked, r.NotAsked, pct(r.Precision()), pct(ratio(r.Asked, s.Asked)), strings.Join(shapes, " "))
	}
	if len(s.Unmatched) > 0 {
		b.WriteString("closing sentences of the asks the detector does not match:\n")
		for _, u := range s.Unmatched {
			fmt.Fprintf(&b, "  %3d  %s\n", u.Count, u.Text)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// corpusDetect is what the detector says about text.
func corpusDetect(text string) CorpusDetection {
	m, ok := detectProseQuestion(text)
	if !ok {
		return CorpusDetection{}
	}
	return corpusDetection(m)
}

// corpusDetection is match m as a corpus row keeps it.
func corpusDetection(m proseMatch) CorpusDetection {
	d := CorpusDetection{
		Matched: true, Rule: m.Rule, Shape: m.Shape, Prompt: m.Prompt, Recommendation: m.Recommendation,
		Stakes: m.stakes(""), Source: m.Source,
	}
	if m.Shape == ProseShapeOpen {
		// "You decide" answers nothing the user would have said: an open ask has no options.
		return d
	}
	for _, o := range proseQuestion(m, "").Options {
		d.Options = append(d.Options, o.Label)
		if o.Recommended {
			d.Recommended = o.Label
		}
	}
	return d
}
