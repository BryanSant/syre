package maintenance

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

const gib = 1 << 30

// sched is a stored schedule of kind with p's thresholds (defaults filled).
func sched(t *testing.T, k protocol.MaintenanceKind, p Params) Schedule {
	t.Helper()
	norm, subject, err := p.normalize(k)
	if err != nil {
		t.Fatal(err)
	}
	return Schedule{Kind: k, Params: norm, Subject: subject}
}

func TestJudgeDisk(t *testing.T) {
	now := time.Now()
	s := sched(t, protocol.MaintenanceDisk, Params{})
	if s.Disk.WarnPercent != DefaultDiskWarnPercent || s.Disk.FailPercent != DefaultDiskFailPercent {
		t.Fatalf("defaults = %+v", s.Disk)
	}
	disk := func(totalGiB, freeGiB uint64) protocol.MaintenanceMeasure {
		return protocol.MaintenanceMeasure{Disk: &protocol.DiskMeasure{Path: "/", TotalBytes: totalGiB * gib, FreeBytes: freeGiB * gib}}
	}
	for _, c := range []struct {
		total, free uint64
		want        Verdict
	}{{100, 50, VerdictOK}, {100, 15, VerdictWarn}, {100, 10, VerdictWarn}, {100, 5, VerdictFail}, {100, 0, VerdictFail}} {
		v, sum := judge(s, disk(c.total, c.free), "", now)
		if v != c.want {
			t.Errorf("%d of %d GiB free: %s (%s), want %s", c.free, c.total, v, sum, c.want)
		}
	}
	v, sum := judge(s, disk(100, 10), "", now)
	if !strings.Contains(sum, "/ 90.0% used, 10.0 GiB free; warn at 85%, fail at 95%") {
		t.Fatalf("summary = %q (%s)", sum, v)
	}
	// Free space thresholds: a big disk crosses them before its percentages.
	s = sched(t, protocol.MaintenanceDisk, Params{Disk: &DiskParams{Path: "/srv", WarnPercent: 99, FailPercent: 100, WarnFreeGiB: 50, FailFreeGiB: 20}})
	if v, _ := judge(s, disk(1000, 40), "", now); v != VerdictWarn {
		t.Fatalf("40 GiB free of 1000 (warn under 50): %s", v)
	}
	if v, _ := judge(s, disk(1000, 15), "", now); v != VerdictFail {
		t.Fatalf("15 GiB free of 1000 (fail under 20): %s", v)
	}
	if v, sum := judge(s, protocol.MaintenanceMeasure{}, "statfs /srv: no such file or directory\nmore", now); v != VerdictError || sum != "statfs /srv: no such file or directory" {
		t.Fatalf("an error: %s %q", v, sum)
	}
	if v, _ := judge(s, protocol.MaintenanceMeasure{TLS: &protocol.TLSMeasure{}}, "", now); v != VerdictError {
		t.Fatalf("another kind's measure: %s", v)
	}
}

func TestJudgeTLS(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s := sched(t, protocol.MaintenanceTLS, Params{TLS: &TLSParams{Address: "https://example.com"}})
	if s.Subject != "example.com:443" || s.TLS.WarnDays != 21 || s.TLS.FailDays != 7 {
		t.Fatalf("normalized = %+v %q", s.TLS, s.Subject)
	}
	cert := func(left time.Duration) protocol.MaintenanceMeasure {
		return protocol.MaintenanceMeasure{TLS: &protocol.TLSMeasure{Address: "example.com", Subject: "example.com", Issuer: "R11", NotAfter: now.Add(left)}}
	}
	for left, want := range map[time.Duration]Verdict{
		60 * 24 * time.Hour: VerdictOK, 21*24*time.Hour + time.Hour: VerdictOK, 20 * 24 * time.Hour: VerdictWarn, 7*24*time.Hour + time.Hour: VerdictWarn,
		6 * 24 * time.Hour: VerdictFail, time.Hour: VerdictFail, -3 * 24 * time.Hour: VerdictFail,
	} {
		if v, sum := judge(s, cert(left), "", now); v != want {
			t.Errorf("%s left: %s (%s), want %s", left, v, sum, want)
		}
	}
	if _, sum := judge(s, cert(-3*24*time.Hour), "", now); !strings.Contains(sum, "expired 2026-12-03, 3 days ago") {
		t.Fatalf("expired summary = %q", sum)
	}
	if _, sum := judge(s, cert(12*24*time.Hour), "", now); !strings.Contains(sum, "expires 2026-12-18, in 12 days; warn under 21, fail under 7") {
		t.Fatalf("summary = %q", sum)
	}
}

func TestJudgeBackup(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s := sched(t, protocol.MaintenanceBackup, Params{Backup: &BackupParams{Dir: absDir()}})
	arch := func(age time.Duration, n int) protocol.MaintenanceMeasure {
		return protocol.MaintenanceMeasure{Backup: &protocol.BackupMeasure{Dir: absDir(), Newest: "syre-backup-x.tar.gz", Archives: n, At: now.Add(-age)}}
	}
	for age, want := range map[time.Duration]Verdict{2 * time.Hour: VerdictOK, 30 * time.Hour: VerdictWarn, 60 * time.Hour: VerdictFail} {
		if v, sum := judge(s, arch(age, 3), "", now); v != want {
			t.Errorf("%s old: %s (%s), want %s", age, v, sum, want)
		}
	}
	if v, sum := judge(s, arch(0, 0), "", now); v != VerdictFail || !strings.Contains(sum, "no syre backup archive") {
		t.Fatalf("no archive: %s %q", v, sum)
	}
	m := sched(t, protocol.MaintenanceBackup, Params{Backup: &BackupParams{Repo: "api"}})
	in := protocol.MaintenanceMeasure{Backup: &protocol.BackupMeasure{Repo: "api", Machine: "nas", InSync: true, At: now.Add(-100 * time.Hour)}}
	if v, _ := judge(m, in, "", now); v != VerdictOK {
		t.Fatalf("a mirror in sync is ok however old its last sync: %s", v)
	}
	since := now.Add(-30 * time.Hour)
	lag := protocol.MaintenanceMeasure{Backup: &protocol.BackupMeasure{Repo: "api", Machine: "nas", BehindSince: &since, MirrorError: "no space"}}
	if v, sum := judge(m, lag, "", now); v != VerdictWarn || !strings.Contains(sum, "lagged for 30h (no space)") {
		t.Fatalf("a lagging mirror: %s %q", v, sum)
	}
}

