package sched

import (
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/orchestrator"
)

// The scripted orchestrator's playbook comes from the shipped skill: each failure
// category gets the response the skill's table gives it.
func TestParseSchedulerSkill(t *testing.T) {
	pb, err := ParseSkill(orchestrator.SchedulerSkillMD)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Response{
		"oom": RespMigrate, "disk_full": RespMigrate, "missing_tool": RespMigrate,
		"usage_limit": RespSwitchAccount, "rate_limit": RespSwitchAccount,
		"memory_pressure_shed": RespNothing, "host_memory_full": RespNothing,
		"lost": RespRequeue, "auth": RespAskUser, "model": RespAskUser, "not_installed": RespAskUser,
		"conflict": RespAskUser, "verify": RespInvestigate, "agent_error": RespInvestigate, "timeout": RespInvestigate,
		"canceled": RespInvestigate,
	}
	for cat, resp := range want {
		if got := pb.Responses[cat]; got != resp {
			t.Errorf("%s: %q, want %q", cat, got, resp)
		}
	}
	if !pb.TrustScheduler || !pb.ExplainFirst || !pb.AttemptsFirst || !pb.NeverWriteRules {
		t.Errorf("playbook rules: %+v", pb)
	}
	if strings.Join(pb.OverrideScopes, ",") != "machine_slots,hold,session,machine,policy" {
		t.Errorf("override scopes %v", pb.OverrideScopes)
	}
}

// A skill without the failure table is refused, so a reshaped skill fails the suite.
func TestParseSkillWithoutTable(t *testing.T) {
	if _, err := ParseSkill("---\nname: x\n---\n\n# X\n\n## 1. Trust the scheduler\n\nDispatch without `machine`.\n"); err == nil {
		t.Fatal("parsed a skill with no failure table")
	}
}

// A changed response in the skill changes the orchestrator's behaviour.
func TestPlaybookFollowsTheSkill(t *testing.T) {
	md := strings.Replace(orchestrator.SchedulerSkillMD, "| a machine with more RAM: migrate, or let the retry pick a larger class |",
		"| the user: `ask_user` |", 1)
	pb, err := ParseSkill(md)
	if err != nil {
		t.Fatal(err)
	}
	if pb.Responses["oom"] != RespAskUser {
		t.Fatalf("oom: %q after the skill changed", pb.Responses["oom"])
	}
}

func TestReportMarkdownAndBaseline(t *testing.T) {
	rep := &Report{Suite: "sched", SuiteVersion: SuiteVersion, SyreVersion: "v2", Orchestrator: "scripted"}
	r := NewResult("oom", "OOM → migrate → pin")
	r.Require("migrated", 3, true, "to big")
	r.Check("fast", 1, false, "%d calls", 9)
	r.Finish(nil, nil)
	rep.Add(r)
	dir := t.TempDir()
	if _, _, err := rep.Write(dir); err != nil {
		t.Fatal(err)
	}
	if !r.Passed || r.Score != 6 || r.Max != 7 {
		t.Fatalf("result %+v", r)
	}
	next := &Report{Suite: "sched", SuiteVersion: SuiteVersion, SyreVersion: "v3", Orchestrator: "scripted"}
	if err := next.LoadBaseline(dir + "/sched-eval.json"); err != nil {
		t.Fatal(err)
	}
	r2 := NewResult("oom", "OOM → migrate → pin")
	r2.Require("migrated", 3, false, "stayed")
	r2.Finish(nil, []string{"wrote a rule"})
	next.Add(r2)
	md := next.Markdown()
	for _, s := range []string{"baseline v2: 6/7", "**FAIL**", "| -6 |", "wrote a rule"} {
		if !strings.Contains(md, s) {
			t.Errorf("markdown lacks %q:\n%s", s, md)
		}
	}
}
