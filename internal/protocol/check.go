package protocol

import "time"

// Checks (docs/design/factory.md, "Checks and incidents"). A deploy target's syred runs
// the checks of every service it deployed (internal/worker/check): the HTTP health probe
// of its deploy file, its systemd unit's state, and the deploy file's log matchers over
// the unit's journal. It sends a check's state only when it changes (debounced), as
// check.state; the hub's incident domain (internal/incident) turns failing checks into
// incidents, deduplicated by fingerprint.
const (
	// MsgCheckState (worker → hub, spooled): a check of a deployed service changed state
	// (CheckReport).
	MsgCheckState = "check.state"
)

// CheckKind is what a check looks at.
type CheckKind string

const (
	// CheckHealth: the service's HTTP health probe (health.http of its deploy file).
	CheckHealth CheckKind = "health"
	// CheckUnit: the service's systemd user unit is active.
	CheckUnit CheckKind = "unit"
	// CheckLog: a line of the service's journal matched one of its log matchers. Each
	// normalized matching line (its signature) is a check of its own.
	CheckLog CheckKind = "log"
	// CheckAlert: an alert an external alerting system (Alertmanager, Datadog, Grafana)
	// fires for the service. No machine sends it: the hub's alert sources poll for it
	// (internal/alert) and report it to the incident domain; its signature is the
	// alert's labels.
	CheckAlert CheckKind = "alert"
)

// CheckKinds lists every check kind.
var CheckKinds = []CheckKind{CheckHealth, CheckUnit, CheckLog, CheckAlert}

// Valid reports whether k is a check kind.
func (k CheckKind) Valid() bool {
	switch k {
	case CheckHealth, CheckUnit, CheckLog, CheckAlert:
		return true
	}
	return false
}

// CheckState is a check's state. On the wire it is the plain lower-case string.
type CheckState string

const (
	CheckOK      CheckState = "ok"
	CheckFailing CheckState = "failing"
)

// Valid reports whether s is a check state.
func (s CheckState) Valid() bool {
	switch s {
	case CheckOK, CheckFailing:
		return true
	}
	return false
}

// CheckTailLines is how many journal lines a failing check's log tail holds.
const CheckTailLines = 30

// CheckTailMax caps a check.state's log tail and detail (their last bytes, redacted).
const CheckTailMax = 4 << 10

// CheckReport is the payload of check.state: one check of one deployed service changed
// state on this machine.
type CheckReport struct {
	// Project and Environment name where the service runs, as deploy.apply named them.
	Project     string `json:"project"`
	Environment string `json:"environment"`
	Service     string `json:"service"`
	// ReleaseID and ReleaseSID are the release the environment runs here.
	ReleaseID  string     `json:"release_id"`
	ReleaseSID string     `json:"release_sid"`
	Kind       CheckKind  `json:"kind"`
	State      CheckState `json:"state"`
	// Signature is a log check's normalized matching line (internal/incident/signature);
	// "" for health and unit checks.
	Signature string `json:"signature,omitempty"`
	// Detail says what failed: the probe's answer, the unit's state, the matching line
	// (redacted).
	Detail string `json:"detail,omitempty"`
	// LogTail is the unit's last CheckTailLines journal lines when the check fails,
	// redacted (at most CheckTailMax bytes).
	LogTail string `json:"log_tail,omitempty"`
	// IntervalMS is how often the check runs: the hub resolves an incident once its check
	// stayed ok for a number of these.
	IntervalMS int64 `json:"interval_ms"`
	// Flapping: the check changed state too often; it is held failing until it stays ok
	// for a while.
	Flapping   bool      `json:"flapping,omitzero"`
	ObservedAt time.Time `json:"observed_at"`
}
