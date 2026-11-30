package activity

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/protocol"
)

// MergeJobs makes a session's job list (SYR-G96YR): the jobs the agent reported
// (reported, in their order) matched with the shells of its process tree, then the
// sub-agents only the engine stream reports, then the shells no job claimed. A reported
// shell job takes the pid, busy state and command of the process running its command; a
// running shell job with no process yet shows as running. At most protocol.MaxJobs,
// keeping running jobs before finished ones.
func MergeJobs(reported []protocol.BackgroundJob, shells []protocol.ShellInfo, subagents []protocol.SubagentActivity) []protocol.BackgroundJob {
	used := make([]bool, len(shells))
	out := make([]protocol.BackgroundJob, 0, len(reported)+len(subagents)+len(shells))
	seen := map[string]bool{}
	for _, j := range reported {
		seen[j.ID] = true
		if j.Kind == protocol.JobShell && !j.Finished() {
			if i := matchShell(j, shells, used); i >= 0 {
				used[i] = true
				sh := shells[i]
				j.PID, j.ProcStartedAt, j.Dangling, j.Source = sh.PID, sh.StartedAt, sh.Dangling, protocol.JobSourceBoth
				if j.Command == "" {
					j.Command = sh.Command
				}
				st := protocol.JobIdle
				if sh.Busy {
					st = protocol.JobRunning
				}
				if st != j.State {
					j.State, j.Since = st, sh.Since
				}
			}
		}
		if j.Source == "" {
			j.Source = protocol.JobSourceAgent
		}
		out = append(out, j)
	}
	for _, s := range subagents {
		if seen[s.ID] {
			continue
		}
		out = append(out, protocol.BackgroundJob{ID: s.ID, Kind: protocol.JobAgent, Title: s.Title, State: s.State,
			Label: s.Label, StartedAt: s.Since, Since: s.Since, ToolCallID: s.ID, Source: protocol.JobSourceAgent})
	}
	for i, sh := range shells {
		if used[i] {
			continue
		}
		out = append(out, ShellJob(sh))
	}
	return capJobs(out)
}

// ShellJob is the job of a shell only the process tree shows.
func ShellJob(sh protocol.ShellInfo) protocol.BackgroundJob {
	st := protocol.JobIdle
	if sh.Busy {
		st = protocol.JobRunning
	}
	return protocol.BackgroundJob{
		ID:   fmt.Sprintf("pid:%d:%d", sh.PID, sh.StartedAt.UnixMilli()),
		Kind: protocol.JobShell, Command: sh.Command, State: st, StartedAt: sh.StartedAt, Since: sh.Since,
		PID: sh.PID, ProcStartedAt: sh.StartedAt, Dangling: sh.Dangling, Source: protocol.JobSourceProcess,
	}
}

// capJobs keeps at most MaxJobs, dropping finished jobs first (the oldest of them).
func capJobs(jobs []protocol.BackgroundJob) []protocol.BackgroundJob {
	for len(jobs) > protocol.MaxJobs {
		drop := -1
		for i, j := range jobs {
			if j.Finished() && (drop < 0 || j.EndedAt.Before(jobs[drop].EndedAt)) {
				drop = i
			}
		}
		if drop < 0 {
			return jobs[:protocol.MaxJobs]
		}
		jobs = append(jobs[:drop], jobs[drop+1:]...)
	}
	return jobs
}

// matchShell finds the unused shell running j: the process the agent named (j.PID), else
// the one running j's command (the same command line, or the process's capped command a
// prefix of it). When several match, the oldest that started no earlier than the job
// (less a second of clock skew) wins.
func matchShell(j protocol.BackgroundJob, shells []protocol.ShellInfo, used []bool) int {
	if j.PID > 0 {
		// The agent named the shell's process (grok 2.0 runs commands through a shell
		// whose command line is its own wrapper, not the command).
		for i, sh := range shells {
			if !used[i] && sh.PID == j.PID {
				return i
			}
		}
	}
	want := normCommand(j.Command)
	if want == "" {
		return -1
	}
	best := -1
	for i, sh := range shells {
		if used[i] || !sameCommand(want, normCommand(sh.Command)) {
			continue
		}
		if !j.StartedAt.IsZero() && sh.StartedAt.Before(j.StartedAt.Add(-time.Second)) {
			continue // older than the call: another run of the same command
		}
		if best < 0 || sh.StartedAt.Before(shells[best].StartedAt) {
			best = i
		}
	}
	return best
}

func normCommand(s string) string { return strings.Join(strings.Fields(s), " ") }

// sameCommand: equal, or got is want cut short ("…" at the end, as the tracker caps it).
func sameCommand(want, got string) bool {
	if got == "" {
		return false
	}
	if want == got {
		return true
	}
	if cut, ok := strings.CutSuffix(got, "…"); ok && utf8.RuneCountInString(cut) >= 20 {
		return strings.HasPrefix(want, cut)
	}
	return false
}
