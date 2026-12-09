package directive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Create validates, stores and enforces a directive.
func (s *Service) Create(ctx context.Context, in Input) (store.Directive, error) {
	d, err := s.prepare(ctx, in)
	if err != nil {
		return store.Directive{}, err
	}
	causedBy := cause.From(ctx)
	d.Provenance = provenance(causedBy)
	d.Actor = actor(causedBy)
	d.CreatedAt = s.Clock()
	// Once stored, the directive's effects (events, pushes to daemons, suspends)
	// must not be lost to a client that disconnects.
	ctx = context.WithoutCancel(ctx)
	stored, err := s.store.CreateDirective(ctx, d)
	if err != nil {
		return store.Directive{}, err
	}
	s.record(ctx, stored, actionCreated, AuditCreate)
	s.afterChanged(ctx, stored, false)
	return stored, nil
}

// End ends an active directive and is idempotent when it has already ended.
func (s *Service) End(ctx context.Context, id string) (store.Directive, error) {
	causedBy := cause.From(ctx)
	d, changed, err := s.close(ctx, id, actor(causedBy), actionEnded, AuditEnd)
	if err != nil || !changed {
		return d, err
	}
	return d, nil
}

// close stamps ended_at. changed is false when the row was already ended; the caller
// then skips effects. id may be unknown (ErrNotFound).
func (s *Service) close(ctx context.Context, id, endedBy, action, auditAction string) (store.Directive, bool, error) {
	cur, err := s.store.GetDirective(ctx, id)
	if err != nil {
		return store.Directive{}, false, err
	}
	if cur.EndedAt != nil {
		return cur, false, nil
	}
	now := s.Clock()
	ctx = context.WithoutCancel(ctx)
	ok, err := s.store.EndDirective(ctx, cur.ID, endedBy, now)
	if err != nil {
		return store.Directive{}, false, err
	}
	if !ok {
		cur, err = s.store.GetDirective(ctx, cur.ID)
		return cur, false, err
	}
	s.mu.Lock()
	delete(s.warned, cur.ID)
	s.mu.Unlock()
	cur, err = s.store.GetDirective(ctx, cur.ID)
	if err != nil {
		return store.Directive{}, false, err
	}
	s.record(ctx, cur, action, auditAction)
	s.afterChanged(ctx, cur, true)
	return cur, true, nil
}

// record puts d's change in the fleet timeline and the audit log and tells browsers.
func (s *Service) record(ctx context.Context, d store.Directive, action, auditAction string) {
	msg := s.summary(ctx, d, action)
	meta := audit.Meta(map[string]any{
		"directive_id":  d.ID,
		"directive_sid": d.SID,
		"kind":          d.Kind,
		"target":        d.Target,
		"provenance":    d.Provenance,
		"until":         formatUntil(d.Until),
		"reason":        d.Reason,
	})
	s.timeline.Record(ctx, store.FleetEvent{
		Kind:     store.EventKindDirective,
		Action:   action,
		WorkerID: workerID(d),
		Summary:  msg,
		MetaJSON: meta,
	})
	s.auditLog.Record(ctx, store.AuditEvent{
		Action:   auditAction,
		WorkerID: workerID(d),
		Message:  msg,
		MetaJSON: meta,
	})
	s.updates.Broadcast(protocol.FleetKindDirective, d)
}

// afterChanged enforces d after it began or ended: the loop re-arms, and the
// scheduler, autopilot view, credentials, daemon and sessions follow its kind.
func (s *Service) afterChanged(ctx context.Context, d store.Directive, ended bool) {
	s.kickLoop()
	switch d.Kind {
	case store.DirectiveAutopilotPause:
		s.hub.AutopilotChanged(ctx)
		s.hub.KickScheduler()
	case store.DirectiveProviderDisable:
		s.providers.Apply(ctx, d, ended)
		s.hub.KickScheduler()
	default:
		if strings.HasPrefix(d.Kind, "machine.") {
			s.PushMachine(ctx, d.Target)
			s.hub.KickScheduler()
			if d.Kind == store.DirectiveMachinePause && d.Params.SuspendRunning {
				if ended {
					s.resumeSessions(ctx, d.Target)
				} else {
					s.suspendMachine(ctx, d.Target)
				}
			}
		}
	}
}

