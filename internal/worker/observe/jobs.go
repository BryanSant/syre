package observe

import (
	"path/filepath"
	"regexp"
	"sync"
)

// Background jobs' output files (SYR-MVBMN). A job event may name the file its shell
// writes to (protocol.AgentJob.OutputFile), and syred reads its end when a browser expands
// the job. The name comes from the agent's records, so syred only opens a file that the
// agent's own rule accepts: a path of the shape that agent writes, ending in the job's id.
// Each agent's source registers its rule from its own file (init), so adding one never
// touches another agent's code.

// JobOutputRule reports whether path (cleaned, slash-separated) is where agent writes the
// output of its background job taskID.
type JobOutputRule func(path, taskID string) bool

var (
	jobOutputMu    sync.RWMutex
	jobOutputRules = map[string]JobOutputRule{}
)

// RegisterJobOutput sets agent's rule (from an init function).
func RegisterJobOutput(agent string, rule JobOutputRule) {
	jobOutputMu.Lock()
	defer jobOutputMu.Unlock()
	jobOutputRules[agent] = rule
}

// JobOutputOK reports whether syred may read path as the output of agent's job taskID.
func JobOutputOK(agent, path, taskID string) bool {
	if path == "" || taskID == "" {
		return false
	}
	jobOutputMu.RLock()
	rule := jobOutputRules[agent]
	jobOutputMu.RUnlock()
	clean := filepath.ToSlash(filepath.Clean(path))
	return rule != nil && filepath.IsAbs(path) && rule(clean, taskID)
}

// MatchJobOutput is a rule from a pattern whose first group must equal the job's id.
func MatchJobOutput(re *regexp.Regexp) JobOutputRule {
	return func(path, taskID string) bool {
		m := re.FindStringSubmatch(path)
		return m != nil && m[1] == taskID
	}
}

// claude writes a background shell's output to …/claude-<uid>/…/tasks/<task id>.output.
func init() {
	RegisterJobOutput("claude", MatchJobOutput(regexp.MustCompile(`/claude-[^/]+/.*/tasks/([A-Za-z0-9_-]+)\.output$`)))
}
