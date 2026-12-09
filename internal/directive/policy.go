package directive

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// PolicyWritesSetting is the hub setting that says what set_policy may do.
const PolicyWritesSetting = "orchestrator_policy_writes"

// PolicyWrites is what the Orchestrator's set_policy may do.
type PolicyWrites string

const (
	// PolicyWritesTighten applies a tightening directive at once (the default).
	PolicyWritesTighten PolicyWrites = "tighten"
	// PolicyWritesConfirm holds every change for the user's approval.
	PolicyWritesConfirm PolicyWrites = "confirm"
	// PolicyWritesNone makes set_policy read-only.
	PolicyWritesNone PolicyWrites = "none"
)

// ErrPolicyReadOnly refuses set_policy when orchestrator_policy_writes is none.
var ErrPolicyReadOnly = errors.New("orchestrator_policy_writes is none: set_policy is read-only")

// PolicyWrites is the orchestrator_policy_writes setting now (tighten when unset or
// unreadable).
func (s *Service) PolicyWrites(ctx context.Context) PolicyWrites {
	if s == nil || s.store == nil {
		return PolicyWritesTighten
	}
	raw, _, err := s.store.GetSetting(ctx, PolicyWritesSetting)
	if err != nil {
		return PolicyWritesTighten
	}
	switch PolicyWrites(strings.ToLower(strings.TrimSpace(raw))) {
	case PolicyWritesConfirm:
		return PolicyWritesConfirm
	case PolicyWritesNone:
		return PolicyWritesNone
	case PolicyWritesTighten:
		return PolicyWritesTighten
	default:
		return PolicyWritesTighten
	}
}

// NormalizePolicyWrites checks a new orchestrator_policy_writes value.
func NormalizePolicyWrites(v string) (PolicyWrites, error) {
	switch w := PolicyWrites(strings.ToLower(strings.TrimSpace(v))); w {
	case PolicyWritesTighten, PolicyWritesConfirm, PolicyWritesNone:
		return w, nil
	default:
		return "", fmt.Errorf("orchestrator_policy_writes must be tighten, confirm, or none")
	}
}

// orchestratorActsFor is the user an Orchestrator action is attributed to: the
// authenticated caller when that is a real user, otherwise the most recently
// used device's owner, otherwise "local".
func (s *Service) orchestratorActsFor(ctx context.Context) string {
	if a, ok := audit.AttachedActor(ctx); ok {
		u := strings.TrimSpace(a.User)
		if u != "" && u != "orchestrator" && u != "system" && !strings.HasPrefix(u, "agent-chat:") {
			return u
		}
	}
	if s != nil && s.store != nil {
		if devs, err := s.store.ListDevices(ctx); err == nil {
			var best store.Device
			for _, d := range devs {
				if d.RevokedAt != nil || strings.TrimSpace(d.CreatedBy) == "" {
					continue
				}
				if best.ID == "" || d.LastUsedAt.After(best.LastUsedAt) {
					best = d
				}
			}
			if best.CreatedBy != "" {
				return best.CreatedBy
			}
		}
	}
	return "local"
}

// OrchestratorCause is the cause of a policy change the Orchestrator makes: the user
// it acts for, through the Orchestrator.
func (s *Service) OrchestratorCause(ctx context.Context) store.Cause {
	return store.Cause{
		Actor:      store.ActorUser,
		Source:     store.SourceOrchestrator,
		ActorID:    s.orchestratorActsFor(ctx),
		Confidence: store.ConfidenceCertain,
	}
}

