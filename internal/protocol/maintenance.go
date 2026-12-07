package protocol

import "time"

// Scheduled maintenance (docs/design/maintenance.md). The hub keeps a table of
// maintenance schedules, each a deterministic check of one kind with warn and fail
// thresholds, and runs each on its interval from hub timers: no model watches a clock.
// A check that measures a machine (its disk, its pending security updates, whether a
// runbook it ran still holds) is sent to that machine's syred (maintenance.check), which
// measures and answers (maintenance.result, spooled, so a measurement taken while the
// hub sleeps arrives when it wakes). The hub judges every measurement against the
// schedule's thresholds itself: syred only measures.
const (
	// MsgMaintenanceCheck (hub → worker): measure one thing on this machine
	// (MaintenanceCheck).
	MsgMaintenanceCheck = "maintenance.check"
	// MsgMaintenanceResult (worker → hub, spooled): what the machine measured
	// (MaintenanceResult).
	MsgMaintenanceResult = "maintenance.result"
)

// MaintenanceKind is what a maintenance check measures.
type MaintenanceKind string

const (
	// MaintenanceDisk: a filesystem's used space and free space (on a machine, or the
	// hub's own data directory).
	MaintenanceDisk MaintenanceKind = "disk"
	// MaintenanceTLS: the days left on the certificate a TLS server presents, probed from
	// the hub or a machine.
	MaintenanceTLS MaintenanceKind = "tls"
	// MaintenanceBackup: the age of the newest copy of the hub's data: a `syre backup`
	// archive in a directory on the hub, or how long a hosted repo's mirror has lagged.
	MaintenanceBackup MaintenanceKind = "backup"
	// MaintenanceUpdates: the security updates a Linux machine's package manager has
	// pending (Debian and Ubuntu, Fedora and RHEL).
	MaintenanceUpdates MaintenanceKind = "updates"
	// MaintenanceDrift: whether every step of the runbook last applied to an environment
	// is still satisfied on a machine (its checks run again; nothing is applied).
	MaintenanceDrift MaintenanceKind = "drift"
)

// MaintenanceKinds lists every kind.
var MaintenanceKinds = []MaintenanceKind{MaintenanceDisk, MaintenanceTLS, MaintenanceBackup, MaintenanceUpdates, MaintenanceDrift}

// Valid reports whether k is a maintenance kind.
func (k MaintenanceKind) Valid() bool {
	switch k {
	case MaintenanceDisk, MaintenanceTLS, MaintenanceBackup, MaintenanceUpdates, MaintenanceDrift:
		return true
	}
	return false
}

// MaintenanceCheck is the payload of maintenance.check: what to measure. Exactly the
// field of Kind is set (updates needs none).
type MaintenanceCheck struct {
	RunID string          `json:"run_id"`
	Kind  MaintenanceKind `json:"kind"`
	Disk  *DiskProbe      `json:"disk,omitempty"`
	TLS   *TLSProbe       `json:"tls,omitempty"`
	Drift *DriftProbe     `json:"drift,omitempty"`
}

// DiskProbe names the filesystem to measure: the one holding Path ("" the machine's
// root: / on Linux and macOS, the system drive on Windows).
type DiskProbe struct {
	Path string `json:"path,omitempty"`
}

// TLSProbe names the TLS server to probe: an https URL or host:port (port 443 when
// omitted). ServerName is the name sent in the handshake ("" the address's host).
type TLSProbe struct {
	Address    string `json:"address"`
	ServerName string `json:"server_name,omitempty"`
}

// DriftProbe is a runbook whose checks to run again: the revision last applied to an
// environment. Only the steps' checks run, privileged ones through sudo -n like an
// apply; no script is sent and nothing is applied.
type DriftProbe struct {
	Repo        string        `json:"repo"`
	SHA         string        `json:"sha"`
	Digest      string        `json:"digest"`
	Environment string        `json:"environment"`
	Steps       []RunbookStep `json:"steps"`
}

