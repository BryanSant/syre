package chat

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/pipeline"
)

// gateReadTimeout bounds reading the gate's pipelines (git, before any step runs).
const gateReadTimeout = time.Minute

// gateOutcome is an issue gate's run: the steps' result and the repos whose diff
// touches .syre/.
type gateOutcome struct {
	result      pipeline.Result
	syreChanged []string
}

// gateRepos pairs each provisioned worktree with its base commit and the hub-stored
// pipeline its binding carries.
func gateRepos(wts []protocol.TaskWorktree, baseSHAs map[string]string, bindings []protocol.TaskRepoBinding) []pipeline.GateRepo {
	hub := make(map[string]string, len(bindings))
	for _, b := range bindings {
		hub[b.RepoName] = b.Pipeline
	}
	out := make([]pipeline.GateRepo, 0, len(wts))
	for _, wt := range wts {
		base := wt.BaseSHA
		if b := baseSHAs[wt.RepoName]; b != "" {
			base = b
		}
		out = append(out, pipeline.GateRepo{Name: wt.RepoName, Worktree: wt.WorktreePath, BaseSHA: base, Pipeline: hub[wt.RepoName]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// runIssueGate runs the issue's gate after a turn ended (docs/design/autopilot.md,
// "Verification gate and self-repair"): its verify_cmd, then each repo's pipeline gate
// steps. While it runs the chat is verifying and a cancel stops it. ok is false when the
// chat's session was replaced meanwhile; the turn end is then dropped.
func (m *Manager) runIssueGate(c *chatState, gen int, verifyCmd, issueDir string, repos []pipeline.GateRepo, timeout time.Duration, ctr *protocol.ContainerSpec) (gateOutcome, bool) {
	rctx, rcancel := context.WithTimeout(context.Background(), gateReadTimeout)
	g, err := pipeline.IssueGate(rctx, verifyCmd, issueDir, repos, timeout)
	rcancel()
	out := gateOutcome{syreChanged: g.SyreChanged}
	var gerr *pipeline.GateError
	if errors.As(err, &gerr) {
		m.log.Warn("issue gate cannot read a pipeline", "chat_id", c.id, "err", err)
		out.result = gerr.Result()
		return out, true
	}
	if len(g.Steps) == 0 {
		return out, true
	}

	vctx, vcancel := context.WithCancel(context.Background())
	c.mu.Lock()
	if c.gen != gen {
		c.mu.Unlock()
		vcancel()
		return out, false
	}
	c.verifying = true
	c.verifyCancel = vcancel
	c.mu.Unlock()

	// One deadline for the whole gate: every step has the same timeout and the run
	// stops when it is spent.
	dctx, dcancel := context.WithTimeout(vctx, timeout)
	out.result = pipeline.Run(dctx, g.Steps, pipeline.Options{Guard: &launch.Spec{
		Owner: verifyOwner(c.id), Kind: protocol.ShedSessionVerify, Priority: guard.PriorityIssue, Headless: true,
		Agent: "verify", Container: ctr,
	}})
	dcancel()
	vcancel()

	c.mu.Lock()
	c.verifying = false
	c.verifyCancel = nil
	stillValid := c.gen == gen
	c.mu.Unlock()
	return out, stillValid
}
