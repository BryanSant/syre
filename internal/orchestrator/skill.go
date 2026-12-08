package orchestrator

import (
	_ "embed"

	"github.com/BryanSant/syre/internal/protocol"
)

// The scheduler skill (SYR-BPFVN): the orchestrator's playbook for Syre's scheduling
// surface. It is the long form of SchedulingPrompt. The hub sends it in every
// orchestrator chat's agent.chat.open (protocol.AgentChatOpen.Skills) and syred installs
// it for the agent (internal/worker/chat/skills.go): as a plugin skill for claude,
// copilot and grok (shown as syre:syre-scheduler in claude, copilot and codex), as an extra
// skill root for codex, as a skills.paths entry in OPENCODE_CONFIG_CONTENT for opencode, as
// --skill for pi, and in the user skill folder for agy and muse. The chat's
// prompt then carries only SchedulingSkillPrompt. Agents without skills (and the
// API-key backend) get SchedulingPrompt instead.

// SchedulerSkillName is the scheduler skill's name (its folder and frontmatter name).
const SchedulerSkillName = "syre-scheduler"

// SchedulerSkillMD is the scheduler skill's SKILL.md, frontmatter included.
//
//go:embed skills/syre-scheduler/SKILL.md
var SchedulerSkillMD string

// SchedulingSkillPrompt is the scheduling part of the orchestrator prompt for agents that
// load skills. It keeps the rules that must hold even before the skill is loaded (trust
// the scheduler, policy and rules are the user's) and points at the skill for the rest.
const SchedulingSkillPrompt = `Scheduling (Syre places work itself; step in only when it can't, or the user asks): leave machine empty on dispatch. Before you pick or change a machine, explain a placement, respond to a failed or stranded run, migrate or requeue work, read placement rules or ask for an exception, load the syre-scheduler skill and follow it.
Operator policy (machine policy, placement rules, caps, quiet hours) is the user's; never work around it and never write rules. set_policy only tightens. Anything that loosens is request_override, which waits for the user's approval.`

// skillAgents are the agent chat drivers syred installs skills for.
// kiro is not one: kiro-cli 3.9.0's `acp` has no per-session skill option and Syre has no
// verified skill folder for it, so its orchestrator prompt carries SchedulingPrompt.
var skillAgents = map[string]bool{"claude": true, "codex": true, "grok": true, "copilot": true, "agy": true, "muse": true, "opencode": true, "pi": true}

// AgentLoadsSkills reports whether syred installs the orchestrator's skills for agent,
// so its prompt can point at them instead of carrying them.
func AgentLoadsSkills(agent string) bool { return skillAgents[agent] }

// OrchestratorSkills are the skills an orchestrator chat on agent gets (none for an agent
// without skills: its prompt carries SchedulingPrompt instead).
func OrchestratorSkills(agent string) []protocol.AgentSkill {
	if !AgentLoadsSkills(agent) {
		return nil
	}
	return []protocol.AgentSkill{{Name: SchedulerSkillName, Content: SchedulerSkillMD}}
}

// schedulingPromptFor is the scheduling part of the orchestrator prompt on agent.
func schedulingPromptFor(agent string) string {
	if AgentLoadsSkills(agent) {
		return SchedulingSkillPrompt
	}
	return SchedulingPrompt
}
