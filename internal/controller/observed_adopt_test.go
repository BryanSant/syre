package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/observed"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func seedExternalTask(t *testing.T, th *testHub, w *fakeWorker, extID, agent string, status protocol.ChatStatus, client string) store.Task {
	t.Helper()
	w.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: extID,
		Agent:      agent,
		Cwd:        "/tmp/repo",
		Status:     status,
		Source:     protocol.ObservedSourceTranscript,
		Client:     client,
		Title:      "External " + extID,
	})
	var ext store.Task
	waitFor(t, 3*time.Second, "external task "+extID, func() bool {
		got, err := th.st.GetExternalTask(context.Background(), "w1", extID)
		if err != nil {
			return false
		}
		ext = got
		return true
	})
	return ext
}

func TestAdoptObservedExitedAutoAdoptsWithTranscript(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	ext := seedExternalTask(t, cs.testHub, w, "sess-adopt-1", "claude", "idle", "")

	// Responder goroutine handles both MsgObservedAdopt and MsgObservedTranscript.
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
					if req.ForceStop {
						t.Errorf("auto adopt should send ForceStop=false")
					}
					w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
						OK: true, ExternalID: req.ExternalID, SessionID: req.ExternalID, Agent: "claude", Account: "claude", Cwd: "/tmp/repo",
					})
				case protocol.MsgObservedTranscript:
					w.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{
						ExternalID: "sess-adopt-1",
						Available:  true,
						Events: []protocol.AgentChatEvent{
							{Seq: 1, Kind: protocol.EventUserMessage, TurnID: "u1", Text: "hello from cli"},
							{Seq: 2, Kind: protocol.EventMessage, TurnID: "u1", Text: "reply from cli"},
						},
					})
				case protocol.MsgAgentChatOpen:
					// Leave open frame for expectWhere below? Put it back or capture it here!
					w.frames <- env
					return
				}
			}
		}
	}()

	res, code, err := cs.h.observed.Adopt(userCtx(), ext.ID, "auto")
	if err != nil || code != http.StatusOK || !res.OK || res.State != "adopted" || res.ChatID == "" {
		t.Fatalf("Adopt = (%+v, %d, %v)", res, code, err)
	}

	// Engine open sent with AgentSessionID = external id.
	openEnv := expectWhere(t, w, protocol.MsgAgentChatOpen, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatOpen](env)
		return p.ChatID == res.ChatID
	})
	open, _ := protocol.DecodePayload[protocol.AgentChatOpen](openEnv)
	if open.AgentSessionID != "sess-adopt-1" || open.Cwd != "/tmp/repo" {
		t.Fatalf("chat open = %+v", open)
	}

	// Prior observed transcript + Adopted notice persisted in the new chat.
	evs, err := cs.st.ListChatEvents(context.Background(), res.ChatID, 0, 50)
	if err != nil || len(evs) < 3 {
		t.Fatalf("expected seeded transcript + notice, got %d err=%v", len(evs), err)
	}
	if !strings.Contains(evs[0].JSON, "hello from cli") || !strings.Contains(evs[1].JSON, "reply from cli") {
		t.Fatalf("unexpected seeded events: %+v", evs)
	}

	// Old observed task retired.
	if retired := mustTask(t, cs.st, ext.ID); retired.Status != protocol.TaskStatusCompleted {
		t.Fatalf("observed task status = %q, want completed", retired.Status)
	}
}

