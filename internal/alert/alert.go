// Package alert is the alert domain (docs/design/alerts.md; docs/design/modules.md): it
// polls the alerting systems a team already runs (Prometheus Alertmanager, Datadog,
// Grafana) and feeds the alerts that fire for a project's services into the incident
// domain's path, so an alert is an incident like a failing check: one fingerprint, one
// bug issue, the watch window's rollback, the loop guard.
//
//   - Polling only (plan decision 6): the hub adds no public endpoint for webhooks. Each
//     configured source is asked every interval for what fires now.
//   - A source is configured per project (and optionally one environment) with its URL,
//     its credentials (sealed with the hub's secret key, never shown or logged) and
//     routes: label matchers that map an alert to an environment and a service.
//   - Only changes reach the incident domain: an alert that starts firing is reported
//     failing once, one that stops firing ok once (the domain keeps what fires per
//     source, so a restart reports nothing twice). An unreachable or rate-limited source
//     changes nothing and is asked again later, backing off.
//
// The package knows nothing of the hub's links, store or controller: it reaches the
// incident domain through Incidents and the hub's projects and environments through
// Projects.
package alert

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/textutil"
)

// Errors of the Service. Wrapped errors say what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid alert source request")
)

// SourceKind is the alerting system a source polls.
type SourceKind string

const (
	// KindAlertmanager: Prometheus Alertmanager's API v2 (GET /api/v2/alerts), with
	// optional Basic or bearer credentials.
	KindAlertmanager SourceKind = "alertmanager"
	// KindDatadog: Datadog's monitors in Alert state (GET /api/v1/monitor), with an API
	// key and an application key.
	KindDatadog SourceKind = "datadog"
	// KindGrafana: Grafana's alerting (GET /api/prometheus/grafana/api/v1/alerts), with a
	// service account token.
	KindGrafana SourceKind = "grafana"
)

// SourceKinds lists every kind.
var SourceKinds = []SourceKind{KindAlertmanager, KindDatadog, KindGrafana}

// Valid reports whether k is a source kind.
func (k SourceKind) Valid() bool {
	switch k {
	case KindAlertmanager, KindDatadog, KindGrafana:
		return true
	}
	return false
}

// MatchOp is how a matcher compares a label: Prometheus's four.
type MatchOp string

const (
	MatchEqual    MatchOp = "="
	MatchNotEqual MatchOp = "!="
	MatchRegexp   MatchOp = "=~"
	MatchNotRegex MatchOp = "!~"
)

// Valid reports whether o is a match operator.
func (o MatchOp) Valid() bool {
	switch o {
	case MatchEqual, MatchNotEqual, MatchRegexp, MatchNotRegex:
		return true
	}
	return false
}

// Matcher tests one label of an alert (a missing label is ""). A regular expression is
// anchored, as Prometheus anchors it.
type Matcher struct {
	Label string  `json:"label"`
	Op    MatchOp `json:"op"`
	Value string  `json:"value"`

	re *regexp.Regexp
}

// compile checks m and readies its regular expression.
func (m *Matcher) compile() error {
	if strings.TrimSpace(m.Label) == "" {
		return errors.New("a matcher names a label")
	}
	if m.Op == "" {
		m.Op = MatchEqual
	}
	switch m.Op {
	case MatchEqual, MatchNotEqual:
	case MatchRegexp, MatchNotRegex:
		re, err := regexp.Compile("^(?:" + m.Value + ")$")
		if err != nil {
			return fmt.Errorf("matcher %s%s%q: %w", m.Label, m.Op, m.Value, err)
		}
		m.re = re
	default:
		return fmt.Errorf("matcher %s: unknown operator %q (=, !=, =~, !~)", m.Label, m.Op)
	}
	return nil
}

// Matches reports whether labels satisfy m.
func (m Matcher) Matches(labels map[string]string) bool {
	v := labels[m.Label]
	switch m.Op {
	case MatchEqual:
		return v == m.Value
	case MatchNotEqual:
		return v != m.Value
	case MatchRegexp, MatchNotRegex:
		re := m.re
		if re == nil {
			var err error
			if re, err = regexp.Compile("^(?:" + m.Value + ")$"); err != nil {
				return false // refused when the route was set: never stored
			}
		}
		return re.MatchString(v) == (m.Op == MatchRegexp)
	}
	return false
}

// DefaultServiceLabel is the label a route reads the service from when it names none.
const DefaultServiceLabel = "service"

// Route maps the alerts its matchers select to an environment and a service: the
// environment by name (or the source's own), the service by name or from a label.
type Route struct {
	// Match are the matchers, all of which must hold (none: every alert).
	Match []Matcher `json:"match,omitempty"`
	// Environment names one of the project's environments ("": the source's).
	Environment string `json:"environment,omitempty"`
	// Service is the service's name; ServiceLabel the label holding it when Service is
	// "" (default "service").
	Service      string `json:"service,omitempty"`
	ServiceLabel string `json:"service_label,omitempty"`
}

// DefaultRoutes are a source's routes when it names none: every alert, its service from
// its service label, in the source's environment.
var DefaultRoutes = []Route{{}}

// Alert is one alert that fires, as a source reads it.
type Alert struct {
	// Key identifies it in its source between polls (Alertmanager's fingerprint, a
	// Datadog monitor and group, a Grafana alert's labels).
	Key string
	// Labels are its labels (Datadog: its monitor's and group's tags, name:value); the
	// incident's signature.
	Labels map[string]string
	// Name, Summary and URL say what fires, for the incident's detail.
	Name    string
	Summary string
	URL     string
	// Since is when it started firing (zero: not said).
	Since time.Time
}

// Detail is what an incident shows of the alert: its name, summary and link.
func (a Alert) Detail(source string) string {
	d := strings.TrimSpace(a.Name + " firing (" + source + ")")
	if a.Summary != "" {
		d += ": " + strings.TrimSpace(a.Summary)
	}
	if a.URL != "" {
		d += " " + a.URL
	}
	return textutil.TruncateBytes(d, 1000)

}

// labelsKey is a stable key of a label set.
func labelsKey(labels map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		b.WriteString(k + "\x00" + labels[k] + "\x00")
	}
	return b.String()
}
