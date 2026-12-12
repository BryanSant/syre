package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

func TestObservedProseQuestionLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	// 1. Session starts working externally.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-prose-1",
		Agent:      "claude",
		Account:    "claude",
		Cwd:        "/tmp/repo",
		Status:     protocol.ChatStatusWorking,
		Source:     protocol.ObservedSourceTranscript,
		Activity:   protocol.ActivityNew,
		Title:      "Release 0.72 notes",
	})
	var ext store.Task
	waitFor(t, 3*time.Second, "observed task running", func() bool {
		got, err := cs.st.GetExternalTask(ctx, "w1", "obs-prose-1")
		if err != nil || got.Status != protocol.TaskStatusRunning {
			return false
		}
		ext = got
		return true
	})

	// 2. Turn settles to idle with a prose question in LastReplyTail -> creates a Decisions question
	// and promotes the observed task to waiting_input + ActivityAsking.
	replyWithQuestion := "The 0.72.0 release notes are drafted on branch tk-notes-0720.\n\nShould I push the tag and open the PR now?"
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID:    "obs-prose-1",
		Agent:         "claude",
		Account:       "claude",
		Cwd:           "/tmp/repo",
		Status:        protocol.ChatStatusIdle,
		Source:        protocol.ObservedSourceTranscript,
		Activity:      protocol.ActivityNew,
		Title:         "Release 0.72 notes",
		Settlement:    "Should I push the tag and open the PR now?",
		LastReplyTail: replyWithQuestion,
	})

	var q store.Question
	waitFor(t, 3*time.Second, "observed prose question created", func() bool {
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if err != nil || len(qs) != 1 {
			return false
		}
		q = qs[0]
		return true
	})
	if q.Source != store.QuestionSourceProse || q.ChatID != "" || q.TaskID != ext.ID {
		t.Fatalf("unexpected prose question: %+v", q)
	}
	if !strings.Contains(q.Prompt, "Should I push the tag") {
		t.Fatalf("prompt = %q", q.Prompt)
	}
	waitFor(t, 3*time.Second, "observed task waiting_input", func() bool {
		got, err := cs.st.GetTask(ctx, ext.ID)
		return err == nil && got.Status == protocol.TaskStatusWaitingInput
	})
	// The hub sets the activity after it stored the task's status.
	waitFor(t, 3*time.Second, "observed task asking", func() bool {
		act, ok := cs.h.sessionActivity("task:" + ext.ID)
		return ok && act.State == protocol.ActivityAsking
	})

	// GET /api/questions exposes observed metadata (observed, adopt_eligible, task_sid, task_title).
	code, raw := cs.api(t, http.MethodGet, "/api/questions", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/questions: %d %s", code, raw)
	}
	var listResp struct {
		Questions []question.View `json:"questions"`
	}
	if err := json.Unmarshal(raw, &listResp, protocol.JSONOptions); err != nil {
		t.Fatalf("decode questions: %v", err)
	}
	if len(listResp.Questions) != 1 {
		t.Fatalf("expected 1 question, got %d: %s", len(listResp.Questions), raw)
	}
	v := listResp.Questions[0]
	if !v.Observed || !v.AdoptEligible || v.TaskSID != ext.SID || v.TaskTitle != "Release 0.72 notes" {
		t.Fatalf("unexpected question view metadata: %+v", v)
	}

	// Direct /answer on an unadopted observed question is refused with 409.
	code, _ = cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/answer", map[string]any{"text": "yes"})
	if code != http.StatusConflict {
		t.Fatalf("direct answer on observed question: status=%d, want 409", code)
	}

	// 3. Unchanged idle resync (and hook idle_prompt without reply tail) keeps waiting_input and no duplicate.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-prose-1",
		Agent:      "claude",
		Cwd:        "/tmp/repo",
		Status:     protocol.ChatStatusIdle,
		Source:     protocol.ObservedSourceHook,
		Event:      "Notification",
	})
	time.Sleep(100 * time.Millisecond)
	if got, _ := cs.st.GetTask(ctx, ext.ID); got.Status != protocol.TaskStatusWaitingInput {
		t.Fatalf("hook idle report clobbered waiting_input: got %q", got.Status)
	}

	// 4. Dismiss ("Not waiting on me") closes the question and settles the task back to idle.
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/dismiss", nil)
	if code != http.StatusOK {
		t.Fatalf("POST dismiss: %d %s", code, raw)
	}
	waitFor(t, 3*time.Second, "task settled back to idle after dismiss", func() bool {
		got, err := cs.st.GetTask(ctx, ext.ID)
		return err == nil && got.Status == protocol.TaskStatusIdle
	})
	if act, ok := cs.h.sessionActivity("task:" + ext.ID); !ok || act.State != protocol.ActivityDone {
		t.Fatalf("activity after dismiss = (%+v, %v), want ActivityDone", act, ok)
	}

	// 5. Re-sending the same LastReplyTail (e.g. reconnect resync) must NOT resurrect the dismissed card.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID:    "obs-prose-1",
		Agent:         "claude",
		Account:       "claude",
		Cwd:           "/tmp/repo",
		Status:        protocol.ChatStatusIdle,
		Source:        protocol.ObservedSourceTranscript,
		Activity:      protocol.ActivityNew,
		Title:         "Release 0.72 notes",
		LastReplyTail: replyWithQuestion,
	})
	time.Sleep(100 * time.Millisecond)
	if qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}}); len(qs) != 0 {
		t.Fatalf("dismissed prose question resurrected: %+v", qs)
	}

	// 6. A new turn that settles with a plain statement (like TC89NV) creates NO question.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-prose-1", Agent: "claude", Cwd: "/tmp/repo",
		Status: protocol.ChatStatusWorking, Source: protocol.ObservedSourceTranscript, Activity: protocol.ActivityNew,
	})
	waitFor(t, 3*time.Second, "task running again", func() bool {
		got, err := cs.st.GetTask(ctx, ext.ID)
		return err == nil && got.Status == protocol.TaskStatusRunning
	})
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID:    "obs-prose-1",
		Agent:         "claude",
		Cwd:           "/tmp/repo",
		Status:        protocol.ChatStatusIdle,
		Source:        protocol.ObservedSourceTranscript,
		Activity:      protocol.ActivityNew,
		LastReplyTail: "The other two workers (Node tests in CI, the Windows failures) are still running.",
	})
	waitFor(t, 3*time.Second, "task idle after non-question reply", func() bool {
		got, err := cs.st.GetTask(ctx, ext.ID)
		return err == nil && got.Status == protocol.TaskStatusIdle
	})
	if qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}}); len(qs) != 0 {
		t.Fatalf("non-question reply created question: %+v", qs)
	}
}

