package maintenance

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/maintenance/probe"
	"github.com/BryanSant/syre/internal/protocol"
)

// Params are a schedule's kind's parameters and thresholds. Exactly the field of its kind
// is set; a threshold left zero takes its kind's default when the schedule is saved, so
// a stored schedule says every threshold it judges by.
type Params struct {
	Disk    *DiskParams    `json:"disk,omitempty"`
	TLS     *TLSParams     `json:"tls,omitempty"`
	Backup  *BackupParams  `json:"backup,omitempty"`
	Updates *UpdatesParams `json:"updates,omitempty"`
	Drift   *DriftParams   `json:"drift,omitempty"`
}

// DiskParams: the filesystem holding Path ("" the machine's root, or the hub's data
// directory on the hub) warns when WarnPercent of it is used or less than WarnFreeGiB is
// free, and fails likewise. The free-space thresholds are off at 0.
type DiskParams struct {
	Path        string  `json:"path,omitempty"`
	WarnPercent float64 `json:"warn_percent"`
	FailPercent float64 `json:"fail_percent"`
	WarnFreeGiB float64 `json:"warn_free_gib,omitzero"`
	FailFreeGiB float64 `json:"fail_free_gib,omitzero"`
}

// TLSParams: the certificate of the TLS server at Address (an https URL or host:port)
// warns with fewer than WarnDays left and fails with fewer than FailDays. An expired
// certificate always fails.
type TLSParams struct {
	Address    string `json:"address"`
	ServerName string `json:"server_name,omitempty"`
	WarnDays   int    `json:"warn_days"`
	FailDays   int    `json:"fail_days"`
}

// BackupParams: the newest `syre backup` archive in Dir (a directory on the hub), or how
// long the mirror of Repo (a hosted repo of the project) has lagged, warns at WarnHours
// old and fails at FailHours. Exactly one of Dir and Repo is set. A directory without an
// archive fails.
type BackupParams struct {
	Dir       string `json:"dir,omitempty"`
	Repo      string `json:"repo,omitempty"`
	WarnHours int    `json:"warn_hours"`
	FailHours int    `json:"fail_hours"`
}

// UpdatesParams: the machine's pending security updates warn at WarnCount and fail at
// FailCount.
type UpdatesParams struct {
	WarnCount int `json:"warn_count"`
	FailCount int `json:"fail_count"`
}

// DriftParams: the runbook of Repo last applied with success in Environment (both the
// project's, by name or id) is checked again on the machine; any step whose check no
// longer passes fails.
type DriftParams struct {
	Repo        string `json:"repo"`
	Environment string `json:"environment"`
}

// Defaults of the thresholds and intervals.
const (
	DefaultDiskWarnPercent = 85
	DefaultDiskFailPercent = 95
	DefaultTLSWarnDays     = 21
	DefaultTLSFailDays     = 7
	DefaultBackupWarnHours = 26
	DefaultBackupFailHours = 50
	DefaultUpdatesWarn     = 1
	DefaultUpdatesFail     = 20
)

// DefaultInterval is how often a kind runs when its schedule names no interval.
func DefaultInterval(k protocol.MaintenanceKind) time.Duration {
	switch k {
	case protocol.MaintenanceDisk, protocol.MaintenanceBackup:
		return time.Hour
	case protocol.MaintenanceTLS, protocol.MaintenanceUpdates:
		return 12 * time.Hour
	case protocol.MaintenanceDrift:
		return 6 * time.Hour
	}
	return time.Hour
}

// Interval bounds.
const (
	MinInterval = time.Minute
	MaxInterval = 30 * 24 * time.Hour
)

// ParseInterval reads an interval: a Go duration ("90m", "6h") or whole days ("7d").
func ParseInterval(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	var d time.Duration
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("%w: interval %q: whole days (\"7d\") or a duration (\"6h\", \"90m\")", ErrInvalid, s)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("%w: interval %q: whole days (\"7d\") or a duration (\"6h\", \"90m\")", ErrInvalid, s)
		}
	}
	if d < MinInterval || d > MaxInterval {
		return 0, fmt.Errorf("%w: interval %s: between %s and 30d", ErrInvalid, FormatInterval(d), MinInterval)
	}
	return d, nil
}

