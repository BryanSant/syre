package observe

import (
	stdpath "path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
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

// isAbsAgentPath reports whether p is an absolute path in either Unix (/...) or Windows
// (C:\..., C:/..., \\...) form: agents on Windows may write either style.
func isAbsAgentPath(p string) bool {
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) || filepath.IsAbs(p) {
		return true
	}
	return len(p) >= 3 && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

// cleanAgentPath returns p cleaned and slash-separated, keeping any Windows drive prefix
// so ".." cannot escape past the drive root.
func cleanAgentPath(p string) string {
	s := strings.ReplaceAll(p, `\`, "/")
	if len(s) >= 3 && (s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z') && s[1] == ':' && s[2] == '/' {
		return s[:2] + stdpath.Clean(s[2:])
	}
	return stdpath.Clean(s)
}

// JobOutputOK reports whether syred may read path as the output of agent's job taskID.
func JobOutputOK(agent, path, taskID string) bool {
	// Only a path that is absolute on this host: on Linux or macOS, a "C:\..." path
	// would be opened relative to the current directory.
	if path == "" || taskID == "" || !(filepath.IsAbs(path) || runtime.GOOS == "windows" && isAbsAgentPath(path)) {
		return false
	}
	jobOutputMu.RLock()
	rule := jobOutputRules[agent]
	jobOutputMu.RUnlock()
	return rule != nil && rule(cleanAgentPath(path), taskID)
}

// MatchJobOutput is a rule from a pattern whose first group must equal the job's id.
func MatchJobOutput(re *regexp.Regexp) JobOutputRule {
	return func(path, taskID string) bool {
		m := re.FindStringSubmatch(path)
		return m != nil && m[1] == taskID
	}
}

// Some agents never record when a background shell ends: grok 2.0 writes the exit
// code only into the shell's output file, so a chat that has gone quiet never says it.
// Such an agent registers a poller (from an init function, like its output rule); syred
// calls it every few seconds for each running shell job of that agent whose output file
// the agent's rule accepts.

// JobPoller reads a running job's output file (already accepted by the agent's rule) and
// says what it shows: protocol.JobRunning, or a finished state (protocol.JobDone,
// JobFailed, JobKilled) with the exit code when known. ok is false when it can't tell
// (no such file yet, a shape it doesn't know).
type JobPoller func(job protocol.BackgroundJob, outputFile string) (state protocol.JobState, exit *int, ok bool)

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
func PollJob(agent string, job protocol.BackgroundJob, outputFile string) (state protocol.JobState, exit *int, ok bool) {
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
