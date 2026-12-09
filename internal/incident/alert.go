package incident

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// Alerts (docs/design/alerts.md). The alert domain polls external alerting systems and
// reports each alert that starts or stops firing for a project's service here, as a
// check of kind alert whose signature is the alert's labels. From then on it is an
// incident like any other: the same fingerprint (project, environment, service, kind,
// signature), dedupe, watch-window rollback, bug issue and loop guard, and it resolves by
// the same rule (ok for resolve_after of its intervals, the source's poll interval).

// AlertReporter prefixes the id an alert source reports as, where a check has its
// machine ("alert:<source sid>").
const AlertReporter = "alert:"

// AlertReport is an alert that started (failing) or stopped (ok) firing, as an alert
// source maps it.
type AlertReport struct {
	// ProjectID, EnvironmentID and Service are where the source's matchers put it.
	ProjectID     string
	EnvironmentID string
	Service       string
	// Source is the alert source's sid.
	Source string
	// Labels are the alert's labels (or tags): its identity.
	Labels map[string]string
	State  protocol.CheckState
	// Detail says what fires: its name, summary, value, link (secrets never: what the
	// alerting system shows).
	Detail     string
	IntervalMS int64
	ObservedAt time.Time
}

// maxAlertSignature bounds an alert's signature (its labels).
const maxAlertSignature = 500

// AlertSignature is an alert's signature: its labels sorted by name, `name="value"`
// joined by spaces, alertname first; at most maxAlertSignature bytes.
func AlertSignature(labels map[string]string) string {
	keys := slices.Sorted(maps.Keys(labels))
	if i := slices.Index(keys, "alertname"); i > 0 {
		keys = append([]string{"alertname"}, slices.Delete(keys, i, i+1)...)
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", k, labels[k]))
	}
	return textutil.EllipsizeBytes(strings.Join(parts, " "), maxAlertSignature)
}

// AlertName is the alertname of an alert's signature (else the signature's start).
func AlertName(sig string) string {
	if v, ok := strings.CutPrefix(sig, `alertname="`); ok {
		if name, _, ok := strings.Cut(v, `"`); ok {
			return name
		}
	}
	return sig
}

// ReportAlert records an alert as the incident domain records a check (Report): a
// failing one opens, repeats or reopens its incident (rolling back a deploy in its
// watch window and filing its issue), an ok one counts toward resolving it. The release
// is the one the environment runs now (what the loop guard compares with a fix).
func (s *Service) ReportAlert(ctx context.Context, a AlertReport) (Incident, error) {
	if a.ProjectID == "" || a.EnvironmentID == "" || strings.TrimSpace(a.Service) == "" || a.Source == "" || len(a.Labels) == 0 {
		return Incident{}, fmt.Errorf("%w: an alert needs a project, an environment, a service, its source and labels", ErrInvalid)
	}
	rep := protocol.CheckReport{Project: a.ProjectID, Environment: a.EnvironmentID, Service: strings.TrimSpace(a.Service),
		Kind: protocol.CheckAlert, State: a.State, Signature: AlertSignature(a.Labels), Detail: a.Detail, IntervalMS: a.IntervalMS,
		ObservedAt: a.ObservedAt}
	if ds, err := s.deploys.Deploys(ctx, deploy.DeployFilter{EnvironmentID: a.EnvironmentID, Limit: 20}); err == nil {
		for _, d := range ds {
			if d.State == protocol.DeploySucceeded {
				rep.ReleaseID = d.ReleaseID
				if rel, err := s.deploys.Release(ctx, d.ReleaseID); err == nil {
					rep.ReleaseSID = rel.SID
				}
				break
			}
		}
	}
	return s.report(ctx, AlertReporter+a.Source, rep)
}
