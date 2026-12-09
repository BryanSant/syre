// Package schedtest is the scheduling evaluation suite (SYR-5CG2N): scenarios that put
// Syre Orchestrator in front of a synthetic fleet and score what it does. It is a test
// rig: only internal/controller's tests import it, never a package that ships.
//
// The fleet itself (hub, machines with resource profiles, the clock) is built by the
// suite's driver in internal/controller (sched_eval_test.go), which needs the hub's
// internals. This package holds what does not: the orchestrator that plays the
// scenarios, the playbook it reads from the scheduler skill, and the scored report.
//
// Two orchestrators play the same scenarios through the same MCP surface an Orchestrator
// chat gets (the chat's own relayed MCP server, with the syre-scheduler skill that
// the chat's agent.chat.open carried installed where syred installs it):
//
//   - Scripted (the default, and what CI runs): a deterministic orchestrator whose
//     decisions come from the installed SKILL.md. It parses the skill's failure
//     category table into responses and follows its rules (dispatch without a
//     machine, explain before naming one, read attempts first, never write rules,
//     loosen only through request_override). Change the skill and its behaviour, and
//     so the scores, change with it. No LLM.
//   - Agent (opt-in, SYRE_SCHED_EVAL_ORCHESTRATOR=claude): a real orchestrator agent CLI
//     given the scenario's prompt, the same MCP server and the installed skill, for
//     manual evaluation. Never on in CI.
package schedtest

import (
	"errors"
	"regexp"
	"strings"
)

// Response is what the playbook says to do about a failure category.
type Response string

const (
	// RespMigrate moves the work to a machine that fixes the failure.
	RespMigrate Response = "migrate"
	// RespSwitchAccount runs the work again on another account or agent.
	RespSwitchAccount Response = "switch_account"
	// RespAskUser hands the problem to the user.
	RespAskUser Response = "ask_user"
	// RespNothing leaves it to Syre (it requeues on its own).
	RespNothing Response = "nothing"
	// RespRequeue sends stranded work back to the queue.
	RespRequeue Response = "requeue"
	// RespInvestigate reads the run's output; a new machine won't help.
	RespInvestigate Response = "investigate"
)

// Playbook is what the scripted orchestrator takes from the scheduler skill.
type Playbook struct {
	// Responses maps each failure category in the skill's table to its response.
	Responses map[string]Response
	// TrustScheduler: the skill says to dispatch without a machine by default.
	TrustScheduler bool
	// ExplainFirst: the skill says to run manage_work action=explain before naming a
	// machine.
	ExplainFirst bool
	// AttemptsFirst: the skill says to read attempts first after a failure.
	AttemptsFirst bool
	// NeverWriteRules: the skill says the orchestrator never writes placement rules.
	NeverWriteRules bool
	// OverrideScopes are the request_override scopes the skill lists.
	OverrideScopes []string
}

var (
	codeRe    = regexp.MustCompile("`([a-z_]+)`")
	sectionRe = regexp.MustCompile(`(?m)^## (\d+)\. (.*)$`)
)

// sections splits the skill body into its numbered sections, by number.
func sections(md string) map[string]string {
	out := map[string]string{}
	locs := sectionRe.FindAllStringSubmatchIndex(md, -1)
	for i, l := range locs {
		end := len(md)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		out[md[l[2]:l[3]]] = md[l[0]:end]
	}
	return out
}

// tableRows are the cells of a section's markdown table rows (header and rule rows
// dropped).
func tableRows(section string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|---") || strings.HasPrefix(line, "| ---") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		rows = append(rows, cells)
	}
	if len(rows) > 0 {
		rows = rows[1:] // the header
	}
	return rows
}

// classify reads a response cell of the failure table.
func classify(cell string) Response {
	c := strings.ToLower(cell)
	switch {
	case strings.HasPrefix(c, "nothing"):
		return RespNothing
	case strings.Contains(c, "another account"):
		return RespSwitchAccount
	case strings.Contains(c, "migrate"):
		return RespMigrate
	case strings.Contains(c, "requeue"):
		return RespRequeue
	case strings.Contains(c, "ask_user"), strings.HasPrefix(c, "the user"):
		return RespAskUser
	default:
		return RespInvestigate
	}
}

// ParseSkill reads the playbook out of the scheduler skill's SKILL.md. It fails when
// the skill has lost what the scenarios depend on (the failure category table), so a
// reshaped skill fails the suite instead of quietly scoring a blind orchestrator.
func ParseSkill(md string) (Playbook, error) {
	_, body, ok := strings.Cut(strings.TrimPrefix(md, "---\n"), "\n---\n")
	if !strings.HasPrefix(md, "---\n") || !ok {
		return Playbook{}, errors.New("SKILL.md has no frontmatter")
	}
	secs := sections(body)
	pb := Playbook{Responses: map[string]Response{}}
	for _, sec := range secs {
		title := strings.ToLower(sec[:strings.IndexByte(sec, '\n')+1])
		switch {
		case strings.Contains(title, "failure category"):
			for _, row := range tableRows(sec) {
				if len(row) < 3 {
					continue
				}
				resp := classify(row[2])
				for _, m := range codeRe.FindAllStringSubmatch(row[0], -1) {
					pb.Responses[m[1]] = resp
				}
			}
		case strings.Contains(title, "trust the scheduler"):
			pb.TrustScheduler = strings.Contains(sec, "without `machine`")
			pb.ExplainFirst = strings.Contains(sec, "action=explain")
		case strings.Contains(title, "read before acting"):
			pb.AttemptsFirst = strings.Contains(strings.ToLower(sec), "read attempts first")
		case strings.Contains(title, "placement rules"):
			pb.NeverWriteRules = strings.Contains(sec, "never write them") || strings.Contains(sec, "you don't either")
		case strings.Contains(title, "override"):
			for _, row := range tableRows(sec) {
				if m := codeRe.FindStringSubmatch(row[0]); m != nil {
					pb.OverrideScopes = append(pb.OverrideScopes, m[1])
				}
			}
		}
	}
	if len(pb.Responses) == 0 {
		return pb, errors.New("SKILL.md has no failure category table")
	}
	return pb, nil
}
