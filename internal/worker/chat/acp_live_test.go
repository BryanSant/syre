package chat

// Live tests against the real, logged-in agent CLIs. Opt in with SYRE_LIVE_ACP=1;
// SYRE_LIVE_ACP_AGENTS=grok,agy limits the agents. Each agent gets ONE tiny prompt;
// SYRE_LIVE_ACP_ELICIT=<agent> additionally runs one permission round trip.
// These use the real home directory only through the CLIs themselves and remove the
// session files they create.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/textutil"
)

func liveAgents(t *testing.T) []string {
	if os.Getenv("SYRE_LIVE_ACP") != "1" {
		t.Skip("set SYRE_LIVE_ACP=1 to run live ACP tests")
	}
	if v := os.Getenv("SYRE_LIVE_ACP_AGENTS"); v != "" {
		return strings.Split(v, ",")
	}
	return ACPAgents()
}

func liveAccount(t *testing.T, agent string) Account {
	t.Helper()
	bin, err := exec.LookPath(acpAdapters[agent].DefaultBinary)
	if err != nil {
		t.Skipf("%s not installed", agent)
	}
	acct := Account{ID: agent, Agent: agent, Label: acpAdapters[agent].Label, Binary: bin}
	// SYRE_LIVE_ACP_ENV="K=V,K2=V2" adds account env (experiments).
	if v := os.Getenv("SYRE_LIVE_ACP_ENV"); v != "" {
		acct.Env = map[string]string{}
		for _, kv := range strings.Split(v, ",") {
			if k, val, ok := strings.Cut(kv, "="); ok {
				acct.Env[k] = val
			}
		}
	}
	return acct
}

func acpLiveScratch(t *testing.T, agent string) string {
	t.Helper()
	dir, err := scratch.MkdirTemp(acpProbePrefix + "live-" + agent + "-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func logEvents(t *testing.T, evs []protocol.AgentChatEvent) {
	t.Helper()
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventMessageDelta, protocol.EventThoughtDelta:
			t.Logf("  %s %q", ev.Kind, textutil.EllipsizeBytes(ev.Text, 80))
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessage, protocol.EventToolCall,
			protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
			protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob,
			protocol.EventError, protocol.EventUserMessage, protocol.EventTitle, protocol.EventSyreNote,
			protocol.EventNotice, protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
			t.Logf("  %s", strings.TrimPrefix(dumpEvents([]protocol.AgentChatEvent{ev}), "\n  "))
		}
	}
}

func TestLiveACPProbe(t *testing.T) {
	for _, agent := range liveAgents(t) {
		t.Run(agent, func(t *testing.T) {
			acct := liveAccount(t, agent)
			eng, _ := NewACPEngine(agent)
			start := time.Now()
			got := eng.Probe(context.Background(), acct)
			var models []string
			for _, m := range got.Models {
				models = append(models, m.ID+"["+effortIDs(m)+"]")
			}
			t.Logf("probe %s in %s: version=%s auth=%+v plan=%q default=%s source=%s models(%d)=%s",
				agent, time.Since(start).Round(time.Millisecond), got.Version, got.Auth, got.Plan, got.DefaultModel, got.ModelsSource, len(models), textutil.EllipsizeBytes(strings.Join(models, " "), 600))
			if got.Auth.State != protocol.AuthOK || len(got.Models) == 0 {
				t.Errorf("probe failed: %+v", got.Auth)
			}
		})
	}
}

func TestLiveACPPrompt(t *testing.T) {
	for _, agent := range liveAgents(t) {
		t.Run(agent, func(t *testing.T) {
			acct := liveAccount(t, agent)
			dir := acpLiveScratch(t, agent)
			eng, _ := NewACPEngine(agent)
			rec := newRecorder()
			s, err := eng.Open(context.Background(), acct, protocol.AgentChatOpen{ChatID: "live", Agent: agent, Cwd: dir}, rec.emit)
			if err != nil {
				logEvents(t, rec.all())
				t.Fatalf("Open: %v", err)
			}
			sid := s.AgentSessionID()
			t.Cleanup(func() {
				_ = s.Close()
				removed := acpAdapters[agent].removeSessionFiles(acct, sid, dir)
				t.Logf("removed session files: %v", removed)
			})
			if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "live-1", Text: "Reply with exactly: OK"}); err != nil {
				t.Fatal(err)
			}
			end := waitLive(t, rec, func(ev protocol.AgentChatEvent) bool {
				return ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError
			})
			logEvents(t, rec.all())
			if end.Kind != protocol.EventTurnEnd || end.StopReason != "end_turn" {
				t.Fatalf("turn ended with %+v", end)
			}
			var msg string
			deltas := 0
			for _, ev := range rec.all() {
				switch ev.Kind {
				case protocol.EventMessageDelta:
					deltas++
				case protocol.EventMessage:
					msg += ev.Text
				case protocol.EventSessionReady, protocol.EventStatus, protocol.EventThoughtDelta,
					protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
					protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
					protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob, protocol.EventError,
					protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
					protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
				}
			}
			if deltas == 0 || !strings.Contains(msg, "OK") {
				t.Errorf("deltas=%d message=%q", deltas, msg)
			}
		})
	}
}