// MaintenanceResult is the payload of maintenance.result: the measurement, or why there
// is none (Error).
type MaintenanceResult struct {
	RunID      string             `json:"run_id"`
	Kind       MaintenanceKind    `json:"kind"`
	Measure    MaintenanceMeasure `json:"measure,omitzero"`
	Error      string             `json:"error,omitempty"`
	ObservedAt time.Time          `json:"observed_at"`
}

// MaintenanceMeasure is what a check measured: exactly the field of its kind is set.
type MaintenanceMeasure struct {
	Disk    *DiskMeasure    `json:"disk,omitempty"`
	TLS     *TLSMeasure     `json:"tls,omitempty"`
	Backup  *BackupMeasure  `json:"backup,omitempty"`
	Updates *UpdatesMeasure `json:"updates,omitempty"`
	Drift   *DriftMeasure   `json:"drift,omitempty"`
}

// DiskMeasure is a filesystem's size and the space left on it for unprivileged users.
type DiskMeasure struct {
	Path       string `json:"path"`
	TotalBytes uint64 `json:"total_bytes"`
	FreeBytes  uint64 `json:"free_bytes"`
}

// UsedPercent is the share of the filesystem not available to unprivileged users.
func (d DiskMeasure) UsedPercent() float64 {
	if d.TotalBytes == 0 {
		return 0
	}
	free := min(d.FreeBytes, d.TotalBytes)
	return float64(d.TotalBytes-free) * 100 / float64(d.TotalBytes)
}

// FreeGiB is the free space in GiB.
func (d DiskMeasure) FreeGiB() float64 { return float64(d.FreeBytes) / (1 << 30) }

// TLSMeasure is the certificate chain a TLS server presented. NotAfter is the earliest
// expiry in the chain (an intermediate that expires first breaks it as surely as the
// leaf). Trust is not judged: clients report that.
type TLSMeasure struct {
	Address  string    `json:"address"`
	Subject  string    `json:"subject"`
	Issuer   string    `json:"issuer"`
	NotAfter time.Time `json:"not_after"`
}

// BackupMeasure is the newest copy of the hub's data. For archives (Dir): the newest
// `syre backup` archive there, its time and how many there are. For a mirror (Repo): the
// machine that keeps it, whether it holds what the hub has, when it last confirmed a
// sync, and since when it lags (BehindSince, nil when in sync).
type BackupMeasure struct {
	Dir         string     `json:"dir,omitempty"`
	Newest      string     `json:"newest,omitempty"`
	Archives    int        `json:"archives,omitzero"`
	Repo        string     `json:"repo,omitempty"`
	Machine     string     `json:"machine,omitempty"`
	InSync      bool       `json:"in_sync,omitzero"`
	MirrorError string     `json:"mirror_error,omitempty"`
	BehindSince *time.Time `json:"behind_since,omitzero"`
	// At is when the newest archive was written, or when the mirror last synced.
	At time.Time `json:"at,omitzero"`
}

// UpdatesMeasure is what a machine's package manager has pending: security updates and
// all updates (Total, when the source says), and what was read (Source: apt-check,
// apt-get, dnf).
type UpdatesMeasure struct {
	Security int    `json:"security"`
	Total    int    `json:"total"`
	Source   string `json:"source"`
}

// DriftMeasure is a runbook's checks run again on a machine: each step satisfied, failed
// (no longer satisfied, or its check could not run) or skipped (not for this host).
type DriftMeasure struct {
	Repo        string              `json:"repo"`
	SHA         string              `json:"sha"`
	Digest      string              `json:"digest"`
	Environment string              `json:"environment"`
	Steps       []RunbookStepReport `json:"steps"`
}

// Unsatisfied counts the steps that failed their check.
func (d DriftMeasure) Unsatisfied() int {
	n := 0
	for _, s := range d.Steps {
		if s.Outcome == RunbookStepFailed {
			n++
		}
	}
	return n
}