func TestObservedExternalReplyClosesQuestionAndNativePromptSyncs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	// Genuine external blocking prompt (e.g. Claude waitingFor / permission_prompt) lands in Decisions.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-native-1",
		Agent:      "claude",
		Account:    "claude",
		Cwd:        "/tmp/repo",
		Status:     protocol.ChatStatusAwaitingDecision,
		Waiting:    "approve Bash: rm -rf dist",
		Source:     protocol.ObservedSourceTranscript,
		Activity:   protocol.ActivityNew,
		Title:      "Clean build",
	})
	var q store.Question
	waitFor(t, 3*time.Second, "observed prompt question created", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", "obs-native-1")
		if err != nil {
			return false
		}
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if err != nil || len(qs) != 1 {
			return false
		}
		q = qs[0]
		return true
	})
	if q.Source != store.QuestionSourceObserved || q.Prompt != "approve Bash: rm -rf dist" {
		t.Fatalf("unexpected observed prompt question: %+v", q)
	}

	// User responds externally -> session resumes working -> question auto-expires.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-native-1",
		Agent:      "claude",
		Cwd:        "/tmp/repo",
		Status:     protocol.ChatStatusWorking,
		Source:     protocol.ObservedSourceTranscript,
		Activity:   protocol.ActivityNew,
	})
	waitFor(t, 3*time.Second, "observed question auto-expired on working", func() bool {
		cur, err := cs.st.GetQuestion(ctx, q.ID)
		return err == nil && cur.Status == store.QuestionExpired
	})
}

func TestObservedAdoptAndReplyFlowAndConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	// Seed an observed task with a prose question.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-reply-1",
		Agent:      "claude",
		Account:    "claude",
		Cwd:        "/tmp/repo",
		Status:     protocol.ChatStatusWorking,
		Source:     protocol.ObservedSourceTranscript,
		Activity:   protocol.ActivityNew,
		Title:      "Tag release",
	})
	var ext store.Task
	waitFor(t, 3*time.Second, "task created", func() bool {
		got, err := cs.st.GetExternalTask(ctx, "w1", "obs-reply-1")
		if err != nil {
			return false
		}
		ext = got
		return true
	})
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID:    "obs-reply-1",
		Agent:         "claude",
		Account:       "claude",
		Cwd:           "/tmp/repo",
		Status:        protocol.ChatStatusIdle,
		Source:        protocol.ObservedSourceTranscript,
		Activity:      protocol.ActivityNew,
		Title:         "Tag release",
		LastReplyTail: "Ready to tag v0.72.0. Say go if you want me to push it?",
	})
	var q store.Question
	waitFor(t, 3*time.Second, "prose question created", func() bool {
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if err != nil || len(qs) != 1 {
			return false
		}
		q = qs[0]
		return true
	})

	// Simulate an active CLI with 1 background job on first call (409 conflict), then
	// allow adoption when force_stop=true.
	var sawForceStop atomic.Bool
	promptCh := make(chan protocol.AgentChatPrompt, 1)
	stopResp := make(chan struct{})
	defer close(stopResp)
	go func() {
		for {
			select {
			case <-stopResp:
				return
			case env := <-w.frames:
				switch env.Type {
				case protocol.MsgObservedAdopt:
					req, _ := protocol.DecodePayload[protocol.ObservedAdoptRequest](env)
					if !req.ForceStop {
						w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
							OK: false, ExternalID: req.ExternalID, SessionID: req.ExternalID,
							Agent: "claude", Account: "claude", Cwd: "/tmp/repo",
							Live: true, PID: 7777, Status: protocol.ChatStatusIdle, ActiveJobs: 1, CanStop: true,
							Reason: "This session is currently active (PID 7777).",
						})
					} else {
						sawForceStop.Store(true)
						w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
							OK: true, ExternalID: req.ExternalID, SessionID: req.ExternalID,
							Agent: "claude", Account: "claude", Cwd: "/tmp/repo", StoppedPID: 7777,
						})
					}
				case protocol.MsgObservedTranscript:
					w.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{
						ExternalID: "obs-reply-1",
						Available:  true,
						Events: []protocol.AgentChatEvent{
							{Seq: 1, Kind: protocol.EventMessage, TurnID: "t1", Text: "Ready to tag v0.72.0. Say go if you want me to push it?"},
						},
					})
				case protocol.MsgAgentChatPrompt:
					p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
					select {
					case promptCh <- p:
					default:
					}
				}
			}
		}
	}()

	// First call without force_stop -> 409 Conflict with adopt details; question stays open.
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{
		"text": "Go ahead and push the tag.",
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 conflict on busy CLI, got %d: %s", code, raw)
	}
	var conflictResp question.AdoptReplyResult
	if err := json.Unmarshal(raw, &conflictResp, protocol.JSONOptions); err != nil {
		t.Fatalf("decode 409: %v", err)
	}
	if conflictResp.Adopt == nil || conflictResp.Adopt.State != "conflict" || conflictResp.Adopt.PID != 7777 || conflictResp.Adopt.ActiveJobs != 1 || !conflictResp.Adopt.CanStop {
		t.Fatalf("unexpected conflict body: %+v", conflictResp)
	}
	if cur, _ := cs.st.GetQuestion(ctx, q.ID); !cur.Pending() {
		t.Fatalf("question must stay pending after 409 conflict: %+v", cur)
	}

	// The reply asks for a go-ahead: the question offers it as an option, and an option
	// the question does not have is refused before the session is touched.
	if len(q.Options) != 2 || q.Options[0].ID != "go_ahead" || q.Options[1].ID != "no" || q.Category != "prose:question_mark:confirm:elevated:deterministic" {
		t.Fatalf("observed confirm: category %q options %+v", q.Category, q.Options)
	}
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{"option_id": "option_9", "force_stop": true}); code != http.StatusBadRequest || sawForceStop.Load() {
		t.Fatalf("adopt-reply with an unknown option: %d %s (adopted: %v)", code, raw, sawForceStop.Load())
	}

	// Retry with force_stop=true and the option -> adopts, marks question answered, and
	// sends Syre's sentence for the option, with the typed note, to the worker.
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{
		"option_id":  "go_ahead",
		"text":       "Push the tag only.",
		"force_stop": true,
	})
	if code != http.StatusOK {
		t.Fatalf("adopt-reply force_stop: %d %s", code, raw)
	}
	var okResp question.AdoptReplyResult
	if err := json.Unmarshal(raw, &okResp, protocol.JSONOptions); err != nil {
		t.Fatalf("decode 200: %v", err)
	}
	if !sawForceStop.Load() || okResp.Adopt == nil || !okResp.Adopt.OK || okResp.Adopt.ChatID == "" || okResp.Question == nil {
		t.Fatalf("unexpected adopt-reply result: %+v", okResp)
	}
	if okResp.Question.Status != store.QuestionAnswered || okResp.Question.ChatID != okResp.Adopt.ChatID || okResp.Question.Answer == nil || okResp.Question.Answer.OptionID != "go_ahead" {
		t.Fatalf("question not bound & answered: %+v", okResp.Question)
	}
	select {
	case p := <-promptCh:
		if p.ChatID != okResp.Adopt.ChatID || !strings.Contains(p.Text, "Yes, go ahead.\n\nPush the tag only.") {
			t.Fatalf("delivered prompt = %+v", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MsgAgentChatPrompt after adopt-reply")
	}
}

// A native prompt the user dismissed stays dismissed while the session keeps showing it
// (its row is reported again for another reason), and is raised again once the session
// has worked in between.
func TestObservedPromptDismissedIsNotRaisedAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	prompt := protocol.ExternalSessionPayload{
		ExternalID: "obs-dismiss-1",
		Agent:      "claude",
		Account:    "claude",
		Cwd:        "/tmp/repo",
		Status:     protocol.ChatStatusAwaitingDecision,
		Waiting:    "approve Bash: rm -rf dist",
		Source:     protocol.ObservedSourceTranscript,
		Activity:   protocol.ActivityNew,
		Title:      "Clean build",
	}
	open := func() []store.Question {
		ext, err := cs.st.GetExternalTask(ctx, "w1", prompt.ExternalID)
		if err != nil {
			return nil
		}
		qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		return qs
	}
	w.send(protocol.MsgExternalSession, prompt)
	waitFor(t, 3*time.Second, "prompt question", func() bool { return len(open()) == 1 })
	first := open()[0]
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+first.ID+"/dismiss", nil); code != http.StatusOK {
		t.Fatalf("POST dismiss: %d %s", code, raw)
	}

	// The same prompt reported again, with nothing new in the session (its title changed).
	again := prompt
	again.Activity, again.Title = protocol.ActivityNone, "Clean the build output"
	w.send(protocol.MsgExternalSession, again)
	waitFor(t, 3*time.Second, "the repeated report", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", prompt.ExternalID)
		return err == nil && ext.Title == again.Title && ext.Status == protocol.TaskStatusWaitingInput
	})
	if qs := open(); len(qs) != 0 {
		t.Fatalf("dismissed prompt was raised again: %+v", qs)
	}

	// The session works, then shows the same prompt: that one is new.
	working := again
	working.Status, working.Waiting, working.Activity = protocol.ChatStatusWorking, "", protocol.ActivityNew
	w.send(protocol.MsgExternalSession, working)
	waitFor(t, 3*time.Second, "task running", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", prompt.ExternalID)
		return err == nil && ext.Status == protocol.TaskStatusRunning
	})
	w.send(protocol.MsgExternalSession, again)
	waitFor(t, 3*time.Second, "the prompt raised after new work", func() bool {
		qs := open()
		return len(qs) == 1 && qs[0].ID != first.ID
	})
}

