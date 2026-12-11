package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

// observedPermissionPrompt reports observed session extID stopped at a native permission
// prompt for call (nil: a prompt whose call is not known) and returns its question.
func observedPermissionPrompt(t *testing.T, cs *chatServer, w *fakeWorker, extID string, call *protocol.ObservedPendingCall) store.Question {
	t.Helper()
	ctx := context.Background()
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: extID, Agent: "claude", Account: "claude", Cwd: "/tmp/repo",
		Status: protocol.ChatStatusAwaitingDecision, Waiting: "approve Bash", PendingCall: call,
		Source: protocol.ObservedSourceTranscript, Activity: protocol.ActivityNew, Title: "Clean build",
	})
	var q store.Question
	waitFor(t, 3*time.Second, "observed prompt question created", func() bool {
		ext, err := cs.st.GetExternalTask(ctx, "w1", extID)
		if err != nil {
			return false
		}
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{TaskID: ext.ID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}})
		if err != nil || len(qs) != 1 {
			return false
		}
		q = qs[0]
		return true
	})
	return q
}

// adoptingWorker answers w's adoption requests as a machine whose CLI stops when asked
// (a session at a prompt is live: the first, unforced request is refused) and returns
// the turns the hub then sends the adopted chat.
func adoptingWorker(t *testing.T, w *fakeWorker, extID string) <-chan protocol.AgentChatPrompt {
	t.Helper()
	prompts := make(chan protocol.AgentChatPrompt, 4)
	responds := make(chan struct{})
	t.Cleanup(func() { close(responds) })
	go func() {
		for {
			select {
			case <-responds:
				return
			case env := <-w.frames:
				switch env.Type {
				case protocol.MsgObservedAdopt:
					req, _ := protocol.DecodePayload[protocol.ObservedAdoptRequest](env)
					res := protocol.ObservedAdoptResult{ExternalID: req.ExternalID, SessionID: req.ExternalID, Agent: "claude", Account: "claude", Cwd: "/tmp/repo"}
					if req.ForceStop {
						res.OK, res.StoppedPID = true, 7777
					} else {
						res.Live, res.PID, res.Status, res.CanStop = true, 7777, protocol.ChatStatusAwaitingDecision, true
						res.Reason = "This session is currently active (PID 7777)."
					}
					w.sendWithID(protocol.MsgObservedAdopt, env.ID, res)
				case protocol.MsgObservedTranscript:
					w.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{ExternalID: extID})
				case protocol.MsgAgentChatPrompt:
					p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
					prompts <- p
				case protocol.MsgAgentChatRespond:
					// The answer to the adopted chat's own permission prompt: read from the store.
				}
			}
		}
	}()
	return prompts
}

// adoptReply answers observed question id through adopt-reply, stopping the CLI.
func adoptReply(t *testing.T, cs *chatServer, id string, body map[string]any) question.AdoptReplyResult {
	t.Helper()
	body["force_stop"] = true
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+id+"/adopt-reply", body)
	if code != http.StatusOK {
		t.Fatalf("adopt-reply: %d %s", code, raw)
	}
	var res question.AdoptReplyResult
	if err := json.Unmarshal(raw, &res, protocol.JSONOptions); err != nil {
		t.Fatal(err)
	}
	if res.Adopt == nil || !res.Adopt.OK || res.Adopt.ChatID == "" || res.Question == nil {
		t.Fatalf("adopt-reply result: %+v", res)
	}
	return res
}

func nextPrompt(t *testing.T, prompts <-chan protocol.AgentChatPrompt) protocol.AgentChatPrompt {
	t.Helper()
	select {
	case p := <-prompts:
		return p
	case <-time.After(3 * time.Second):
		t.Fatal("no turn was sent to the adopted chat")
		return protocol.AgentChatPrompt{}
	}
}

// bashPermission is the permission prompt a managed claude chat raises for command.
func bashPermission(id, command string) *protocol.AgentElicitation {
	input, _ := json.Marshal(map[string]string{"command": command}, protocol.JSONOptions)
	return &protocol.AgentElicitation{
		ID: id, Kind: protocol.ElicitPermission,
		ToolCall: &protocol.AgentToolCall{ID: "toolu-" + id, Name: "Bash", Kind: protocol.ToolExecute, Status: protocol.ToolPending, Input: string(input)},
		Options: []protocol.AgentElicitationOption{
			{ID: "always", Label: "Always allow", Kind: protocol.OptionAllowAlways},
			{ID: "once", Label: "Allow", Kind: protocol.OptionAllowOnce},
			{ID: "deny", Label: "Deny", Kind: protocol.OptionRejectOnce},
		},
	}
}

var rmDist = &protocol.ObservedPendingCall{Tool: "Bash", Action: protocol.PermissionActionRun, Command: "rm -rf dist", Summary: "Remove the build output"}