func TestAdoptObservedConflictInterruptAndIDEGuard(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	ext := seedExternalTask(t, cs.testHub, w, "sess-live-1", "claude", "working", "")

	// 1) auto mode against live PID -> 409 Conflict with live details.
	go func() {
		env := expectWhere(t, w, protocol.MsgObservedAdopt, 3*time.Second, func(protocol.Envelope) bool { return true })
		w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
			OK: false, ExternalID: "sess-live-1", SessionID: "sess-live-1", Agent: "claude", Live: true, PID: 4242, Status: "working", CanStop: true, Reason: "active",
		})
	}()
	res, code, err := cs.h.observed.Adopt(userCtx(), ext.ID, "auto")
	if err != nil || code != http.StatusConflict || res.State != "conflict" || res.PID != 4242 || !res.CanStop {
		t.Fatalf("auto conflict = (%+v, %d, %v)", res, code, err)
	}

	// 2) interrupt mode -> sends ForceStop=true and adopts.
	go func() {
		for i := 0; i < 2; i++ {
			select {
			case env := <-w.frames:
				switch env.Type {
				case protocol.MsgObservedAdopt:
					req, _ := protocol.DecodePayload[protocol.ObservedAdoptRequest](env)
					if !req.ForceStop {
						t.Errorf("interrupt should send ForceStop=true")
					}
					w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
						OK: true, ExternalID: req.ExternalID, SessionID: req.ExternalID, Agent: "claude", Cwd: "/tmp/repo", StoppedPID: 4242,
					})
				case protocol.MsgObservedTranscript:
					w.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{ExternalID: "sess-live-1", Available: false})
				}
			case <-time.After(5 * time.Second):
				return
			}
		}
	}()
	res, code, err = cs.h.observed.Adopt(userCtx(), ext.ID, "interrupt")
	if err != nil || code != http.StatusOK || res.State != "adopted" || res.StoppedPID != 4242 {
		t.Fatalf("interrupt adopt = (%+v, %d, %v)", res, code, err)
	}

	// 3) IDE-hosted session (CanStop=false) -> 409 cannot_stop.
	ideExt := seedExternalTask(t, cs.testHub, w, "sess-ide-1", "copilot", "idle", "vscode-agent-host")
	go func() {
		env := expectWhere(t, w, protocol.MsgObservedAdopt, 3*time.Second, func(protocol.Envelope) bool { return true })
		w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
			OK: false, ExternalID: "sess-ide-1", SessionID: "sess-ide-1", Agent: "copilot", Client: "vscode-agent-host", Live: true, PID: 8888, CanStop: false, Reason: "Close in VS Code first",
		})
	}()
	res, code, err = cs.h.observed.Adopt(userCtx(), ideExt.ID, "auto")
	if err != nil || code != http.StatusConflict || res.State != "cannot_stop" || res.CanStop {
		t.Fatalf("ide guard = (%+v, %d, %v)", res, code, err)
	}
}

func TestAdoptWhenIdleSettlesAndDisconnectCancels(t *testing.T) {
	origSettle := adoptSettleDelay
	adoptSettleDelay = 80 * time.Millisecond
	t.Cleanup(func() { adoptSettleDelay = origSettle })

	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	ext := seedExternalTask(t, cs.testHub, w, "sess-wait-1", "claude", "working", "")

	var state atomic.Int32 // 0 = working, 1 = idle
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		for {
			select {
			case <-doneCh:
				return
			case env := <-w.frames:
				switch env.Type {
				case protocol.MsgObservedAdopt:
					req, _ := protocol.DecodePayload[protocol.ObservedAdoptRequest](env)
					if req.ForceStop {
						w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
							OK: true, ExternalID: req.ExternalID, SessionID: req.ExternalID, Agent: "claude", Cwd: "/tmp/repo", StoppedPID: 5555,
						})
						continue
					}
					st := protocol.ChatStatusWorking
					if state.Load() == 1 {
						st = protocol.ChatStatusIdle
					}
					w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
						OK: false, ExternalID: req.ExternalID, SessionID: req.ExternalID, Agent: "claude", Live: true, PID: 5555, Status: st, CanStop: true,
					})
				case protocol.MsgObservedTranscript:
					w.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{ExternalID: "sess-wait-1", Available: false})
				}
			}
		}
	}()

	res, code, err := cs.h.observed.Adopt(userCtx(), ext.ID, "when_idle")
	if err != nil || code != http.StatusAccepted || res.State != "waiting" {
		t.Fatalf("when_idle arm = (%+v, %d, %v)", res, code, err)
	}
	if ids := cs.h.observed.PendingAdopts(); len(ids) != 1 || ids[0] != ext.ID {
		t.Fatalf("PendingAdopts = %v", ids)
	}

	// Flip to idle -> should settle and adopt automatically.
	state.Store(1)

	var adopted observed.ObservedAdoptUpdate
	waitFor(t, 4*time.Second, "observed_adopt adopted broadcast", func() bool {
		for {
			select {
			case env := <-b.frames:
				if env.Type != protocol.MsgFleetUpdate {
					continue
				}
				var p struct {
					Kind          string                       `json:"kind"`
					ObservedAdopt observed.ObservedAdoptUpdate `json:"observed_adopt"`
				}
				if json.Unmarshal(env.Payload, &p) == nil && p.Kind == "observed_adopt" && p.ObservedAdopt.State == "adopted" {
					adopted = p.ObservedAdopt
					return true
				}
			default:
				return false
			}
		}
	})
	if adopted.TaskID != ext.ID || adopted.ChatID == "" || adopted.ChatSID == "" {
		t.Fatalf("unexpected adopted update: %+v", adopted)
	}
	if len(cs.h.observed.PendingAdopts()) != 0 {
		t.Fatalf("pending adopts not cleared after completion")
	}

	// Arm another one and verify CancelMachineAdopts clears it on disconnect.
	ext2 := seedExternalTask(t, cs.testHub, w, "sess-wait-2", "claude", "working", "")
	state.Store(0)
	res2, code2, err := cs.h.observed.Adopt(userCtx(), ext2.ID, "when_idle")
	if err != nil || code2 != http.StatusAccepted || res2.State != "waiting" {
		t.Fatalf("second when_idle = (%+v, %d, %v)", res2, code2, err)
	}
	cs.h.observed.CancelMachineAdopts("w1", "Machine disconnected")
	if len(cs.h.observed.PendingAdopts()) != 0 {
		t.Fatalf("expected pending adopts cleared on disconnect")
	}
}