// A native prompt's question ends when its session reports idle without having reported
// work in between (the prompt was refused, or the turn ended at once): an idle session
// shows no prompt, so the card and the task's waiting_input must not stay.
func TestObservedPromptQuestionEndsWhenSessionGoesIdle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-idle-1", Agent: "claude", Account: "claude", Cwd: "/tmp/repo",
		Status: protocol.ChatStatusAwaitingDecision, Waiting: "approve Bash: rm -rf dist",
		Source: protocol.ObservedSourceHook, Event: "Notification",
	})
	var q store.Question
	waitFor(t, 3*time.Second, "prompt question", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", "obs-idle-1")
		if err != nil {
			return false
		}
		qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if len(qs) != 1 {
			return false
		}
		q = qs[0]
		return true
	})

	// The turn ends (a Stop hook: idle, no reply tail).
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-idle-1", Agent: "claude", Cwd: "/tmp/repo",
		Status: protocol.ChatStatusIdle, Source: protocol.ObservedSourceHook, Event: "Stop",
	})
	waitFor(t, 3*time.Second, "prompt question expired", func() bool {
		cur, err := cs.st.GetQuestion(ctx, q.ID)
		return err == nil && cur.Status == store.QuestionExpired
	})
	waitFor(t, 3*time.Second, "task idle", func() bool {
		got, err := cs.st.GetTask(ctx, q.TaskID)
		return err == nil && got.Status == protocol.TaskStatusIdle
	})
	if act, ok := cs.h.sessionActivity("task:" + q.TaskID); ok && act.State == protocol.ActivityAsking {
		t.Fatalf("activity after the prompt went away = %+v, want not asking", act)
	}
}