// SetPolicy applies a tightening directive, holds it for approval, or tells the
// Orchestrator to call request_override when the change would loosen policy.
func (s *Service) SetPolicy(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error) {
	if s == nil || s.store == nil {
		return fleetapi.SetPolicyResult{}, errors.New("policy is unavailable")
	}
	if s.PolicyWrites(ctx) == PolicyWritesNone {
		return fleetapi.SetPolicyResult{}, ErrPolicyReadOnly
	}
	kind := strings.ToLower(strings.TrimSpace(in.Directive))
	if kind == fleetapi.SetPolicyEnd {
		return s.setPolicyEnd(ctx, in)
	}
	if kind == fleetapi.SetPolicyAgentSetup {
		return s.agentSetup(ctx, in)
	}
	var until *time.Time
	if strings.TrimSpace(in.Until) != "" {
		t, err := ParseUntil(in.Until)
		if err != nil {
			return fleetapi.SetPolicyResult{}, errors.New("until must be RFC3339")
		}
		until = &t
	}
	prepared, err := s.prepare(ctx, Input{
		Kind: kind, Target: in.Target, Until: until, Reason: in.Reason, Params: constraintsParams(in.Constraints),
	})
	if err != nil {
		return fleetapi.SetPolicyResult{}, err
	}
	if s.policyLoosens(ctx, prepared) {
		return fleetapi.SetPolicyResult{
			Loosens: true,
			Message: "Raising a cap loosens operator policy. Call request_override and ask the user to approve it.",
		}, nil
	}
	return s.applyPolicy(ctx, prepared)
}

// applyPolicy applies a prepared tightening directive as the Orchestrator, or holds it
// for approval under orchestrator_policy_writes=confirm.
func (s *Service) applyPolicy(ctx context.Context, prepared store.Directive) (fleetapi.SetPolicyResult, error) {
	causedBy := s.OrchestratorCause(ctx)
	if s.PolicyWrites(ctx) == PolicyWritesConfirm {
		p, err := s.proposePolicy(ctx, prepared, causedBy)
		if err != nil {
			return fleetapi.SetPolicyResult{}, err
		}
		return fleetapi.SetPolicyResult{
			Pending: &p,
			Message: "Waiting for approval. The change is a card in Needs you.",
		}, nil
	}
	stored, err := s.Create(cause.With(ctx, causedBy), Input{
		Kind: prepared.Kind, Target: prepared.Target, Until: prepared.Until, Reason: prepared.Reason, Params: prepared.Params,
	})
	if err != nil {
		return fleetapi.SetPolicyResult{}, err
	}
	return fleetapi.SetPolicyResult{
		Applied: &stored,
		Message: cause.DescribeActor(causedBy) + " set " + prepared.Kind + " on " + prepared.Target,
	}, nil
}

// setPolicyEnd refuses set_policy(directive="end"): ending an active directive loosens
// policy, which is the user's to approve.
func (s *Service) setPolicyEnd(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error) {
	ref := strings.TrimSpace(in.Target)
	if ref == "" {
		return fleetapi.SetPolicyResult{}, errors.New("target (the directive id) is required to end a directive")
	}
	id := ids.Resolve(ctx, s.store, ids.Directive, ref)
	d, err := s.store.GetDirective(ctx, id)
	if err != nil {
		return fleetapi.SetPolicyResult{}, err
	}
	if d.EndedAt != nil || !d.ActiveAt(s.Clock()) {
		return fleetapi.SetPolicyResult{}, errors.New("directive is not active")
	}
	return fleetapi.SetPolicyResult{
		Loosens: true,
		Message: "Ending a directive loosens operator policy. Call request_override and ask the user to approve it.",
	}, nil
}