// FormatInterval writes an interval as ParseInterval reads it, shortest first: "7d",
// "6h", "90m", "1h30m".
func FormatInterval(d time.Duration) string {
	if d > 0 && d%(24*time.Hour) == 0 {
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	}
	if d <= 0 || d%time.Minute != 0 {
		return d.String()
	}
	h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
	switch {
	case h == 0:
		return strconv.Itoa(m) + "m"
	case m == 0:
		return strconv.Itoa(h) + "h"
	}
	return strconv.Itoa(h) + "h" + strconv.Itoa(m) + "m"
}

// runsOn says where a kind may run.
func runsOn(k protocol.MaintenanceKind) (hub, machine bool) {
	switch k {
	case protocol.MaintenanceDisk, protocol.MaintenanceTLS:
		return true, true
	case protocol.MaintenanceBackup:
		return true, false
	case protocol.MaintenanceUpdates, protocol.MaintenanceDrift:
		return false, true
	}
	return false, false
}

// only reports whether exactly the field of k is set (or none).
func (p Params) only(k protocol.MaintenanceKind) bool {
	set := map[protocol.MaintenanceKind]bool{
		protocol.MaintenanceDisk: p.Disk != nil, protocol.MaintenanceTLS: p.TLS != nil, protocol.MaintenanceBackup: p.Backup != nil,
		protocol.MaintenanceUpdates: p.Updates != nil, protocol.MaintenanceDrift: p.Drift != nil,
	}
	for kind, ok := range set {
		if ok && kind != k {
			return false
		}
	}
	return true
}

// normalize checks p for kind k and fills its default thresholds: the stored form. It
// returns the subject, the key of what the schedule checks.
func (p Params) normalize(k protocol.MaintenanceKind) (Params, string, error) {
	if !p.only(k) {
		return p, "", fmt.Errorf("%w: a %s check takes only %q parameters", ErrInvalid, k, k)
	}
	bad := func(format string, a ...any) (Params, string, error) {
		return p, "", fmt.Errorf("%w: %s: %s", ErrInvalid, k, fmt.Sprintf(format, a...))
	}
	switch k {
	case protocol.MaintenanceDisk:
		d := DiskParams{}
		if p.Disk != nil {
			d = *p.Disk
		}
		d.Path = strings.TrimSpace(d.Path)
		d.WarnPercent = orDefault(d.WarnPercent, DefaultDiskWarnPercent)
		d.FailPercent = orDefault(d.FailPercent, DefaultDiskFailPercent)
		switch {
		case d.WarnPercent < 0 || d.WarnPercent > 100 || d.FailPercent < 0 || d.FailPercent > 100:
			return bad("percentages are between 0 and 100")
		case d.WarnPercent > d.FailPercent:
			return bad("warn_percent %g is above fail_percent %g", d.WarnPercent, d.FailPercent)
		case d.WarnFreeGiB < 0 || d.FailFreeGiB < 0:
			return bad("free space thresholds are not negative")
		case d.WarnFreeGiB > 0 && d.FailFreeGiB > d.WarnFreeGiB:
			return bad("fail_free_gib %g is above warn_free_gib %g", d.FailFreeGiB, d.WarnFreeGiB)
		case d.Path != "" && !strings.HasPrefix(d.Path, "/") && !isWindowsAbs(d.Path):
			// The machine's OS decides what its paths look like, not the hub's.
			return bad("path %q is not absolute", d.Path)
		}
		return Params{Disk: &d}, d.Path, nil
	case protocol.MaintenanceTLS:
		if p.TLS == nil {
			return bad("an address (an https URL or host:port) is required")
		}
		t := *p.TLS
		t.Address, t.ServerName = strings.TrimSpace(t.Address), strings.TrimSpace(t.ServerName)
		_, dial, err := probe.TLSAddress(t.Address)
		if err != nil {
			return bad("%v", err)
		}
		t.WarnDays = orDefault(t.WarnDays, DefaultTLSWarnDays)
		t.FailDays = orDefault(t.FailDays, DefaultTLSFailDays)
		if t.WarnDays < 0 || t.FailDays < 0 || t.FailDays > t.WarnDays {
			return bad("fail_days %d must be at most warn_days %d", t.FailDays, t.WarnDays)
		}
		subject := strings.ToLower(dial)
		if t.ServerName != "" {
			subject += " " + strings.ToLower(t.ServerName)
		}
		return Params{TLS: &t}, subject, nil
	case protocol.MaintenanceBackup:
		if p.Backup == nil {
			return bad("a dir (where `syre backup` writes) or a repo (a hosted repo with a mirror) is required")
		}
		b := *p.Backup
		b.Dir, b.Repo = strings.TrimSpace(b.Dir), strings.TrimSpace(b.Repo)
		b.WarnHours = orDefault(b.WarnHours, DefaultBackupWarnHours)
		b.FailHours = orDefault(b.FailHours, DefaultBackupFailHours)
		switch {
		case (b.Dir == "") == (b.Repo == ""):
			return bad("exactly one of dir and repo")
		case b.Dir != "" && !probe.CleanDir(b.Dir):
			return bad("dir %q is not an absolute path", b.Dir)
		case b.WarnHours < 0 || b.FailHours < 0 || b.WarnHours > b.FailHours:
			return bad("warn_hours %d must be at most fail_hours %d", b.WarnHours, b.FailHours)
		}
		if b.Dir != "" {
			b.Dir = filepath.Clean(b.Dir)
			return Params{Backup: &b}, "dir:" + b.Dir, nil
		}
		return Params{Backup: &b}, "repo:" + strings.ToLower(b.Repo), nil
	case protocol.MaintenanceUpdates:
		u := UpdatesParams{}
		if p.Updates != nil {
			u = *p.Updates
		}
		u.WarnCount = orDefault(u.WarnCount, DefaultUpdatesWarn)
		u.FailCount = orDefault(u.FailCount, DefaultUpdatesFail)
		if u.WarnCount < 0 || u.FailCount < 0 || u.WarnCount > u.FailCount {
			return bad("warn_count %d must be at most fail_count %d", u.WarnCount, u.FailCount)
		}
		return Params{Updates: &u}, "", nil
	case protocol.MaintenanceDrift:
		if p.Drift == nil {
			return bad("a repo and an environment are required")
		}
		d := *p.Drift
		d.Repo, d.Environment = strings.TrimSpace(d.Repo), strings.TrimSpace(d.Environment)
		if d.Repo == "" || d.Environment == "" {
			return bad("a repo and an environment are required")
		}
		return Params{Drift: &d}, strings.ToLower(d.Environment + "/" + d.Repo), nil
	}
	return p, "", fmt.Errorf("%w: unknown kind %q", ErrInvalid, k)
}

