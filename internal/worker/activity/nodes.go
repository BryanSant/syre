package activity

import (
	"cmp"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// JobLinger is how long a finished node the agent reported stays with its result.
const JobLinger = 15 * time.Second

// AgentNodeState is the node state of an agent doing activity state s ("" for one a
// running agent does not report: blocked, queued, done, error).
func AgentNodeState(s protocol.ActivityState) protocol.NodeState {
	switch s {
	case protocol.ActivityThinking:
		return protocol.NodeThinking
	case protocol.ActivityWorking:
		return protocol.NodeWorking
	case protocol.ActivitySpeaking:
		return protocol.NodeSpeaking
	case protocol.ActivityAsking:
		return protocol.NodeAsking
	case protocol.ActivityBlocked, protocol.ActivityQueued, protocol.ActivityDone, protocol.ActivityError:
	}
	return ""
}

// JobNode is the node of a job the agent reports starting (e.Kind set), at at: a shell
// it runs in the background, or a sub-agent.
func JobNode(e *protocol.AgentJob, at time.Time) protocol.ActivityNode {
	kind := protocol.NodeShell
	if e.Kind == protocol.JobAgent {
		kind = protocol.NodeSubagent
	}
	return protocol.ActivityNode{ID: cmp.Or(e.ToolCallID, e.TaskID), Kind: kind, Title: e.Title, Command: e.Command,
		AgentType: e.AgentType, Background: e.Background, State: protocol.NodeRunning, StartedAt: at.UTC(),
		Since: at.UTC(), ToolCallID: e.ToolCallID, AgentTaskID: e.TaskID, PID: e.PID,
		HasOutput: kind == protocol.NodeSubagent || e.OutputFile != "", Source: protocol.NodeSourceAgent}
}

// ApplyJob folds a later step of the job into its node: the agent's id for it, its
// output, that it runs in the background, how it ended. A job that was over runs
// again when the agent says so (a sub-agent resumed with a new message).
func ApplyJob(n *protocol.ActivityNode, e *protocol.AgentJob, at time.Time) {
	if e.TaskID != "" && n.AgentTaskID == "" {
		n.AgentTaskID = e.TaskID
	}
	if e.OutputFile != "" {
		n.HasOutput = true
	}
	if e.Background {
		n.Background = true
	}
	if e.Title != "" && n.Title == "" {
		n.Title = e.Title // claude's async launch names its description
	}
	if e.PID > 0 {
		n.PID = e.PID // the process tree's shell with this pid is this job's
	}
	switch e.Status {
	case protocol.JobDone:
		Finish(n, protocol.NodeDone, e.ExitCode, at)
	case protocol.JobFailed:
		Finish(n, protocol.NodeFailed, e.ExitCode, at)
	case protocol.JobKilled:
		Finish(n, protocol.NodeKilled, e.ExitCode, at)
	case protocol.JobRunning:
		if n.Finished() {
			n.State, n.Since, n.EndedAt, n.ExitCode = protocol.NodeRunning, at.UTC(), time.Time{}, nil
		}
	}
}

// Finish ends n in state at at.
func Finish(n *protocol.ActivityNode, state protocol.NodeState, exit *int, at time.Time) {
	n.State, n.Since, n.EndedAt, n.Label = state, at.UTC(), at.UTC(), ""
	if exit != nil {
		code := *exit
		n.ExitCode = &code
	}
}

// Procs is what the process poller knows of a session's processes (ownership.Walk with
// the tracker's detail).
type Procs []ownership.Proc

// Tree builds a session's tree (ownership.Build): the nodes its agent reported, the
// shell calls in flight and its processes.
func Tree(reported []protocol.ActivityNode, calls []ownership.Call, procs Procs, describe func(ownership.ProcRef) (ownership.AgentInfo, bool)) (nodes, held []protocol.ActivityNode) {
	return ownership.Build(ownership.Input{Reported: reported, Calls: calls, Procs: procs, Describe: describe})
}