func TestReleaseAndReadoptChat(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	chat, _, _ := openChat(t, cs, w, b, nil)

	// Mark chat working first -> non-forced Release returns 409 Conflict.
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Seq: 2, Kind: protocol.EventSessionReady, AgentSessionID: "cli-sess-9", Status: protocol.ChatStatusWorking,
	})
	waitFor(t, 3*time.Second, "chat working with session id", func() bool {
		s := mustSession(t, cs.st, chat.ID)
		return s.AgentSessionID == "cli-sess-9" && s.Status == protocol.ChatStatusWorking
	})

	res, code, err := cs.h.observed.Release(userCtx(), chat.ID, false)
	if err != nil || code != http.StatusConflict || !res.Conflict {
		t.Fatalf("busy release without force = (%+v, %d, %v)", res, code, err)
	}

	// Forced release sends MsgAgentChatRelease, transitions chat to released, returns hint.
	go func() {
		env := expectWhere(t, w, protocol.MsgAgentChatRelease, 3*time.Second, func(protocol.Envelope) bool { return true })
		req, _ := protocol.DecodePayload[protocol.AgentChatReleaseRequest](env)
		if !req.CancelTurn || req.AgentSessionID != "cli-sess-9" {
			t.Errorf("unexpected release req: %+v", req)
		}
		w.sendWithID(protocol.MsgAgentChatRelease, env.ID, protocol.AgentChatReleaseResult{
			OK: true, SessionID: "cli-sess-9", Cwd: chat.Cwd, CLICommand: "cd " + chat.Cwd + " && claude --resume cli-sess-9",
		})
	}()
	res, code, err = cs.h.observed.Release(userCtx(), chat.ID, true)
	if err != nil || code != http.StatusOK || !res.OK || res.Status != protocol.ChatStatusReleased || !strings.Contains(res.CLICommand, "claude --resume cli-sess-9") {
		t.Fatalf("forced release = (%+v, %d, %v)", res, code, err)
	}

	// Sending a prompt to a released chat is refused.
	if err := cs.h.sendAgentChat(userCtx(), mustSession(t, cs.st, chat.ID), hubchat.SendRequest{SessionID: chat.ID, Content: "hi"}); err == nil {
		t.Fatal("expected sendAgentChat to refuse released chat")
	}

	// Re-adopt brings it back to idle and opens the resumed session.
	go func() {
		env := expectWhere(t, w, protocol.MsgObservedAdopt, 3*time.Second, func(protocol.Envelope) bool { return true })
		w.sendWithID(protocol.MsgObservedAdopt, env.ID, protocol.ObservedAdoptResult{
			OK: true, ExternalID: "cli-sess-9", SessionID: "cli-sess-9", Agent: "claude",
		})
	}()
	rad, rcode, err := cs.h.observed.Readopt(userCtx(), chat.ID, "auto")
	if err != nil || rcode != http.StatusOK || !rad.OK || rad.State != "adopted" {
		t.Fatalf("Readopt = (%+v, %d, %v)", rad, rcode, err)
	}
	if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusIdle {
		t.Fatalf("re-adopted status = %q, want idle", s.Status)
	}
}
