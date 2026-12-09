package controller

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
)

// The scheduler skill (SYR-BPFVN): the orchestrator's playbook for the scheduling surface,
// installed by syred for orchestrator chats on agents that load skills.

// schemaEnum is the enum of a property of one of the flat tool schemas.
func schemaEnum(t *testing.T, schema map[string]any, prop string) []string {
	t.Helper()
	p, _ := schema["properties"].(map[string]any)[prop].(map[string]any)
	raw, _ := p["enum"].([]any)
	if len(raw) == 0 {
		t.Fatalf("schema property %q has no enum", prop)
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		out = append(out, v.(string))
	}
	return out
}

func TestSchedulerSkillCoversTheSchedulingSurface(t *testing.T) {
	t.Parallel()
	md := orchestrator.SchedulerSkillMD
	front, body, ok := strings.Cut(strings.TrimPrefix(md, "---\n"), "\n---\n")
	if !strings.HasPrefix(md, "---\n") || !ok {
		t.Fatalf("SKILL.md has no frontmatter:\n%s", md)
	}
	if !strings.Contains(front, "name: "+orchestrator.SchedulerSkillName+"\n") {
		t.Errorf("frontmatter name is not %s:\n%s", orchestrator.SchedulerSkillName, front)
	}
	if !strings.Contains(front, "description: ") || !strings.Contains(front, "Syre Orchestrator") {
		t.Errorf("frontmatter needs a description scoped to Syre Orchestrator:\n%s", front)
	}

	// Every scheduling action on the surface, checked against the live schemas so a
	// renamed or added action fails here.
	want := map[string]bool{}
	schedActions := []string{"dispatch", "explain", "migrate", "requeue"}
	for _, a := range schedActions {
		if !slices.Contains(schemaEnum(t, fleetapi.ManageWorkSchema, "action"), a) {
			t.Fatalf("manage_work has no action %q", a)
		}
		want["action="+a] = true
	}
	schedKinds := []string{"placement", "profile", "attempts", "rules", "events"}
	for _, k := range schedKinds {
		if !slices.Contains(schemaEnum(t, fleetapi.InspectSchema, "kind"), k) {
			t.Fatalf("inspect has no kind %q", k)
		}
		want["kind="+k] = true
	}
	for _, d := range schemaEnum(t, fleetapi.FleetStatusSchema, "detail") {
		if d != "summary" {
			want["detail="+d] = true
		}
	}
	for _, s := range schemaEnum(t, fleetapi.RequestOverrideSchema, "scope") {
		want["`"+s+"`"] = true
	}
	// The machine policy rules a policy override can lift, as the schema names them.
	for _, r := range fleetapi.RequestOverrideSchema["properties"].(map[string]any)["rules"].(map[string]any)["items"].(map[string]any)["enum"].([]any) {
		want[r.(string)] = true
	}
	for _, s := range []string{"fleet_status", "manage_work", "inspect", "request_override", "set_policy", "ask_user",
		"duration_minutes", "target", "prev_attempt_id", "retry_limit", "note"} {
		want[s] = true
	}
	// Every failure category an attempt can carry that calls for a response.
	for _, c := range []protocol.ErrorKind{protocol.ErrKindOOM, protocol.ErrKindDiskFull, protocol.ErrKindTimeout, protocol.ErrKindMissingTool,
		protocol.ErrKindMemoryPressureShed, protocol.FailureHostMemoryFull, protocol.ErrKindLost, protocol.ErrKindUsageLimit,
		protocol.ErrKindRateLimit, protocol.ErrKindAuth, protocol.ErrKindModel, protocol.ErrKindNotFound, protocol.ErrKindConflict,
		protocol.ErrKindVerify, protocol.ErrKindAgentError, protocol.ErrKindExit, protocol.ErrKindProtocol, protocol.ErrKindOther,
		protocol.ErrKindCanceled} {
		want["`"+string(c)+"`"] = true
	}
	for s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("scheduler skill does not mention %s", s)
		}
	}
	// Who writes rules: the user and Syre (learned rules).
	for _, s := range []string{"The user writes rules", "Syre learns rules", "`learned`"} {
		if !strings.Contains(body, s) {
			t.Errorf("scheduler skill does not say %q", s)
		}
	}
}

// writeRuleRe finds a sentence that pairs a writing verb with placement rules.
var writeRuleRe = regexp.MustCompile(`(?i)\b(write|writes|create|add|record|edit|edits|change|set|update|end|ends|delete|remove)\b[^.,;:()]{0,30}\brules?\b|\brules?\b[^.,;:()]{0,30}\b(write|create|add|record|edit|set|update|delete|remove)\b`)

