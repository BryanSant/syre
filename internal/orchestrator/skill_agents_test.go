package orchestrator

import "testing"

// TestSkillAgents: an orchestrator chat points at the scheduler skill only on an agent
// syred hands skills to; the others carry the whole SchedulingPrompt.
func TestSkillAgents(t *testing.T) {
	for agent, loads := range map[string]bool{
		"claude": true, "codex": true, "grok": true, "copilot": true, "agy": true, "muse": true,
		"opencode": true, "pi": true, "kiro": false, "cursor": false,
	} {
		if got := AgentLoadsSkills(agent); got != loads {
			t.Errorf("%s: AgentLoadsSkills = %v, want %v", agent, got, loads)
		}
		want := SchedulingPrompt
		if loads {
			want = SchedulingSkillPrompt
		}
		if schedulingPromptFor(agent) != want {
			t.Errorf("%s: wrong scheduling prompt", agent)
		}
		if (len(OrchestratorSkills(agent)) > 0) != loads {
			t.Errorf("%s: OrchestratorSkills = %v", agent, OrchestratorSkills(agent))
		}
	}
}