// summary is the timeline and audit line of d's change verb.
func (s *Service) summary(ctx context.Context, d store.Directive, verb string) string {
	where := d.Target
	switch {
	case strings.HasPrefix(d.Kind, "machine."):
		where = s.links.Label(ctx, d.Target)
	case d.Kind == store.DirectiveAutopilotPause:
		if p, err := s.store.GetProject(ctx, d.Target); err == nil && p.Name != "" {
			where = p.Name
		}
	case d.Kind == store.DirectiveProviderDisable:
		if d.Params.Scope == store.DirectiveScopeAccount {
			where = "account " + d.Target
		} else {
			where = s.providers.Label(d.Target)
		}
	}
	msg := fmt.Sprintf("Directive %s (%s) %s on %s", d.SID, d.Kind, verb, where)
	if d.Until != nil {
		msg += " until " + d.Until.UTC().Format(time.RFC3339)
	}
	if d.Reason != "" {
		msg += ": " + d.Reason
	}
	return msg
}

// formatUntil is t in RFC 3339 UTC ("" for none).
func formatUntil(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// workerID is the machine d targets ("" for a directive on something else).
func workerID(d store.Directive) string {
	if strings.HasPrefix(d.Kind, "machine.") {
		return d.Target
	}
	return ""
}

// provenance is who a directive comes from, by the cause that created it.
func provenance(c store.Cause) string {
	switch c.Actor {
	case store.ActorUser:
		return store.ProvenanceUser
	case store.ActorOrchestrator:
		return store.ProvenanceOrchestrator
	default:
		return store.ProvenanceSystem
	}
}

// actor names who created, ended or decided something: the cause's actor id, else its
// phrasing.
func actor(c store.Cause) string {
	if c.ActorID != "" {
		return c.ActorID
	}
	return cause.DescribeActor(c)
}

// prepare validates in and resolves its target, until and params into a directive to
// store.
func (s *Service) prepare(ctx context.Context, in Input) (store.Directive, error) {
	kind := strings.TrimSpace(in.Kind)
	if !slices.Contains(store.DirectiveKinds, kind) {
		return store.Directive{}, fmt.Errorf("unknown directive kind %q", kind)
	}
	target, err := s.resolvePrepareTarget(ctx, kind, &in)
	if err != nil {
		return store.Directive{}, err
	}
	if in.Until != nil {
		until := in.Until.UTC()
		if !s.Clock().Before(until) {
			return store.Directive{}, errors.New("until must be in the future")
		}
		in.Until = &until
	}
	params, err := s.normalizeParams(kind, in.Params)
	if err != nil {
		return store.Directive{}, err
	}
	if kind == store.DirectiveProviderDisable && params.Fallback != "" && params.Scope == store.DirectiveScopeAgent && strings.EqualFold(params.Fallback, target) {
		return store.Directive{}, errors.New("fallback must be a different agent")
	}
	if kind == store.DirectiveMachineGuardrails && params.Guardrails == guardrailHermetic {
		if err := s.hermeticSupported(ctx, target); err != nil {
			return store.Directive{}, err
		}
	}
	return store.Directive{
		Kind:   kind,
		Target: target,
		Params: params,
		Until:  in.Until,
		Reason: textutil.TruncateRunes(strings.TrimSpace(in.Reason), reasonMax),
	}, nil
}

// resolvePrepareTarget resolves in's target for kind to an id: a machine, a project,
// or a provider (whose scope it settles in in.Params).
func (s *Service) resolvePrepareTarget(ctx context.Context, kind string, in *Input) (string, error) {
	target := strings.TrimSpace(in.Target)
	if target == "" {
		return "", errors.New("target is required")
	}
	switch {
	case strings.HasPrefix(kind, "machine."):
		target = s.machines.Resolve(ctx, target)
		if _, err := s.store.GetWorker(ctx, target); err != nil {
			return "", fmt.Errorf("machine %q not found", strings.TrimSpace(in.Target))
		}
		return target, nil
	case kind == store.DirectiveAutopilotPause:
		id := s.resolveProjectID(ctx, target)
		if id == "" {
			return "", fmt.Errorf("project %q not found", target)
		}
		return id, nil
	default:
		resolved, scope, err := s.providers.ResolveTarget(ctx, target, in.Params.Scope)
		if err != nil {
			return "", err
		}
		in.Params.Scope = scope
		return resolved, nil
	}
}

// normalizeParams keeps the params kind uses, checked and normalized.
func (s *Service) normalizeParams(kind string, p store.DirectiveParams) (store.DirectiveParams, error) {
	if p.CPUCeilingPct != nil {
		v := *p.CPUCeilingPct
		if v < 1 || v > 100 {
			return store.DirectiveParams{}, errors.New("cpu_ceiling_pct must be between 1 and 100")
		}
	}
	switch kind {
	case store.DirectiveMachineThrottle:
		if p.MaxConcurrency == nil || *p.MaxConcurrency < 0 {
			return store.DirectiveParams{}, errors.New("machine.throttle requires max_concurrency >= 0")
		}
		return p, nil
	case store.DirectiveMachinePause:
		return store.DirectiveParams{SuspendRunning: p.SuspendRunning}, nil
	case store.DirectiveMachineGuardrails:
		m := strings.ToLower(strings.TrimSpace(p.Guardrails))
		if guardrailStrictness(m) < 0 && m != guardrailHermetic {
			return store.DirectiveParams{}, errors.New("machine.guardrails requires guardrails: passthrough, adaptive, adaptive_strict or hermetic_container")
		}
		return store.DirectiveParams{Guardrails: m}, nil
	case store.DirectiveProviderDisable:
		return s.normalizeProviderParams(p)
	default:
		return store.DirectiveParams{}, nil
	}
}

// normalizeProviderParams keeps a provider.disable's fallback (canonical agent name)
// and scope (agent by default).
func (s *Service) normalizeProviderParams(p store.DirectiveParams) (store.DirectiveParams, error) {
	fb := strings.TrimSpace(p.Fallback)
	if canon, ok := s.providers.Canonical(fb); ok {
		fb = canon
	} else {
		fb = strings.ToLower(fb)
	}
	scope := p.Scope
	if scope == "" {
		scope = store.DirectiveScopeAgent
	}
	if scope != store.DirectiveScopeAgent && scope != store.DirectiveScopeAccount {
		return store.DirectiveParams{}, errors.New("scope must be agent or account")
	}
	return store.DirectiveParams{Fallback: fb, Scope: scope}, nil
}

// guardrailHermetic runs the machine's sessions in containers (SYR-4HJ5Q). It is not on
// the strictness scale: switching to or from it changes where work runs.
const guardrailHermetic = "hermetic_container"

// hermeticSupported refuses hermetic_container on a machine that can't run it, saying
// why: Linux only (on macOS the agents' logins live in the keychain), a container
// runtime installed, and an image to run (the machine's own; a project's comes per
// session, so a machine without one runs only projects that name theirs).
func (s *Service) hermeticSupported(ctx context.Context, workerID string) error {
	w, err := s.store.GetWorker(ctx, workerID)
	if err != nil {
		return err
	}
	switch osName := s.machines.OSName(w.OS); osName {
	case "linux":
	case "darwin":
		return fmt.Errorf("hermetic_container is not available on %s: it runs on Linux only, and on macOS the agents keep their logins in the keychain, which a container cannot read", w.Name)
	default:
		return fmt.Errorf("hermetic_container is not available on %s: it runs on Linux only (rootless Podman, else Docker), and this machine runs %s", w.Name, osName)
	}
	if f := s.machines.Facts(w.FactsJSON); f != nil && len(f.ContainerRuntimes) == 0 {
		return fmt.Errorf("hermetic_container is not available on %s: no container runtime was found there; install Podman (rootless) or Docker first", w.Name)
	}
	return nil
}

// guardrailStrictness orders guardrail modes (passthrough < adaptive <
// adaptive_strict); -1 for anything else (hermetic_container included).
func guardrailStrictness(m string) int {
	switch m {
	case "passthrough":
		return 0
	case "adaptive":
		return 1
	case "adaptive_strict":
		return 2
	}
	return -1
}

// resolveProjectID resolves a project id, sid or case-insensitive name.
func (s *Service) resolveProjectID(ctx context.Context, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if id := ids.Resolve(ctx, s.store, ids.Project, ref); id != "" {
		if _, err := s.store.GetProject(ctx, id); err == nil {
			return id
		}
	}
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return ""
	}
	for _, p := range projects {
		if strings.EqualFold(p.Name, ref) {
			return p.ID
		}
	}
	return ""
}

// ResolveTarget maps an id, sid or machine/project name to an id. An unknown ref is
// returned unchanged so a list filter simply matches nothing.
func (s *Service) ResolveTarget(ctx context.Context, ref string) string {
	if id := ids.Resolve(ctx, s.store, ids.Machine, ref); id != ref {
		return id
	}
	if id := ids.Resolve(ctx, s.store, ids.Project, ref); id != ref {
		return id
	}
	if id := s.machines.Resolve(ctx, ref); id != ref {
		return id
	}
	if id := s.resolveProjectID(ctx, ref); id != "" && id != ref {
		return id
	}
	return ref
}

// ParseUntil parses a directive's until (RFC 3339, with or without fractional seconds).
func ParseUntil(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}
