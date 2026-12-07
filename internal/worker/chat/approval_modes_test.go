package chat

import (
	"context"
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

func TestWorkdirGuardRespectsAskAndPlanModes(t *testing.T) {
	dir := t.TempDir()
	tc := &protocol.AgentToolCall{ID: "t1", Name: "Write", Kind: "edit", Paths: []string{dir + "/a.go"}}
	opts := []protocol.AgentElicitationOption{{ID: "allow_once", Kind: "allow_once"}}

	for _, mode := range []protocol.ApprovalMode{protocol.ApprovalModePlan, protocol.ApprovalModeAsk} {
		s := &acpSession{
			opts:     protocol.AgentChatOpen{Cwd: dir, AutoApproveWorkdir: true},
			approval: mode,
		}
		if got := s.workdirAllowOption(tc, nil, opts); got != "" {
			t.Errorf("mode=%q: workdirAllowOption = %q, want empty (must not auto-approve in %s)", mode, got, mode)
		}
	}

	sAuto := &acpSession{
		opts:     protocol.AgentChatOpen{Cwd: dir, AutoApproveWorkdir: true},
		approval: protocol.ApprovalModeAuto,
	}
	if got := sAuto.workdirAllowOption(tc, nil, opts); got != "allow_once" {
		t.Errorf("mode=auto: workdirAllowOption = %q, want allow_once", got)
	}
}