// A native permission prompt whose call the machine identified is a permission question
// with Allow and Deny showing the call; one without stays a free-text question; and a
// prompt for another call is another question.
func TestObservedPermissionPromptQuestionShape(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))

	plain := observedPermissionPrompt(t, cs, w, "obs-shape-plain", nil)
	if plain.Kind != store.QuestionKindQuestion || len(plain.Options) != 0 || plain.Permission != nil || !plain.AllowText || plain.Prompt != "approve Bash" {
		t.Fatalf("prompt with no pending call = %+v", plain)
	}

	q := observedPermissionPrompt(t, cs, w, "obs-shape-1", rmDist)
	if q.Kind != store.QuestionKindPermission || q.Source != store.QuestionSourceObserved || q.ChatID != "" || !q.AllowText || q.Prompt != "rm -rf dist" {
		t.Fatalf("permission question = %+v", q)
	}
	p := q.Permission
	if p == nil || p.Tool != "Bash" || p.Action != protocol.PermissionActionRun || p.Command != "rm -rf dist" || p.Summary != "Remove the build output" || p.Raw != "" {
		t.Fatalf("permission = %+v", p)
	}
	if len(q.Options) != 2 || q.Options[0].ID != "observed_allow" || q.Options[0].Kind != protocol.OptionAllowOnce ||
		q.Options[1].ID != "observed_deny" || q.Options[1].Kind != protocol.OptionRejectOnce {
		t.Fatalf("options = %+v", q.Options)
	}

	// The same prompt text for another call: the first question ends, a new one shows it.
	other := *rmDist
	other.Command = "rm -rf node_modules"
	var next store.Question
	waitFor(t, 3*time.Second, "a question for the other call", func() bool {
		next = observedPermissionPrompt(t, cs, w, "obs-shape-1", &other)
		return next.ID != q.ID
	})
	if next.Permission == nil || next.Permission.Command != "rm -rf node_modules" {
		t.Fatalf("prompt for another call = %+v", next)
	}
	if old, _ := cs.st.GetQuestion(context.Background(), q.ID); old.Status != store.QuestionExpired {
		t.Fatalf("the earlier call's question is %s, want expired", old.Status)
	}

	// A call with nothing to tell it from another (no command, path or URL) offers no Allow.
	bare := observedPermissionPrompt(t, cs, w, "obs-shape-bare", &protocol.ObservedPendingCall{Tool: "mcp__github__create_issue", Action: protocol.PermissionActionOther})
	if bare.Kind != store.QuestionKindQuestion || len(bare.Options) != 0 || bare.Permission != nil {
		t.Fatalf("call with no target = %+v", bare)
	}
}

// Nothing answers an observed permission prompt by itself: not the Auto countdown that
// governs a managed chat's permission prompts, not Decision Autopilot, not a direct
// answer. Answering it adopts the session and closes the user's CLI.
func TestObservedPermissionPromptIsNeverAutoAnswered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))
	cs.h.questions.SetAutoPermissionDelay(20 * time.Millisecond)
	if _, err := cs.h.questions.SaveSettings(ctx, question.Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot}); err != nil {
		t.Fatal(err)
	}

	q := observedPermissionPrompt(t, cs, w, "obs-never-1", rmDist)
	time.Sleep(150 * time.Millisecond) // several countdowns' worth
	cur, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil || cur.Status != store.QuestionOpen || cur.Delegation != nil || cur.Answer != nil {
		t.Fatalf("observed permission question after the countdown = %+v (err %v)", cur, err)
	}
	if cs.h.questions.HasDelegationTimer(q.ID) {
		t.Fatal("a delivery timer is armed for an observed permission question")
	}
	if _, err := cs.h.questions.Answer(ctx, q.ID, question.AnswerInput{OptionID: "observed_allow"}); err == nil {
		t.Fatal("a direct answer was accepted: an observed prompt is answered by adopting only")
	}
	if _, err := cs.h.questions.Delegate(ctx, q.ID, false); err == nil {
		t.Fatal("an observed permission question was delegated to the orchestrator")
	}
	if cur, _ := cs.st.GetQuestion(ctx, q.ID); cur.Status != store.QuestionOpen {
		t.Fatalf("question is %s, want open", cur.Status)
	}
}