// policyLoosens reports a throttle whose cap is higher than the machine's
// effective cap, or a guardrail mode less strict than the machine's effective one.
// Creating pause, drain, provider.disable or autopilot.pause only restricts.
func (s *Service) policyLoosens(ctx context.Context, d store.Directive) bool {
	if d.Kind == store.DirectiveMachineGuardrails {
		cur := s.EffectiveGuardrails(ctx, d.Target)
		if d.Params.Guardrails == guardrailHermetic || cur == guardrailHermetic {
			// Moving work into or out of containers is not a tightening.
			return d.Params.Guardrails != cur
		}
		return guardrailStrictness(d.Params.Guardrails) < guardrailStrictness(cur)
	}
	if d.Kind != store.DirectiveMachineThrottle || d.Params.MaxConcurrency == nil {
		return false
	}
	w, err := s.store.GetWorker(ctx, d.Target)
	if err != nil {
		return false
	}
	effective := 0
	if p := s.machines.Policy(w); p != nil && p.MaxSessions > 0 {
		effective = p.MaxSessions
	}
	now := s.Clock()
	list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{
		Target: d.Target, Kind: store.DirectiveMachineThrottle, ActiveOnly: true, Now: now, Limit: 50,
	})
	if err == nil {
		for _, cur := range list {
			if !cur.ActiveAt(now) || cur.Params.MaxConcurrency == nil {
				continue
			}
			if effective <= 0 || *cur.Params.MaxConcurrency < effective {
				effective = *cur.Params.MaxConcurrency
			}
		}
	}
	return effective > 0 && *d.Params.MaxConcurrency > effective
}

// EffectiveGuardrails is a machine's guardrail mode now: the newest active
// machine.guardrails directive, else what the daemon reports without directives
// (config or auto). Unknown (no facts yet) reads as adaptive_strict, so nothing
// counts as tightening until the machine has reported.
func (s *Service) EffectiveGuardrails(ctx context.Context, workerID string) string {
	now := s.Clock()
	if list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{
		Target: workerID, Kind: store.DirectiveMachineGuardrails, ActiveOnly: true, Now: now, Limit: 1,
	}); err == nil && len(list) > 0 && list[0].ActiveAt(now) {
		return list[0].Params.Guardrails
	}
	if w, err := s.store.GetWorker(ctx, workerID); err == nil && w.FactsJSON != "" {
		var f protocol.MachineFacts
		if json.Unmarshal([]byte(w.FactsJSON), &f) == nil && (guardrailStrictness(f.GuardrailBaseMode) >= 0 || f.GuardrailBaseMode == guardrailHermetic) {
			return f.GuardrailBaseMode
		}
	}
	return "adaptive_strict"
}

// constraintsParams are set_policy's constraints as directive params.
func constraintsParams(c *fleetapi.PolicyConstraints) store.DirectiveParams {
	if c == nil {
		return store.DirectiveParams{}
	}
	return store.DirectiveParams{
		MaxConcurrency: c.MaxConcurrency,
		CPUCeilingPct:  c.CPUCeilingPct,
		SuspendRunning: c.SuspendRunning,
		Fallback:       c.Fallback,
		Scope:          c.Scope,
		Guardrails:     c.Guardrails,
	}
}

// proposePolicy stores d as a pending proposal (a card in Needs you) and tells
// browsers.
func (s *Service) proposePolicy(ctx context.Context, d store.Directive, causedBy store.Cause) (store.PolicyProposal, error) {
	chatID := ""
	if o, ok := cause.ChatOriginFrom(ctx); ok {
		chatID = o.ID
	}
	p := store.PolicyProposal{
		ChatID:    chatID,
		Kind:      d.Kind,
		Target:    d.Target,
		Params:    d.Params,
		Until:     d.Until,
		Reason:    d.Reason,
		Summary:   s.proposalSummary(d, s.Clock().Location()),
		Status:    store.PolicyProposalPending,
		ActorID:   causedBy.ActorID,
		CreatedAt: s.Clock(),
	}
	stored, err := s.store.CreatePolicyProposal(ctx, p)
	if err != nil {
		return store.PolicyProposal{}, err
	}
	s.updates.Broadcast(protocol.FleetKindPolicyProposal, stored)
	return stored, nil
}