// absDir is an absolute directory on this OS.
func absDir() string { return filepath.Join(os.TempDir(), "backups") }

func TestJudgeUpdatesAndDrift(t *testing.T) {
	now := time.Now()
	s := sched(t, protocol.MaintenanceUpdates, Params{})
	for n, want := range map[int]Verdict{0: VerdictOK, 1: VerdictWarn, 19: VerdictWarn, 20: VerdictFail} {
		if v, sum := judge(s, protocol.MaintenanceMeasure{Updates: &protocol.UpdatesMeasure{Security: n, Total: 30, Source: "apt-check"}}, "", now); v != want {
			t.Errorf("%d pending: %s (%s), want %s", n, v, sum, want)
		}
	}
	d := sched(t, protocol.MaintenanceDrift, Params{Drift: &DriftParams{Repo: "infra", Environment: "production"}})
	if d.Subject != "production/infra" {
		t.Fatalf("subject %q", d.Subject)
	}
	steps := []protocol.RunbookStepReport{{Name: "caddy", Outcome: protocol.RunbookStepSatisfied},
		{Name: "pg", Outcome: protocol.RunbookStepSkipped}, {Name: "ufw", Outcome: protocol.RunbookStepSatisfied}}
	m := protocol.MaintenanceMeasure{Drift: &protocol.DriftMeasure{Repo: "infra", SHA: "1a2b3c4d5e6f7a8b", Environment: "production", Steps: steps}}
	if v, sum := judge(d, m, "", now); v != VerdictOK || !strings.Contains(sum, "all 2 steps") {
		t.Fatalf("drift ok: %s %q", v, sum)
	}
	steps[2].Outcome = protocol.RunbookStepFailed
	if v, sum := judge(d, m, "", now); v != VerdictFail || !strings.Contains(sum, "1 of 2 steps of the runbook of infra at 1a2b3c4d5e6f last applied to production no longer hold: ufw") {
		t.Fatalf("drift fail: %s %q", v, sum)
	}
}

func TestNormalizeRefuses(t *testing.T) {
	for _, c := range []struct {
		kind protocol.MaintenanceKind
		p    Params
		want string
	}{
		{protocol.MaintenanceDisk, Params{TLS: &TLSParams{Address: "x"}}, "takes only"},
		{protocol.MaintenanceDisk, Params{Disk: &DiskParams{WarnPercent: 96}}, "above fail_percent"},
		{protocol.MaintenanceDisk, Params{Disk: &DiskParams{Path: "relative/dir"}}, "not absolute"},
		{protocol.MaintenanceTLS, Params{}, "address"},
		{protocol.MaintenanceTLS, Params{TLS: &TLSParams{Address: "http://example.com"}}, "https"},
		{protocol.MaintenanceTLS, Params{TLS: &TLSParams{Address: "example.com", WarnDays: 5, FailDays: 10}}, "at most warn_days"},
		{protocol.MaintenanceBackup, Params{Backup: &BackupParams{}}, "exactly one"},
		{protocol.MaintenanceBackup, Params{Backup: &BackupParams{Dir: "/srv", Repo: "api"}}, "exactly one"},
		{protocol.MaintenanceBackup, Params{Backup: &BackupParams{Dir: "backups"}}, "absolute"},
		{protocol.MaintenanceUpdates, Params{Updates: &UpdatesParams{WarnCount: 5, FailCount: 2}}, "at most fail_count"},
		{protocol.MaintenanceDrift, Params{Drift: &DriftParams{Repo: "infra"}}, "environment"},
		{"cron", Params{}, "unknown kind"},
	} {
		_, _, err := c.p.normalize(c.kind)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %+v: %v, want %q", c.kind, c.p, err, c.want)
		}
	}
}

func TestIntervals(t *testing.T) {
	for in, want := range map[string]string{"6h": "6h", "90m": "1h30m", "30m": "30m", "7d": "7d", "24h": "1d", "1h0m": "1h"} {
		d, err := ParseInterval(in)
		if err != nil || FormatInterval(d) != want {
			t.Errorf("%q: %s %q %v, want %q", in, d, FormatInterval(d), err, want)
		}
	}
	for _, bad := range []string{"30s", "31d", "soon", "1.5d", ""} {
		if _, err := ParseInterval(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	t0 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for now, want := range map[time.Duration]time.Duration{0: time.Hour, 30 * time.Minute: time.Hour, time.Hour: 2 * time.Hour,
		5*time.Hour + 30*time.Minute: 6 * time.Hour, 72 * time.Hour: 73 * time.Hour} {
		if got := NextDue(t0, time.Hour, t0.Add(now)); !got.Equal(t0.Add(want)) {
			t.Errorf("due t0, ticked at +%s: next %s, want +%s", now, got.Sub(t0), want)
		}
	}
}
