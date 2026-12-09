package pipeline

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// pipeline.gate: the gate (an issue gate's steps) in checkouts the hub restored here, an
// epic's integration branch before its one delivery (docs/design/epic-consolidator.md).

// gateTimeout is a gate's default per-step timeout (the hub names one).
const gateTimeout = 20 * time.Minute

// gateOutputMax caps the failing step's output in the answer.
const gateOutputMax = 8 << 10

func (m *Module) onGate(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineGate](env)
	if err != nil || p.OpID == "" {
		m.logger.Warn("decode pipeline.gate failed", "err", err)
		return
	}
	go func() {
		res := m.gate(ctx, p)
		res.OpID = p.OpID
		if errors.Is(ctx.Err(), context.Canceled) {
			return // syred is stopping: the hub asks again
		}
		m.host.Send(protocol.MsgPipelineGated, res)
	}()
}

// gate runs p's gate.
func (m *Module) gate(ctx context.Context, p protocol.PipelineGate) protocol.PipelineGated {
	if msg := m.host.Refusal(protocol.WorkPipeline); msg != "" {
		return protocol.PipelineGated{Error: msg}
	}
	_, allowed, err := m.host.WorkdirRoot()
	if err != nil {
		return protocol.PipelineGated{Error: err.Error()}
	}
	dir, err := gitutil.ValidateWorkdir(p.Dir, allowed)
	if err != nil {
		return protocol.PipelineGated{Error: err.Error()}
	}
	repos := make([]GateRepo, 0, len(p.Repos))
	for _, r := range p.Repos {
		wt, err := gitutil.ValidateWorkdir(r.Checkout, allowed)
		if err != nil {
			return protocol.PipelineGated{Error: err.Error()}
		}
		repos = append(repos, GateRepo{Name: r.Repo, Checkout: wt, BaseSHA: r.Base, Pipeline: r.Pipeline})
	}
	timeout := cmp.Or(time.Duration(p.TimeoutS)*time.Second, gateTimeout)
	g, err := IssueGate(ctx, p.VerifyCmd, dir, repos, timeout)
	var gerr *GateError
	var res Result
	switch {
	case errors.As(err, &gerr):
		res = gerr.Result()
	case err != nil:
		return protocol.PipelineGated{Error: err.Error()}
	case len(g.Steps) == 0:
		return protocol.PipelineGated{Passed: true}
	default:
		dctx, cancel := context.WithTimeout(ctx, timeout*time.Duration(len(g.Steps)))
		res = Run(dctx, g.Steps, Options{Guard: &launch.Spec{Owner: "gate:" + p.OpID, Kind: protocol.ShedSessionVerify,
			Priority: guard.PriorityIssue, Headless: true, Agent: "verify"}})
		cancel()
	}
	out := protocol.PipelineGated{Steps: len(res.Steps), Passed: res.Failure() == nil && !res.Canceled && res.Shed == nil}
	if f := res.Failure(); f != nil {
		out.FailedStep, out.Exit, out.Output = f.Name, f.Exit, redact.Tail(string(f.Output), gateOutputMax)
	}
	if res.Canceled || res.Shed != nil {
		out.Error = "the gate did not finish on this machine"
	}
	return out
}
