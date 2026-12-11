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
	if act, ok := cs.h.sessionActivity("task:" + ext.ID); !ok || act.State != protocol.ActivityAsking {
		t.Fatalf("activity = (%+v, %v), want ActivityAsking", act, ok)
	}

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

	// Retry with force_stop=true -> adopts, marks question answered, and sends prompt to worker!
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{
		"text":       "Go ahead and push the tag.",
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
	if okResp.Question.Status != store.QuestionAnswered || okResp.Question.ChatID != okResp.Adopt.ChatID {
		t.Fatalf("question not bound & answered: %+v", okResp.Question)
	}
	select {
	case p := <-promptCh:
		if p.ChatID != okResp.Adopt.ChatID || !strings.Contains(p.Text, "Go ahead and push the tag.") {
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