// TestSchedulerSkillNeverTellsTheAgentToWriteRules: rules are written by the user and
// learned by Syre (docs/design/autopilot.md "Scheduling surface"); the orchestrator only
// reads them. Every sentence of the skill and of the scheduling prompts that pairs a
// writing verb with rules must forbid it or give it to the user or Syre.
func TestSchedulerSkillNeverTellsTheAgentToWriteRules(t *testing.T) {
	t.Parallel()
	allowed := regexp.MustCompile(`(?i)\b(never|no tool|don't|not|the user|syre learns|syre writes|syre prefers|lapses|ends it)\b`)
	// The check itself catches what plan.md once asked for ("recording rules").
	for _, bad := range []string{"Record a placement rule for the work key", "After a migration, add rules that prefer the bigger machine"} {
		if !writeRuleRe.MatchString(bad) || allowed.MatchString(bad) {
			t.Fatalf("the check misses %q", bad)
		}
	}
	for name, text := range map[string]string{
		"skill":                 orchestrator.SchedulerSkillMD,
		"SchedulingPrompt":      orchestrator.SchedulingPrompt,
		"SchedulingSkillPrompt": orchestrator.SchedulingSkillPrompt,
	} {
		if strings.Contains(text, "/api/placement/rules") {
			t.Errorf("%s names the rule-writing endpoint", name)
		}
		// Sentences: split on full stops, line breaks and table cells.
		for _, sentence := range regexp.MustCompile(`[.\n|]`).Split(text, -1) {
			if writeRuleRe.MatchString(sentence) && !allowed.MatchString(sentence) {
				t.Errorf("%s tells the agent to write rules: %q", name, strings.TrimSpace(sentence))
			}
		}
	}
	// The pointer prompt keeps the rule on its own, before the skill is loaded.
	if !strings.Contains(orchestrator.SchedulingSkillPrompt, "never write rules") {
		t.Error("SchedulingSkillPrompt lacks the never-write-rules rule")
	}
}

func TestOrchestratorPromptPointsAtTheSkillOnlyWhereTheAgentLoadsIt(t *testing.T) {
	t.Parallel()
	if len(orchestrator.SchedulingSkillPrompt) >= len(orchestrator.SchedulingPrompt) {
		t.Errorf("the skill pointer (%d bytes) should be shorter than the prompt it replaces (%d)",
			len(orchestrator.SchedulingSkillPrompt), len(orchestrator.SchedulingPrompt))
	}
	for _, agent := range []string{"claude", "codex", "grok", "copilot", "agy"} {
		p := orchestrator.AgentSystemPrompt(true, agent)
		if !strings.Contains(p, orchestrator.SchedulingSkillPrompt) || strings.Contains(p, orchestrator.SchedulingPrompt) {
			t.Errorf("%s: orchestrator prompt should point at the skill instead of carrying the scheduling prompt", agent)
		}
		if sk := orchestrator.OrchestratorSkills(agent); len(sk) != 1 || sk[0].Name != orchestrator.SchedulerSkillName || sk[0].Content != orchestrator.SchedulerSkillMD {
			t.Errorf("%s: orchestrator skills = %+v", agent, sk)
		}
	}
	p := orchestrator.AgentSystemPrompt(true, "mock")
	if !strings.Contains(p, orchestrator.SchedulingPrompt) || strings.Contains(p, "syre-scheduler") {
		t.Error("an agent without skills should get the scheduling prompt folded in")
	}
	if len(orchestrator.OrchestratorSkills("mock")) != 0 {
		t.Error("an agent without skills got skills")
	}
}

func TestOrchestratorChatOpenCarriesTheSchedulerSkill(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	_, open, _ := openChat(t, cs, w, b, map[string]any{"fleet_tools": true})
	if len(open.Skills) != 1 || open.Skills[0].Name != orchestrator.SchedulerSkillName || open.Skills[0].Content != orchestrator.SchedulerSkillMD {
		t.Fatalf("orchestrator open skills = %+v", open.Skills)
	}
	if !strings.Contains(open.SystemPrompt, orchestrator.SchedulingSkillPrompt) {
		t.Errorf("orchestrator prompt does not point at the skill: %q", open.SystemPrompt)
	}
	_, plain, _ := openChat(t, cs, w, b, map[string]any{"fleet_tools": false})
	if len(plain.Skills) != 0 || strings.Contains(plain.SystemPrompt, "syre-scheduler") {
		t.Fatalf("a plain agent chat got the scheduler skill: %+v", plain.Skills)
	}
}