// proposalSummary is the one line a proposal card shows for d.
func (s *Service) proposalSummary(d store.Directive, loc *time.Location) string {
	clock := ""
	if d.Until != nil {
		if loc == nil {
			loc = time.Local
		}
		clock = " until " + d.Until.In(loc).Format("15:04")
	}
	switch d.Kind {
	case store.DirectiveProviderDisable:
		what := s.providers.Label(d.Target) + " disabled" + clock
		if d.Params.Scope == store.DirectiveScopeAccount {
			what = "Account " + d.Target + " disabled" + clock
		}
		if d.Params.Fallback != "" {
			what += " → fallback " + s.providers.Label(d.Params.Fallback)
		}
		return what
	case store.DirectiveMachinePause:
		return "Pause " + d.Target + clock
	case store.DirectiveMachineDrain:
		return "Drain " + d.Target + clock
	case store.DirectiveMachineThrottle:
		n := "?"
		if d.Params.MaxConcurrency != nil {
			n = fmt.Sprintf("%d", *d.Params.MaxConcurrency)
		}
		return "Throttle " + d.Target + " to " + n + clock
	case store.DirectiveAutopilotPause:
		return "Pause autopilot on " + d.Target + clock
	default:
		return d.Kind + " on " + d.Target + clock
	}
}

// ApprovePolicyProposal applies a pending confirm-mode change with the cause
// captured when the Orchestrator asked.
func (s *Service) ApprovePolicyProposal(ctx context.Context, id string) (store.Directive, error) {
	s.proposalMu.Lock()
	defer s.proposalMu.Unlock()
	p, err := s.policyProposal(ctx, id)
	if err != nil {
		return store.Directive{}, err
	}
	if p.Status != store.PolicyProposalPending {
		return store.Directive{}, errors.New("proposal is not pending")
	}
	causedBy := store.Cause{
		Actor: store.ActorUser, Source: store.SourceOrchestrator, ActorID: p.ActorID, Confidence: store.ConfidenceCertain,
	}
	d, err := s.Create(cause.With(ctx, causedBy), Input{
		Kind: p.Kind, Target: p.Target, Until: p.Until, Reason: p.Reason, Params: p.Params,
	})
	if err != nil {
		return store.Directive{}, err
	}
	by := actor(cause.From(ctx))
	ok, err := s.store.DecidePolicyProposal(ctx, p.ID, store.PolicyProposalApproved, by, d.ID, s.Clock())
	if err != nil {
		return d, err
	}
	if ok {
		if cur, gErr := s.store.GetPolicyProposal(ctx, p.ID); gErr == nil {
			s.updates.Broadcast(protocol.FleetKindPolicyProposal, cur)
		}
	}
	return d, nil
}

// DenyPolicyProposal drops a pending confirm-mode change.
func (s *Service) DenyPolicyProposal(ctx context.Context, id string) (store.PolicyProposal, error) {
	s.proposalMu.Lock()
	defer s.proposalMu.Unlock()
	p, err := s.policyProposal(ctx, id)
	if err != nil {
		return store.PolicyProposal{}, err
	}
	if p.Status != store.PolicyProposalPending {
		return store.PolicyProposal{}, errors.New("proposal is not pending")
	}
	by := actor(cause.From(ctx))
	ok, err := s.store.DecidePolicyProposal(ctx, p.ID, store.PolicyProposalDenied, by, "", s.Clock())
	if err != nil {
		return store.PolicyProposal{}, err
	}
	if !ok {
		return store.PolicyProposal{}, errors.New("proposal is not pending")
	}
	cur, err := s.store.GetPolicyProposal(ctx, p.ID)
	if err != nil {
		return store.PolicyProposal{}, err
	}
	s.updates.Broadcast(protocol.FleetKindPolicyProposal, cur)
	return cur, nil
}

// policyProposal is the proposal ref (an id or sid) names.
func (s *Service) policyProposal(ctx context.Context, ref string) (store.PolicyProposal, error) {
	id := ids.Resolve(ctx, s.store, ids.Policy, strings.TrimSpace(ref))
	return s.store.GetPolicyProposal(ctx, id)
}