func TestLiveACPElicitation(t *testing.T) {
	liveAgents(t)
	agent := os.Getenv("SYRE_LIVE_ACP_ELICIT")
	if agent == "" {
		t.Skip("set SYRE_LIVE_ACP_ELICIT=<agent> to run the permission round trip")
	}
	acct := liveAccount(t, agent)
	dir := acpLiveScratch(t, agent)
	eng, _ := NewACPEngine(agent)
	rec := newRecorder()
	s, err := eng.Open(context.Background(), acct, protocol.AgentChatOpen{ChatID: "live", Agent: agent, Cwd: dir, ApprovalMode: protocol.ApprovalMode(os.Getenv("SYRE_LIVE_ACP_MODE"))}, rec.emit)
	if err != nil {
		logEvents(t, rec.all())
		t.Fatalf("Open: %v", err)
	}
	sid := s.AgentSessionID()
	t.Cleanup(func() {
		_ = s.Close()
		t.Logf("removed session files: %v", acpAdapters[agent].removeSessionFiles(acct, sid, dir))
	})
	prompt := "Create a file named hello.txt in the current directory containing exactly the text: hi. Use your file-writing tool, then reply DONE."
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "live-e", Text: prompt}); err != nil {
		t.Fatal(err)
	}
	ev := waitLive(t, rec, func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventElicitation || ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError
	})
	if ev.Kind != protocol.EventElicitation {
		logEvents(t, rec.all())
		t.Fatalf("no permission request; got %+v", ev)
	}
	el := ev.Elicitation
	choice := ""
	for _, o := range el.Options {
		if o.Kind == "allow_once" {
			choice = o.ID
		}
	}
	if choice == "" && len(el.Options) > 0 {
		choice = el.Options[0].ID
	}
	if err := s.Respond(context.Background(), protocol.AgentChatRespond{ElicitationID: el.ID, OptionID: choice}); err != nil {
		t.Fatal(err)
	}
	end := waitLive(t, rec, func(ev protocol.AgentChatEvent) bool {
		if ev.Kind == protocol.EventElicitation && ev.Elicitation.ID != el.ID {
			// Approve follow-up requests for the same task too.
			_ = s.Respond(context.Background(), protocol.AgentChatRespond{ElicitationID: ev.Elicitation.ID, OptionID: "allow_once"})
		}
		return ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError
	})
	logEvents(t, rec.all())
	if end.Kind != protocol.EventTurnEnd || end.StopReason != "end_turn" {
		t.Fatalf("turn ended with %+v", end)
	}
	b, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil || !strings.Contains(string(b), "hi") {
		t.Errorf("hello.txt = %q, %v", b, err)
	}
}

func waitLive(t *testing.T, rec *evRecorder, pred func(protocol.AgentChatEvent) bool) protocol.AgentChatEvent {
	t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	seen := 0
	for time.Now().Before(deadline) {
		evs := rec.all()
		for _, ev := range evs[seen:] {
			if pred(ev) {
				return ev
			}
		}
		seen = len(evs)
		time.Sleep(100 * time.Millisecond)
	}
	logEvents(t, rec.all())
	t.Fatal("live turn timed out")
	return protocol.AgentChatEvent{}
}

// TestLiveGrokSubagentJob: a managed grok turn that runs a sub-agent reports it as a
// sub-agent job, running and then ended (SYR-F1E85). Both grok 1.x
// (_x.ai/session/update) and 2.0 (_x.ai/session_notification). Runs with
// SYRE_LIVE_ACP=1 when the agents include grok.
func TestLiveGrokSubagentJob(t *testing.T) {
	found := false
	for _, a := range liveAgents(t) {
		found = found || a == "grok"
	}
	if !found {
		t.Skip("grok not among SYRE_LIVE_ACP_AGENTS")
	}
	acct := liveAccount(t, "grok")
	dir := acpLiveScratch(t, "grok")
	for name, body := range map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eng, _ := NewACPEngine("grok")
	rec := newRecorder()
	s, err := eng.Open(context.Background(), acct, protocol.AgentChatOpen{ChatID: "live", Agent: "grok", Cwd: dir, ApprovalMode: "always-approve"}, rec.emit)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	sid := s.AgentSessionID()
	t.Cleanup(func() {
		_ = s.Close()
		t.Logf("removed session files: %v", acpAdapters["grok"].removeSessionFiles(acct, sid, dir))
	})
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "live-1",
		Text: "Use your sub-agent tool to spawn one sub-agent that reads a.txt and b.txt and reports their contents. Do not read them yourself. Then tell me what it found."}); err != nil {
		t.Fatal(err)
	}
	end := waitLive(t, rec, func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError
	})
	if end.Kind != protocol.EventTurnEnd {
		logEvents(t, rec.all())
		t.Fatalf("turn ended with %+v", end)
	}
	var started, ended bool
	for _, ev := range rec.all() {
		if j := ev.Job; ev.Kind == protocol.EventJob && j != nil {
			t.Logf("job: %+v", *j)
			started = started || j.Kind == protocol.JobAgent && j.Status == protocol.JobRunning
			ended = ended || started && j.Kind == "" && j.Status == protocol.JobDone
		}
	}
	if !started || !ended {
		t.Fatalf("sub-agent job started=%v ended=%v", started, ended)
	}
}
