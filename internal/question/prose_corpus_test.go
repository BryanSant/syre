package question

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// The corpus reads one row per turn that ended normally, labelled by what happened
// next, and the observed sessions' questions; a saved corpus replays through the
// detector and summarizes the same way.
func TestProseCorpus(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "syre.db")
	st, err := sqlitetest.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	chat := newTestChat(t, st, "corpus")
	review := newTestChat(t, st, "review")
	review.Origin = store.ChatOriginReview
	if err := st.UpdateChatSession(ctx, review); err != nil {
		t.Fatal(err)
	}

	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	seq := map[string]int64{}
	add := func(cs store.ChatSession, ev protocol.AgentChatEvent) time.Time {
		t.Helper()
		at = at.Add(time.Minute)
		seq[cs.ID]++
		ev.ChatID, ev.Seq = cs.ID, seq[cs.ID]
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendChatEvent(ctx, store.ChatEvent{ChatID: cs.ID, Seq: ev.Seq, TurnID: ev.TurnID, Kind: ev.Kind, JSON: string(raw), CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
		return at
	}
	// turn stores a turn: its prompt (a user's message, or Syre's note when user is ""),
	// the agent's answer and how it ended. It returns when it ended.
	turn := func(cs store.ChatSession, id, user, answer string, stop protocol.StopReason) time.Time {
		t.Helper()
		if user != "" {
			add(cs, protocol.AgentChatEvent{Kind: protocol.EventUserMessage, TurnID: id, Text: user})
		} else {
			add(cs, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: id, Text: "[SYRE PULSE]", StartsTurn: true})
		}
		add(cs, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: id, Text: answer})
		return add(cs, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: id, StopReason: stop})
	}
	raise := func(q store.Question, status store.QuestionStatus, created time.Time, answer string) {
		t.Helper()
		q.Kind, q.Source, q.Status, q.CreatedAt = store.QuestionKindQuestion, store.QuestionSourceProse, status, created
		if answer != "" {
			q.Answer = &store.QuestionAnswer{Text: answer, At: created}
		}
		if status != store.QuestionOpen {
			closed := created.Add(time.Second)
			q.ClosedAt = &closed
		}
		if _, err := st.CreateQuestion(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	long := strings.Repeat("Now look at the importer and tell me why it drops rows with a trailing comma. ", 3)
	// t1: asked, raised and answered. t2: a courtesy closer, raised (by an earlier
	// detector) and dismissed. t3: nothing raised, the user says "go". t4: nothing
	// raised, a long new prompt follows. t5: nothing raised, Syre starts the next turn.
	// t6: stopped by the user (not a row). t7: the last turn, nothing after it.
	end := turn(chat, "t1", "start", "The patch is ready.\n\n```go\nx := a ? b : c\n```\n\nShould I commit and push?", protocol.StopEndTurn)
	raise(store.Question{ChatID: chat.ID, ElicitationID: proseTurnPrefix + "t1", Prompt: "Should I commit and push?", Category: "prose:question_mark"}, store.QuestionAnswered, end, "yes")
	end = turn(chat, "t2", "yes", "Pushed. Does that make sense?", protocol.StopEndTurn)
	raise(store.Question{ChatID: chat.ID, ElicitationID: proseTurnPrefix + "t2", Prompt: "Does that make sense?", Category: "prose:question_mark"}, store.QuestionDismissed, end, "")
	turn(chat, "t3", "what is left", "The fix is a two-line change. Say go to implement that fix.", "")
	turn(chat, "t4", "Go", "Implemented and tested.", protocol.StopEndTurn)
	turn(chat, "t5", long, "The importer splits on every comma. Fixed.", protocol.StopEndTurn)
	turn(chat, "t6", "", "Checking the board", protocol.StopCanceled)
	turn(chat, "t7", "and now", "I recommend we delete the old importer.", protocol.StopEndTurn)
	// A review's chat is not read, whatever it says.
	turn(review, "r1", "review this", "Should I approve?", protocol.StopEndTurn)
	// An observed session's reply is kept as the question it raised.
	raise(store.Question{TaskID: "task-observed", ElicitationID: observedKey(observedProsePrefix, "x"), Agent: "claude",
		Prompt: "Want me to tag the release?", Context: "The changelog is written.\n\nWant me to tag the release?", Category: "prose:question_mark"}, store.QuestionDismissed, at, "")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sqlite.OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := BuildProseCorpus(ctx, db)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		turn    string
		origin  CorpusOrigin
		label   CorpusLabel
		reply   string
		matched bool
		rule    ProseRule
		shape   ProseShape
	}
	wants := []want{
		{"t1", CorpusOriginChat, CorpusTruePositive, "yes", true, proseRuleQuestionMark, ProseShapeConfirm},
		{"t2", CorpusOriginChat, CorpusFalsePositive, "", false, "", ""},
		{"t3", CorpusOriginChat, CorpusMissedAsk, "Go", true, proseRuleHandoffPhrase, ProseShapeConfirm},
		{"t4", CorpusOriginChat, CorpusTrueNegative, strings.TrimSpace(long), false, "", ""},
		{"t5", CorpusOriginChat, CorpusTrueNegative, "", false, "", ""},
		{"t7", CorpusOriginChat, CorpusUnlabelled, "", true, proseRuleRecommendation, ProseShapeConfirm},
		{"", CorpusOriginObserved, CorpusFalsePositive, "", true, proseRuleQuestionMark, ProseShapeConfirm},
	}
	if len(rows) != len(wants) {
		t.Fatalf("%d rows, want %d: %+v", len(rows), len(wants), rows)
	}
	for i, w := range wants {
		r := rows[i]
		if r.TurnID != w.turn || r.Origin != w.origin || r.Label != w.label || r.Detector.Matched != w.matched ||
			r.Detector.Rule != w.rule || r.Detector.Shape != w.shape {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
		if !strings.HasPrefix(w.reply, strings.TrimSuffix(r.Reply, "…")) || (w.reply == "") != (r.Reply == "") {
			t.Errorf("row %d reply = %q, want %q", i, r.Reply, w.reply)
		}
	}
	// The tail keeps what the detector reads: no code block, the closing paragraphs.
	if got, want := rows[0].Tail, "The patch is ready.\n\nShould I commit and push?"; got != want {
		t.Errorf("tail = %q, want %q", got, want)
	}
	if rows[0].Raised != "prose:question_mark" || rows[0].Chat != chat.SID || !slices.Equal(rows[0].Detector.Options, []string{"Go ahead", "No"}) || rows[0].Detector.Recommended != "Go ahead" {
		t.Errorf("row 0 = %+v", rows[0])
	}

	// Saved and read back, the rows replay to the same detections and the same summary.
	var buf bytes.Buffer
	if err := WriteProseCorpus(&buf, rows); err != nil {
		t.Fatal(err)
	}
	saved, err := ReadProseCorpus(&buf)
	if err != nil || len(saved) != len(rows) {
		t.Fatalf("read back %d rows (err %v)", len(saved), err)
	}
	for i := range saved {
		saved[i].Detector = CorpusDetection{}
	}
	ReplayProseCorpus(saved)
	for i := range saved {
		if saved[i].Detector.Matched != rows[i].Detector.Matched || saved[i].Detector.Rule != rows[i].Detector.Rule || saved[i].Detector.Shape != rows[i].Detector.Shape {
			t.Errorf("replayed row %d = %+v, built %+v", i, saved[i].Detector, rows[i].Detector)
		}
	}
	sum := SummarizeProseCorpus(saved)
	// Asks: t1, t3 (both matched). Not asks: t2, t4, t5, observed (the observed one
	// matched: a dismissed card that still reads as a question).
	if sum.Rows != 7 || sum.Observed != 1 || sum.Asked != 2 || sum.NotAsked != 4 || sum.MatchedAsked != 2 || sum.MatchedNotAsked != 1 ||
		sum.DecisionReplies != 2 || sum.OneClick != 2 || len(sum.Unmatched) != 0 {
		t.Errorf("summary = %+v", sum)
	}
	if p, ok := sum.Precision(); !ok || p < 0.66 || p > 0.67 {
		t.Errorf("precision = %v, %v", p, ok)
	}
	if r, ok := sum.Recall(); !ok || r != 1 {
		t.Errorf("recall = %v, %v", r, ok)
	}
	var out bytes.Buffer
	if err := sum.Write(&out); err != nil || !strings.Contains(out.String(), "question_mark") || !strings.Contains(out.String(), "recall 100%") {
		t.Errorf("summary text (err %v):\n%s", err, out.String())
	}

	// A missed ask the detector does not match is listed by its closing sentence.
	missed := SummarizeProseCorpus([]CorpusRow{
		{Label: CorpusMissedAsk, Tail: "All done.\n\nThe rest can wait until Monday.", Reply: "ok"},
		{Label: CorpusMissedAsk, Tail: "The rest can wait until Monday.", Reply: "ok"},
	})
	if len(missed.Unmatched) != 1 || missed.Unmatched[0] != (CorpusSentence{Text: "The rest can wait until Monday.", Count: 2}) {
		t.Errorf("unmatched = %+v", missed.Unmatched)
	}
	if _, ok := missed.Precision(); ok {
		t.Error("precision of no matches is a number")
	}
}

func TestCorpusAnswerOf(t *testing.T) {
	t.Parallel()
	for reply, want := range map[string]CorpusAnswer{
		"yes": CorpusAnswerYes, "Yes.": CorpusAnswerYes, "go": CorpusAnswerYes, "Go ahead": CorpusAnswerYes,
		"do it": CorpusAnswerYes, "continue": CorpusAnswerYes, "ok go ahead": CorpusAnswerYes, "sounds good": CorpusAnswerYes,
		"ship it": CorpusAnswerYes, "y": CorpusAnswerYes, "agree": CorpusAnswerYes, "Agreed. Update the docs too": CorpusAnswerYes,
		"yes but first rebase onto main and rerun the whole suite":      CorpusAnswerYes,
		"Agree. " + strings.Repeat("And one more thing to record. ", 8): CorpusAnswerYes,
		"No. " + strings.Repeat("File a ticket for it instead. ", 8):    CorpusAnswerNo, "push it": CorpusAnswerYes, "sure": CorpusAnswerYes,
		"no": CorpusAnswerNo, "No, not yet": CorpusAnswerNo, "hold off": CorpusAnswerNo, "stop": CorpusAnswerNo,
		"option b": CorpusAnswerPick, "1": CorpusAnswerPick, "B": CorpusAnswerPick, "the second one": CorpusAnswerPick,
		"Do 1, 2 and 5": CorpusAnswerPick, "do both": CorpusAnswerPick, "go with the smaller one": CorpusAnswerPick,
		"your call": CorpusAnswerOther, "not sure, what do you think?": CorpusAnswerOther,
	} {
		if got, ok := corpusAnswerOf(reply); !ok || got != want {
			t.Errorf("corpusAnswerOf(%q) = %q, %v; want %q", reply, got, ok, want)
		}
	}
	for _, reply := range []string{"", "now refactor the importer", "why", "going to lunch", "noted", "commit and push",
		"stop the hub, wipe its state and reinstall the new build", "a few of the tests still fail on the laptop",
		"ok now fix the tests on the other branch",
		"go " + strings.Repeat("and then another thing ", 8)} {
		if got, ok := corpusAnswerOf(reply); ok {
			t.Errorf("corpusAnswerOf(%q) = %q, want none", reply, got)
		}
	}
}

func TestCorpusUserPrompt(t *testing.T) {
	t.Parallel()
	if got, noted, ok := corpusUserPrompt("<system-reminder>\nnote\n</system-reminder>\nyes, do it"); !ok || noted || got != "yes, do it" {
		t.Errorf("reminder before a prompt = %q, %v, %v", got, noted, ok)
	}
	if got, noted, ok := corpusUserPrompt("[Orchestrator: item 3 is idle [since 9:00]] agree"); !ok || !noted || got != "agree" {
		t.Errorf("note before a prompt = %q, %v, %v", got, noted, ok)
	}
	for _, text := range []string{
		"<system-reminder>only this</system-reminder>", "<bash-input>ls</bash-input>", "<task-notification>done</task-notification>",
		"Caveat: The messages below were generated by the user while running local commands.",
		"This session is being continued from a previous conversation that ran out of context.",
		"[Orchestrator: item 3 is idle]", "[Orchestrator: a note cut short", "──── From: another session\nplease review", "<<< chat:1234\nhello",
	} {
		if got, _, ok := corpusUserPrompt(text); ok {
			t.Errorf("corpusUserPrompt(%q) = %q, want a harness record", text, got)
		}
	}
}

// TestTranscriptCorpusRows: a transcript's turns become rows labelled by the user's next
// prompt, whatever the detector says of them.
func TestTranscriptCorpusRows(t *testing.T) {
	t.Parallel()
	msg := func(id, text string) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: id, Text: text}
	}
	user := func(text string) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: text}
	}
	end := func(reason protocol.StopReason) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: reason}
	}
	status := protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle}
	tool := protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "t1"}}
	long := "now port the importer to the new store and " + strings.Repeat("keep every old test passing and ", 6) + "report back"
	evs := []protocol.AgentChatEvent{
		user("fix the flaky test"),
		msg("m0", "Looking at the test first."), tool,
		msg("m1", "The patch is ready and the tests pass. Should I commit and push?"), end(protocol.StopEndTurn), status,
		user("<system-reminder>be brief</system-reminder>"), // the harness's, skipped
		user("yes, push it"),
		msg("m2", "Pushed. All checks are green."), end(protocol.StopEndTurn), status,
		user("[Orchestrator: your notes changed] " + long), // a note's payload, or a prompt: unlabelled
		msg("m2b", "Noted."), end(protocol.StopEndTurn), status,
		user(long),
		msg("m3", "Ported. Which of the two old adapters should I delete?"), end(""), status,
		{Kind: protocol.EventNotice, Text: "background job ended"}, // the harness wakes the agent
		msg("m4", "The job finished. Say go and I'll merge."), end(protocol.StopEndTurn), status,
		user("what does the job log say?"),
		msg("m5", "It says nothing unusual."), end(protocol.StopCanceled), // interrupted: no row
		user("option b"),
		msg("m6", "Working on it."), tool, end(protocol.StopEndTurn), // ended on a tool call: no row
		user("b"),
		msg("m7", "Done with b. Two ways to ship it:\n\n1. Tag now.\n2. Wait for the nightly.\n\nWhich do you prefer?"), end(protocol.StopEndTurn),
		user("the second one"),
		msg("m8", "Waiting for the nightly."), end(protocol.StopEndTurn),
	}
	rows := TranscriptCorpusRows(evs)
	type want struct {
		id      string
		label   CorpusLabel
		answer  CorpusAnswer
		matched bool
		shape   ProseShape
	}
	wants := []want{
		{"m1", CorpusAsk, CorpusAnswerYes, true, ProseShapeConfirm},
		{"m2", CorpusUnlabelled, "", false, ""},
		{"m2b", CorpusNotAsk, "", false, ""},
		{"m3", CorpusUnlabelled, "", true, ProseShapeOpen},
		{"m4", CorpusUnlabelled, "", true, ProseShapeConfirm},
		{"m7", CorpusAsk, CorpusAnswerPick, true, ProseShapeChoice},
		{"m8", CorpusUnlabelled, "", false, ""},
	}
	if len(rows) != len(wants) {
		t.Fatalf("rows = %d, want %d: %+v", len(rows), len(wants), rows)
	}
	for i, w := range wants {
		r := rows[i]
		if r.TurnID != w.id || r.Origin != CorpusOriginTranscript || r.Label != w.label || r.Answer != w.answer ||
			r.Detector.Matched != w.matched || r.Detector.Shape != w.shape {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
	}
	if rows[0].Reply != "yes, push it" {
		t.Errorf("reply = %q: the harness's reminder was not skipped", rows[0].Reply)
	}
	sum := SummarizeProseCorpus(rows)
	if sum.Transcripts != 7 || sum.Asked != 2 || sum.NotAsked != 1 || sum.MatchedAsked != 2 || sum.DecisionReplies != 2 || sum.OneClick != 2 ||
		sum.Answers[CorpusAnswerYes][ProseShapeConfirm] != 1 || sum.Answers[CorpusAnswerPick][ProseShapeChoice] != 1 {
		t.Errorf("summary = %+v", sum)
	}
	if acc, ok := sum.ShapeAccuracy(); !ok || acc != 1 {
		t.Errorf("shape accuracy = %v, %v", acc, ok)
	}
}

// TestCorpusSplit: a file's rows all fall on one side, and both sides get files.
func TestCorpusSplit(t *testing.T) {
	t.Parallel()
	var rows []CorpusRow
	for i := range 200 {
		file := fmt.Sprintf("file-%d", i)
		rows = append(rows, CorpusRow{File: file, TurnID: "a"}, CorpusRow{File: file, TurnID: "b"})
	}
	tune, held := FilterProseCorpus(rows, CorpusSplitTune), FilterProseCorpus(rows, CorpusSplitHeldOut)
	if len(tune)+len(held) != len(rows) || len(FilterProseCorpus(rows, CorpusSplitAll)) != len(rows) {
		t.Fatalf("tune %d + held out %d != %d", len(tune), len(held), len(rows))
	}
	if len(tune) < 240 || len(tune) > 320 {
		t.Errorf("tune = %d of %d rows, want about 70%%", len(tune), len(rows))
	}
	side := map[string]CorpusSplit{}
	for _, r := range rows {
		if s, ok := side[r.File]; ok && s != r.Split() {
			t.Fatalf("file %s is on both sides", r.File)
		}
		side[r.File] = r.Split()
	}
}