// Allow adopts the session, tells the agent to continue, and pre-approves exactly the
// call the prompt showed: the same call asked again is allowed once by the hub and
// recorded under the observed question; another call, and the same call a second time,
// go through the chat's permission mode.
func TestObservedAllowPreapprovesTheSameCallOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))
	q := observedPermissionPrompt(t, cs, w, "obs-allow-1", rmDist)
	prompts := adoptingWorker(t, w, "obs-allow-1")

	// A session at a prompt is live: without force_stop the adoption is the usual conflict.
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/adopt-reply", map[string]any{"option_id": "observed_allow"}); code != http.StatusConflict {
		t.Fatalf("adopt-reply on a live CLI: %d %s", code, raw)
	}
	res := adoptReply(t, cs, q.ID, map[string]any{"option_id": "observed_allow"})
	if a := res.Question.Answer; res.Question.Status != store.QuestionAnswered || a == nil || a.OptionID != "observed_allow" || a.Label != "Allow" {
		t.Fatalf("answered question = %+v", res.Question)
	}
	turn := nextPrompt(t, prompts)
	if turn.ChatID != res.Adopt.ChatID || !strings.HasPrefix(turn.Text, "Continue with what you were doing.") || !strings.Contains(turn.Text, "I allow it:\n\nBash: rm -rf dist") {
		t.Fatalf("resume turn = %q", turn.Text)
	}
	chat, err := cs.st.GetChatSession(ctx, res.Adopt.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	// Ask mode: nothing but the pre-approval answers a permission prompt of this chat.
	chat.ApprovalMode = protocol.ApprovalModeAsk
	if err := cs.st.UpdateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	ask := func(id, command string) store.Question {
		t.Helper()
		got, err := cs.st.GetQuestion(ctx, cs.h.questions.ForElicitation(ctx, chat, bashPermission(id, command)))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// Another call first: not the one allowed.
	if other := ask("perm-other", "rm -rf /"); other.Status != store.QuestionOpen || other.Answer != nil {
		t.Fatalf("another call was answered: %+v", other)
	}
	// The same call (whitespace around it aside): allowed once, by the hub, for the user.
	same := ask("perm-same", "  rm -rf dist\r\n")
	if a := same.Answer; same.Status != store.QuestionAnswered || a == nil || a.OptionID != "once" ||
		a.By.Actor != store.ActorSystem || a.By.Source != question.AnswerSourceObservedAllow {
		t.Fatalf("the allowed call's prompt = %+v", same)
	}
	// And only once.
	if again := ask("perm-again", "rm -rf dist"); again.Status != store.QuestionOpen || again.Answer != nil {
		t.Fatalf("the same call was allowed a second time: %+v", again)
	}

	events, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindQuestion, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	recorded := false
	for _, ev := range events {
		if ev.Action == "preapproved" && ev.ChatID == chat.ID &&
			strings.Contains(ev.MetaJSON, `"question_sid":"`+q.SID+`"`) && strings.Contains(ev.MetaJSON, `"permission_question_sid":"`+same.SID+`"`) {
			recorded = true
		}
	}
	if !recorded {
		t.Fatalf("the use of the allowance is not in %s's audit trail: %+v", q.SID, events)
	}
}

// The pre-approval lasts a short window: the same call asked after it waits for the user.
func TestObservedAllowPreapprovalExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))
	cs.h.questions.SetObservedAllowWindow(30 * time.Millisecond)
	q := observedPermissionPrompt(t, cs, w, "obs-expire-1", rmDist)
	prompts := adoptingWorker(t, w, "obs-expire-1")
	res := adoptReply(t, cs, q.ID, map[string]any{"option_id": "observed_allow"})
	nextPrompt(t, prompts)
	chat, err := cs.st.GetChatSession(ctx, res.Adopt.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	chat.ApprovalMode = protocol.ApprovalModeAsk
	if err := cs.st.UpdateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}

	time.Sleep(60 * time.Millisecond)
	late, err := cs.st.GetQuestion(ctx, cs.h.questions.ForElicitation(ctx, chat, bashPermission("perm-late", "rm -rf dist")))
	if err != nil || late.Status != store.QuestionOpen || late.Answer != nil {
		t.Fatalf("the call was allowed after the window: %+v (err %v)", late, err)
	}
	events, _ := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindQuestion, Limit: 50})
	lapsed := false
	for _, ev := range events {
		lapsed = lapsed || ev.Action == "preapproval_expired" && strings.Contains(ev.MetaJSON, `"question_sid":"`+q.SID+`"`)
	}
	if !lapsed {
		t.Fatalf("the lapse is not recorded: %+v", events)
	}
}

// Deny adopts the session and tells the agent the user declined the call, with the note
// the user typed; it pre-approves nothing.
func TestObservedDenyTellsTheAgentNotToRunIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "bocabox", claudeAccount("claude", true))
	q := observedPermissionPrompt(t, cs, w, "obs-deny-1", rmDist)
	prompts := adoptingWorker(t, w, "obs-deny-1")
	res := adoptReply(t, cs, q.ID, map[string]any{"option_id": "observed_deny", "text": "Move it to dist.bak instead."})
	want := "I decline the action you were waiting for my permission for. Do not run it:\n\nBash: rm -rf dist\n\nMove it to dist.bak instead."
	if turn := nextPrompt(t, prompts); turn.Text != want {
		t.Fatalf("deny turn = %q, want %q", turn.Text, want)
	}
	chat, err := cs.st.GetChatSession(ctx, res.Adopt.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	chat.ApprovalMode = protocol.ApprovalModeAsk
	if err := cs.st.UpdateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	asked, err := cs.st.GetQuestion(ctx, cs.h.questions.ForElicitation(ctx, chat, bashPermission("perm-denied", "rm -rf dist")))
	if err != nil || asked.Status != store.QuestionOpen || asked.Answer != nil {
		t.Fatalf("a denied call was allowed: %+v (err %v)", asked, err)
	}
}