// A prose question ends when its session's row turns to a conversation that has taken no
// prompt (a /clear syred saw as a ready row, not as a switch).
func TestObservedProseQuestionEndsWithItsConversation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	row := protocol.ExternalSessionPayload{
		ExternalID: "obs-clear-1", Agent: "claude", Account: "claude", Cwd: "/tmp/repo",
		Status: protocol.ChatStatusWorking, Source: protocol.ObservedSourceTranscript, Activity: protocol.ActivityNew,
	}
	w.send(protocol.MsgExternalSession, row)
	row.Status, row.LastReplyTail = protocol.ChatStatusIdle, "The notes are drafted.\n\nShould I push the tag and open the PR now?"
	w.send(protocol.MsgExternalSession, row)
	var q store.Question
	waitFor(t, 3*time.Second, "prose question", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", "obs-clear-1")
		if err != nil || ext.Status != protocol.TaskStatusWaitingInput {
			return false
		}
		qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if len(qs) != 1 {
			return false
		}
		q = qs[0]
		return true
	})

	row.Status, row.LastReplyTail, row.Activity = protocol.ChatStatusReady, "", protocol.ActivityNone
	w.send(protocol.MsgExternalSession, row)
	waitFor(t, 3*time.Second, "prose question expired", func() bool {
		cur, err := cs.st.GetQuestion(ctx, q.ID)
		return err == nil && cur.Status == store.QuestionExpired
	})
	if got, err := cs.st.GetTask(ctx, q.TaskID); err != nil || got.Status != protocol.TaskStatusIdle {
		t.Fatalf("task after the conversation ended = %q (%v), want idle", got.Status, err)
	}
}