func orDefault[T int | float64](v, def T) T {
	if v == 0 {
		return def
	}
	return v
}

// isWindowsAbs reports whether p is an absolute Windows path ("C:\…"), which a disk
// check of a Windows machine names whatever the hub's OS.
func isWindowsAbs(p string) bool {
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		(p[0] >= 'a' && p[0] <= 'z' || p[0] >= 'A' && p[0] <= 'Z')
}

// judge compares a measurement with s's thresholds at now. errMsg is why nothing was
// measured ("" when something was).
func judge(s Schedule, m protocol.MaintenanceMeasure, errMsg string, now time.Time) (Verdict, string) {
	if errMsg != "" {
		return VerdictError, clipFront(oneLine(errMsg), 300)
	}
	missing := func() (Verdict, string) {
		return VerdictError, "the " + string(s.Kind) + " check reported no measurement"
	}
	level := func(fail, warn bool) Verdict {
		switch {
		case fail:
			return VerdictFail
		case warn:
			return VerdictWarn
		}
		return VerdictOK
	}
	switch s.Kind {
	case protocol.MaintenanceDisk:
		d, p := m.Disk, s.Disk
		if d == nil || p == nil {
			return missing()
		}
		used, free := d.UsedPercent(), d.FreeGiB()
		v := level(used >= p.FailPercent || (p.FailFreeGiB > 0 && free < p.FailFreeGiB),
			used >= p.WarnPercent || (p.WarnFreeGiB > 0 && free < p.WarnFreeGiB))
		sum := fmt.Sprintf("%s %.1f%% used, %.1f GiB free; warn at %g%%, fail at %g%%", d.Path, used, free, p.WarnPercent, p.FailPercent)
		if p.WarnFreeGiB > 0 || p.FailFreeGiB > 0 {
			sum += fmt.Sprintf(" or under %g / %g GiB free", p.WarnFreeGiB, p.FailFreeGiB)
		}
		return v, sum
	case protocol.MaintenanceTLS:
		t, p := m.TLS, s.TLS
		if t == nil || p == nil {
			return missing()
		}
		left := t.NotAfter.Sub(now)
		days := int(math.Floor(left.Hours() / 24))
		when := t.NotAfter.UTC().Format("2006-01-02")
		if left <= 0 {
			return VerdictFail, fmt.Sprintf("%s's certificate (%s) expired %s, %d days ago", t.Address, t.Subject, when, -days)
		}
		v := level(days < p.FailDays, days < p.WarnDays)
		return v, fmt.Sprintf("%s's certificate (%s, by %s) expires %s, in %d days; warn under %d, fail under %d", t.Address, t.Subject,
			t.Issuer, when, days, p.WarnDays, p.FailDays)
	case protocol.MaintenanceBackup:
		b, p := m.Backup, s.Backup
		if b == nil || p == nil {
			return missing()
		}
		thresholds := fmt.Sprintf("; warn at %dh, fail at %dh", p.WarnHours, p.FailHours)
		if p.Repo != "" {
			if b.InSync {
				return VerdictOK, fmt.Sprintf("the mirror of %s on %s is in sync (last synced %s)", b.Repo, b.Machine, b.At.UTC().Format("2006-01-02 15:04 UTC"))
			}
			since := now
			if b.BehindSince != nil {
				since = *b.BehindSince
			}
			lag := now.Sub(since)
			sum := fmt.Sprintf("the mirror of %s on %s has lagged for %s", b.Repo, b.Machine, roundHours(lag))
			if b.MirrorError != "" {
				sum += " (" + clipFront(oneLine(b.MirrorError), 120) + ")"
			}
			return level(lag >= hours(p.FailHours), lag >= hours(p.WarnHours)), sum + thresholds
		}
		if b.Archives == 0 {
			return VerdictFail, "no syre backup archive in " + b.Dir
		}
		age := now.Sub(b.At)
		return level(age >= hours(p.FailHours), age >= hours(p.WarnHours)),
			fmt.Sprintf("the newest archive in %s, %s, is %s old (%d archives)", b.Dir, b.Newest, roundHours(age), b.Archives) + thresholds
	case protocol.MaintenanceUpdates:
		u, p := m.Updates, s.Updates
		if u == nil || p == nil {
			return missing()
		}
		sum := fmt.Sprintf("%d security updates pending", u.Security)
		if u.Total > 0 {
			sum += fmt.Sprintf(" (%d in all)", u.Total)
		}
		sum += fmt.Sprintf(", by %s; warn at %d, fail at %d", u.Source, p.WarnCount, p.FailCount)
		return level(u.Security >= p.FailCount, u.Security >= p.WarnCount), sum
	case protocol.MaintenanceDrift:
		d := m.Drift
		if d == nil {
			return missing()
		}
		var off []string
		checked := 0
		for _, st := range d.Steps {
			switch st.Outcome {
			case protocol.RunbookStepFailed, protocol.RunbookStepPlanned:
				off = append(off, st.Name)
				checked++
			case protocol.RunbookStepSatisfied, protocol.RunbookStepApplied:
				checked++
			case protocol.RunbookStepSkipped, protocol.RunbookStepPending, protocol.RunbookStepRunning:
			}
		}
		of := fmt.Sprintf("the runbook of %s at %s last applied to %s", d.Repo, shortSHA(d.SHA), d.Environment)
		if len(off) == 0 {
			return VerdictOK, fmt.Sprintf("all %d steps of %s still hold", checked, of)
		}
		return VerdictFail, fmt.Sprintf("%d of %d steps of %s no longer hold: %s", len(off), checked, of, strings.Join(off, ", "))
	}
	return VerdictError, "unknown kind " + string(s.Kind)
}

func hours(n int) time.Duration { return time.Duration(n) * time.Hour }

// roundHours writes a duration in hours ("30h", "45m" under an hour).
func roundHours(d time.Duration) string {
	if d < time.Hour {
		return d.Round(time.Minute).String()
	}
	return strconv.Itoa(int(d.Hours())) + "h"
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// oneLine is s's first line.
func oneLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// clipFront cuts s to its first n bytes (at a character start), marking the cut.
func clipFront(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}
