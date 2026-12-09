package chat

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestAllSevenEnginesExposeCanonicalFourModes(t *testing.T) {
	want := []struct {
		id   protocol.ApprovalMode
		risk int
		icon protocol.ApprovalIcon
	}{
		{protocol.ApprovalModePlan, 1, "eye"},
		{protocol.ApprovalModeAsk, 2, "shield"},
		{protocol.ApprovalModeAuto, 3, "shield-check"},
		{protocol.ApprovalModeFullAccess, 4, "shield-alert"},
	}

	check := func(name string, modes []protocol.AgentApprovalMode, def protocol.ApprovalMode) {
		t.Helper()
		if def != protocol.ApprovalModeAuto {
			t.Errorf("%s: DefaultApproval = %q, want %q", name, def, protocol.ApprovalModeAuto)
		}
		if len(modes) != len(want) {
			t.Fatalf("%s: got %d modes, want %d: %+v", name, len(modes), len(want), modes)
		}
		for i, w := range want {
			m := modes[i]
			if m.ID != w.id || m.Risk != w.risk || m.Icon != w.icon || m.Label == "" || m.Description == "" {
				t.Errorf("%s[%d] = %+v, want id=%q risk=%d icon=%q with label/description", name, i, m, w.id, w.risk, w.icon)
			}
		}
	}

	check("claude", claudeApprovalModes(), protocol.ApprovalModeAuto)
	check("codex", codexApprovalModes(), protocol.ApprovalModeAuto)
	for _, agent := range ACPAgents() {
		ad := acpAdapters[agent]
		check(agent, ad.modes(), ad.DefaultApproval)
	}
	mockProbe := NewMockEngine().Probe(context.Background(), Account{ID: "mock"})
	check("mock", mockProbe.Approvals, mockProbe.DefaultApproval)
}

func TestClaudeModeMappingAllFour(t *testing.T) {
	cases := []struct {
		canonical protocol.ApprovalMode
		cli       string
	}{
		{protocol.ApprovalModePlan, "plan"},
		{protocol.ApprovalModeAsk, "default"},
		{protocol.ApprovalModeAuto, "auto"},
		{protocol.ApprovalModeFullAccess, "bypassPermissions"},
	}
	for _, tc := range cases {
		if got := claudeCLIMode(tc.canonical); got != tc.cli {
			t.Errorf("claudeCLIMode(%q) = %q, want %q", tc.canonical, got, tc.cli)
		}
		if got := claudeFromCLIMode(tc.cli); got != tc.canonical {
			t.Errorf("claudeFromCLIMode(%q) = %q, want %q", tc.cli, got, tc.canonical)
		}
	}
}

func TestGrokSessionMetaAllFour(t *testing.T) {
	planMeta := grokAdapter.sessionMeta(protocol.ApprovalModePlan)
	if planMeta["yoloMode"] != false || planMeta["autoMode"] != false {
		t.Errorf("grok plan meta = %+v", planMeta)
	}
	askMeta := grokAdapter.sessionMeta(protocol.ApprovalModeAsk)
	if askMeta["yoloMode"] != false || askMeta["autoMode"] != false {
		t.Errorf("grok ask meta = %+v", askMeta)
	}
	autoMeta := grokAdapter.sessionMeta(protocol.ApprovalModeAuto)
	if autoMeta["yoloMode"] != false || autoMeta["autoMode"] != true {
		t.Errorf("grok auto meta = %+v", autoMeta)
	}
	fullMeta := grokAdapter.sessionMeta(protocol.ApprovalModeFullAccess)
	if fullMeta["yoloMode"] != true {
		t.Errorf("grok full-access meta = %+v", fullMeta)
	}
}

// The workdir guard approves only while the chat is in Auto mode right now: switching an
// Auto chat to Ask must make in-workspace edits and commands ask again.
func TestACPWorkdirGuardFollowsLiveApprovalMode(t *testing.T) {
	s, rec, _ := openFake(t, fakeOpts{agent: "agy", fixture: "agy", scenario: "permission"}, protocol.AgentChatOpen{
		ApprovalMode: protocol.ApprovalModeAuto, AutoApproveWorkdir: true,
	})
	rec.waitKind(t, protocol.EventSessionReady)
	if err := s.Control(context.Background(), protocol.AgentChatControl{ApprovalMode: protocol.ApprovalModeAsk}); err != nil {
		t.Fatal(err)
	}
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "write"}); err != nil {
		t.Fatal(err)
	}
	el := rec.waitKind(t, protocol.EventElicitation).Elicitation
	if el.Kind != protocol.ElicitPermission {
		t.Fatalf("elicitation = %+v", el)
	}
}

func TestCodexWorkdirGuardFollowsLiveApprovalMode(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	lines := readFixtureLines(t, "testdata/codex/turn_exec.jsonl")
	f.onTurn = func(p *ccFakeProc, _ int) {
		for _, l := range lines {
			if strings.Contains(l, "__wait_response") {
				<-f.responses
				continue
			}
			p.send(l)
		}
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/work", ApprovalMode: protocol.ApprovalModeAuto, AutoApproveWorkdir: true})
	if err := s.Control(context.Background(), protocol.AgentChatControl{ApprovalMode: protocol.ApprovalModeAsk}); err != nil {
		t.Fatal(err)
	}
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "list files"}); err != nil {
		t.Fatal(err)
	}
	el, _ := rec.wait(t, isKind(protocol.EventElicitation))
	if err := s.Respond(context.Background(), protocol.AgentChatRespond{ElicitationID: el.Elicitation.ID, OptionID: "allow_once"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, isKind(protocol.EventTurnEnd))
}