// seedObservedProseQuestion reports an observed claude session extID on w1 that worked
// and settled on a question, and returns its task and the prose question raised.
func seedObservedProseQuestion(t *testing.T, cs *chatServer, w *fakeWorker, extID string) (store.Task, store.Question) {
	t.Helper()
	ctx := context.Background()
	row := protocol.ExternalSessionPayload{
		ExternalID: extID, Agent: "claude", Account: "claude", Cwd: "/tmp/repo", Title: "Tag release",
		Status: protocol.ChatStatusWorking, Source: protocol.ObservedSourceTranscript, Activity: protocol.ActivityNew,
	}
	w.send(protocol.MsgExternalSession, row)
	row.Status, row.LastReplyTail = protocol.ChatStatusIdle, "Ready to tag v0.72.0. Say go if you want me to push it?"
	w.send(protocol.MsgExternalSession, row)
	var ext store.Task
	var q store.Question
	waitFor(t, 3*time.Second, "observed prose question", func() bool {
		got, err := cs.st.GetExternalTask(ctx, "w1", extID)
		if err != nil {
			return false
		}
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: got.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if err != nil || len(qs) != 1 {
			return false
		}
		ext, q = got, qs[0]
		return true
	})
	return ext, q
}

// Two "Adopt and reply" calls for one question at once adopt its session once: the second
// is refused while the first is in flight, so the session never becomes two chats; the
// answered question belongs to the adopted chat.
func TestObservedAdoptReplyRunsOncePerSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))
	_, q := seedObservedProseQuestion(t, cs, w, "obs-once-1")

	// The machine holds its answer to the first adoption until the second call returned.
	asked := make(chan struct{}, 4)
	release := make(chan struct{})
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case env := <-w.frames:
				switch env.Type {
				case protocol.MsgObservedAdopt:
					req, _ := protocol.DecodePayload[protocol.ObservedAdoptRequest](env)
					asked <- struct{}{}
					select {
					case <-release:
					case <-done:
						return
					}
					w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
						OK: true, ExternalID: req.ExternalID, SessionID: req.ExternalID, Agent: "claude", Account: "claude", Cwd: "/tmp/repo",
					})
				case protocol.MsgObservedTranscript:
					w.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{ExternalID: "obs-once-1"})
				}
			}
		}
	}()

	type reply struct {
		code int
		raw  []byte
	}
	first := make(chan reply, 1)
	go func() {
		code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{"text": "go"})
		first <- reply{code, raw}
	}()
	select {
	case <-asked:
	case <-time.After(3 * time.Second):
		t.Fatal("the first adopt-reply never asked the machine")
	}

	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{"text": "go"})
	var second question.AdoptReplyResult
	if err := json.Unmarshal(raw, &second, protocol.JSONOptions); err != nil {
		t.Fatalf("decode the second reply: %v", err)
	}
	if code != http.StatusConflict || second.Adopt != nil || !strings.Contains(second.Error, "already being adopted") {
		t.Fatalf("second adopt-reply = %d %s, want 409 with only an error", code, raw)
	}

	close(release)
	var got reply
	select {
	case got = <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("the first adopt-reply never returned")
	}
	var ok question.AdoptReplyResult
	if err := json.Unmarshal(got.raw, &ok, protocol.JSONOptions); err != nil || got.code != http.StatusOK || ok.Adopt == nil || ok.Question == nil {
		t.Fatalf("first adopt-reply = %d %s (%v)", got.code, got.raw, err)
	}
	chats, err := cs.st.ListChatSessionsByWorker(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}
	adopted := 0
	for _, c := range chats {
		if c.AgentSessionID == "obs-once-1" {
			adopted++
		}
	}
	if adopted != 1 {
		t.Fatalf("chats of the adopted session = %d, want 1", adopted)
	}
	chat, err := cs.st.GetChatSession(ctx, ok.Adopt.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil || cur.Status != store.QuestionAnswered || cur.ChatID != chat.ID || cur.TaskID != chat.TaskID {
		t.Fatalf("answered question = %+v (%v), want it bound to chat %s", cur, err, chat.ID)
	}

	// The question is closed now: another call is refused with an error and no adoption.
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{"text": "go"})
	var closed question.AdoptReplyResult
	if err := json.Unmarshal(raw, &closed, protocol.JSONOptions); err != nil || code != http.StatusConflict || closed.Adopt != nil || closed.Error == "" {
		t.Fatalf("adopt-reply on an answered question = %d %s (%v), want 409 with only an error", code, raw, err)
	}
}

