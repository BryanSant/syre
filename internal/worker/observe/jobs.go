package observe

import (
	"path/filepath"
	"regexp"
	"sync"

	"github.com/BryanSant/syre/internal/protocol"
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

// Some agents never record when a background shell ends: cursor-agent writes the exit
// code only into the shell's output file, so a chat that has gone quiet never says it.
// Such an agent registers a poller (from an init function, like its output rule); syred
// calls it every few seconds for each running shell job of that agent whose output file
// the agent's rule accepts.

// JobPoller reads a running job's output file (already accepted by the agent's rule) and
// says what it shows: protocol.JobRunning, or a finished state (protocol.JobDone,
// JobFailed, JobKilled) with the exit code when known. ok is false when it can't tell
// (no such file yet, a shape it doesn't know).
type JobPoller func(job protocol.BackgroundJob, outputFile string) (state string, exit *int, ok bool)

var jobPollers = map[string]JobPoller{}

// RegisterJobPoller sets agent's poller (from an init function).
func RegisterJobPoller(agent string, p JobPoller) {
	jobOutputMu.Lock()
	defer jobOutputMu.Unlock()
	jobPollers[agent] = p
}

// HasJobPoller reports whether agent registered a poller.
func HasJobPoller(agent string) bool {
	jobOutputMu.RLock()
	defer jobOutputMu.RUnlock()
	return jobPollers[agent] != nil
}

// PollJob asks agent's poller about its job whose output goes to outputFile. ok is false
// without a poller, or when the agent's rule doesn't accept the file.
func PollJob(agent string, job protocol.BackgroundJob, outputFile string) (state string, exit *int, ok bool) {
	jobOutputMu.RLock()
	p := jobPollers[agent]
	jobOutputMu.RUnlock()
	if p == nil || !JobOutputOK(agent, outputFile, job.AgentTaskID) {
		return "", nil, false
	}
	return p(job, filepath.Clean(outputFile))
}

// claude writes a background shell's output to …/claude-<uid>/…/tasks/<task id>.output.
func init() {
	RegisterJobOutput("claude", MatchJobOutput(regexp.MustCompile(`/claude-[^/]+/.*/tasks/([A-Za-z0-9_-]+)\.output$`)))
}