// A bare Notification hook ("Claude needs your permission", PendingCall == nil) must not
// downgrade an already-open identified permission prompt; and when no PendingCall is
// known, LastReplyTail is kept as fallback context so the card is never empty.
func TestObservedPermissionPromptKeptOverBareHookAndFallbackContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	call := &protocol.ObservedPendingCall{
		Tool:    "Bash",
		Action:  protocol.PermissionActionRun,
		Command: "rm -rf $X/$p",
		Summary: "Build jk and copy projects",
		Note:    "From general-purpose subagent: Scoreboard re-run",
	}
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID:  "obs-perm-keep",
		Agent:       "claude",
		Account:     "claude",
		Cwd:         "/tmp/repo",
		Status:      protocol.ChatStatusAwaitingDecision,
		Waiting:     "approve Bash",
		PendingCall: call,
		Source:      protocol.ObservedSourceTranscript,
		Activity:    protocol.ActivityNew,
		Title:       "Scoreboard re-run",
	})
	var permQ store.Question
	waitFor(t, 3*time.Second, "permission question created", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", "obs-perm-keep")
		if err != nil {
			return false
		}
		qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if len(qs) != 1 {
			return false
		}
		permQ = qs[0]
		return true
	})
	if permQ.Kind != store.QuestionKindPermission || permQ.Permission == nil || permQ.Permission.Note != call.Note {
		t.Fatalf("permission question = %+v", permQ)
	}

	// Now a bare Notification hook arrives with PendingCall == nil and no new work:
	// the richer permission prompt must stay open and not be downgraded.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "obs-perm-keep",
		Agent:      "claude",
		Cwd:        "/tmp/repo",
		Status:     protocol.ChatStatusAwaitingDecision,
		Summary:    "Claude needs your permission",
		Source:     protocol.ObservedSourceHook,
		Event:      "Notification",
	})
	time.Sleep(100 * time.Millisecond)
	cur, err := cs.st.GetQuestion(ctx, permQ.ID)
	if err != nil || cur.Status != store.QuestionOpen || cur.Kind != store.QuestionKindPermission {
		t.Fatalf("bare hook downgraded permission question: %+v (err=%v)", cur, err)
	}

	// When PendingCall is nil from the start, LastReplyTail populates Context.
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID:    "obs-prompt-ctx",
		Agent:         "claude",
		Account:       "claude",
		Cwd:           "/tmp/repo",
		Status:        protocol.ChatStatusAwaitingDecision,
		Waiting:       "Claude needs your permission",
		LastReplyTail: "About to run the release rehearsal script on bocabox.",
		Source:        protocol.ObservedSourceTranscript,
		Activity:      protocol.ActivityNew,
		Title:         "Release rehearsal",
	})
	var fallbackQ store.Question
	waitFor(t, 3*time.Second, "fallback prompt question", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", "obs-prompt-ctx")
		if err != nil {
			return false
		}
		qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
		if len(qs) != 1 {
			return false
		}
		fallbackQ = qs[0]
		return true
	})
	if fallbackQ.Context != "About to run the release rehearsal script on bocabox." {
		t.Fatalf("fallback prompt Context = %q", fallbackQ.Context)
	}
}

// Observed questions support on-demand earlier turns (GET /api/questions/{id}/turns) and
// read-only side conversations (POST /api/questions/{id}/ask) that fork the external
// session without adopting or closing the live CLI.
func TestObservedQuestionEarlierTurnsAndReadOnlySideChat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	acct := claudeAccount("claude", true)
	acct.Fork = true
	acct.Approvals = []protocol.AgentApprovalMode{
		{ID: protocol.ApprovalModePlan, Label: "Plan", Risk: 1},
		{ID: "default", Label: "Ask", Risk: 2},
	}
	w := cs.connectAgentWorker(t, "w1", "bocabox", acct)

	_, q := seedObservedProseQuestion(t, cs, w, "obs-side-1")

	openCh := make(chan protocol.AgentChatOpen, 1)
	stopResp := make(chan struct{})
	defer close(stopResp)
	go func() {
		for {
			select {
			case <-stopResp:
				return
			case env := <-w.frames:
				switch env.Type {
				case protocol.MsgObservedTranscript:
					w.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{
						ExternalID: "obs-side-1",
						Available:  true,
						Events: []protocol.AgentChatEvent{
							{Seq: 1, Kind: protocol.EventUserMessage, Text: "Prepare v0.72.0 release notes"},
							{Seq: 2, Kind: protocol.EventMessage, Text: "Drafted notes for v0.72.0 with the new Windows fix."},
							{Seq: 3, Kind: protocol.EventUserMessage, Text: "Is CI green?"},
							{Seq: 4, Kind: protocol.EventMessage, Text: "Ready to tag v0.72.0. Say go if you want me to push it?"},
						},
					})
				case protocol.MsgAgentChatOpen:
					open, _ := protocol.DecodePayload[protocol.AgentChatOpen](env)
					select {
					case openCh <- open:
					default:
					}
					w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
						ChatID: open.ChatID, Kind: protocol.EventSessionReady, AgentSessionID: "fork-session-1",
					})
				}
			}
		}
	}()

	// 1. GET /api/questions/{id}/turns fetches preceding turns from the observed transcript.
	code, raw := cs.api(t, http.MethodGet, "/api/questions/"+q.ID+"/turns", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /turns: %d %s", code, raw)
	}
	var turns question.ContextTurns
	if err := json.Unmarshal(raw, &turns, protocol.JSONOptions); err != nil {
		t.Fatalf("decode turns: %v", err)
	}
	if !turns.Available || len(turns.Turns) != 3 || turns.Turns[1].Text != "Drafted notes for v0.72.0 with the new Windows fix." {
		t.Fatalf("turns = %+v", turns)
	}

	// 2. POST /api/questions/{id}/ask opens a read-only fork of the observed session without adopting it.
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/ask", map[string]any{
		"text": "What commit does v0.72.0 point at?",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /ask on observed question: %d %s", code, raw)
	}
	select {
	case open := <-openCh:
		if open.ForkFrom != "obs-side-1" || open.ApprovalMode != protocol.ApprovalModePlan {
			t.Fatalf("observed side-chat open = %+v, want ForkFrom=obs-side-1 ApprovalMode=plan", open)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MsgAgentChatOpen for observed side chat")
	}
	// The observed question itself remains open and unadopted.
	cur, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil || !cur.Pending() || cur.ChatID != "" || cur.Thread == nil || cur.Thread.Answerer != store.AnswererFork {
		t.Fatalf("observed question after side chat = %+v (err=%v)", cur, err)
	}
}
