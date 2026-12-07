package maintenance

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/maintenance/probe"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/worker/hublink"
	wrunbook "github.com/BryanSant/syre/internal/worker/runbook"
	"github.com/BryanSant/syre/internal/worker/spool"
)

type sender struct {
	mu   sync.Mutex
	sent []protocol.MaintenanceResult
}

func (s *sender) Send(msgType string, payload any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msgType == protocol.MsgMaintenanceResult {
		s.sent = append(s.sent, payload.(protocol.MaintenanceResult))
	}
}

func (s *sender) results() []protocol.MaintenanceResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.MaintenanceResult(nil), s.sent...)
}

// host is a Linux host whose checks pass when their command is in pass; sudo works
// unless noSudo.
type host struct {
	pass   map[string]bool
	noSudo bool
	ran    []wrunbook.Cmd
}

func (h *host) Host(context.Context) (spec.Host, error) {
	return spec.Host{OS: "linux", Arch: "amd64", Distro: "debian", Version: "12"}, nil
}
func (h *host) Elevate(context.Context) error {
	if h.noSudo {
		return errors.New("privileged steps need passwordless sudo")
	}
	return nil
}
func (h *host) Prepare(context.Context, []protocol.RunbookScript) error {
	return errors.New("a recheck writes no scripts")
}
func (h *host) Run(_ context.Context, c wrunbook.Cmd) wrunbook.Output {
	h.ran = append(h.ran, c)
	if c.Script != "" {
		return wrunbook.Output{Exit: 99, Output: []byte("a recheck ran a script")}
	}
	if h.pass[c.Shell] {
		return wrunbook.Output{}
	}
	return wrunbook.Output{Exit: 1, Output: []byte("inactive\n")}
}

func newModule(t *testing.T, h *host) (*Module, *sender, *hublink.Registry) {
	t.Helper()
	var r hublink.Registry
	snd := &sender{}
	m := NewModule(&r, snd, Config{Root: t.TempDir(), Runner: func(string) wrunbook.Runner { return h },
		Disk: func(path string) (protocol.DiskMeasure, error) {
			if path == "/missing" {
				return protocol.DiskMeasure{}, errors.New("statfs /missing: no such file or directory")
			}
			return protocol.DiskMeasure{Path: path, TotalBytes: 100 << 30, FreeBytes: 7 << 30}, nil
		},
		Updates: func(context.Context, probe.Commands) (protocol.UpdatesMeasure, error) {
			return protocol.UpdatesMeasure{Security: 4, Total: 9, Source: "apt-check"}, nil
		}}, nil)
	return m, snd, &r
}

func TestMeasure(t *testing.T) {
	h := &host{pass: map[string]bool{"systemctl is-active caddy": true}}
	m, _, r := newModule(t, h)
	if c, ok := r.SpoolClass(protocol.MsgMaintenanceResult); !ok || c != spool.ClassFinalStatus {
		t.Fatalf("maintenance.result spool class = %v %v", c, ok)
	}
	ctx := context.Background()

	res := m.Measure(ctx, protocol.MaintenanceCheck{RunID: "r1", Kind: protocol.MaintenanceDisk, Disk: &protocol.DiskProbe{Path: "/srv"}})
	if res.Error != "" || res.Measure.Disk == nil || res.Measure.Disk.Path != "/srv" || res.ObservedAt.IsZero() || res.RunID != "r1" {
		t.Fatalf("disk = %+v", res)
	}
	res = m.Measure(ctx, protocol.MaintenanceCheck{RunID: "r2", Kind: protocol.MaintenanceDisk, Disk: &protocol.DiskProbe{Path: "/missing"}})
	if res.Measure.Disk != nil || !strings.Contains(res.Error, "no such file") {
		t.Fatalf("missing disk = %+v", res)
	}
	res = m.Measure(ctx, protocol.MaintenanceCheck{RunID: "r3", Kind: protocol.MaintenanceUpdates})
	if res.Measure.Updates == nil || res.Measure.Updates.Security != 4 {
		t.Fatalf("updates = %+v", res)
	}
	for _, k := range []protocol.MaintenanceKind{protocol.MaintenanceBackup, "ping", protocol.MaintenanceTLS, protocol.MaintenanceDrift} {
		if res := m.Measure(ctx, protocol.MaintenanceCheck{RunID: "rx", Kind: k}); res.Error == "" {
			t.Errorf("%s without what to measure: %+v", k, res)
		}
	}

	// Drift: the checks run again, privileged ones as root, nothing is applied.
	steps := []protocol.RunbookStep{
		{Kind: protocol.RunbookStepScript, Name: "caddy", Check: "systemctl is-active caddy", Apply: ".syre/host/caddy.sh"},
		{Kind: protocol.RunbookStepScript, Name: "ufw", Check: "ufw status | grep -q active", Apply: ".syre/host/ufw.sh", Privileged: true},
		{Kind: protocol.RunbookStepScript, Name: "rpm", Check: "rpm -q x", Apply: ".syre/host/rpm.sh", Requires: protocol.RunbookRequires{Distro: "fedora"}},
	}
	res = m.Measure(ctx, protocol.MaintenanceCheck{RunID: "r4", Kind: protocol.MaintenanceDrift,
		Drift: &protocol.DriftProbe{Repo: "infra", SHA: "abc", Environment: "production", Steps: steps}})
	d := res.Measure.Drift
	if res.Error != "" || d == nil || len(d.Steps) != 3 || d.Unsatisfied() != 1 {
		t.Fatalf("drift = %+v %+v", res, d)
	}
	if d.Steps[0].Outcome != protocol.RunbookStepSatisfied || d.Steps[1].Outcome != protocol.RunbookStepFailed ||
		!strings.Contains(d.Steps[1].Note, "no longer satisfied: the check exits 1") || d.Steps[1].Tail != "inactive\n" ||
		d.Steps[2].Outcome != protocol.RunbookStepSkipped {
		t.Fatalf("drift steps = %+v", d.Steps)
	}
	if len(h.ran) != 2 || h.ran[0].Script != "" || !h.ran[1].Privileged {
		t.Fatalf("ran %+v", h.ran)
	}
	// Privileged checks without passwordless sudo: an error, nothing run.
	h2 := &host{noSudo: true}
	m2, _, _ := newModule(t, h2)
	res = m2.Measure(ctx, protocol.MaintenanceCheck{RunID: "r5", Kind: protocol.MaintenanceDrift, Drift: &protocol.DriftProbe{Steps: steps}})
	if !strings.Contains(res.Error, "passwordless sudo") || len(h2.ran) != 0 {
		t.Fatalf("no sudo = %+v, ran %v", res, h2.ran)
	}
}

func TestACheckIsAnsweredOnce(t *testing.T) {
	_, snd, r := newModule(t, &host{})
	raw, err := protocol.NewEnvelope(protocol.MsgMaintenanceCheck, "", protocol.MaintenanceCheck{RunID: "r1", Kind: protocol.MaintenanceDisk,
		Disk: &protocol.DiskProbe{Path: "/"}})
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Dispatch(context.Background(), env) {
		t.Fatal("maintenance.check is not handled")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(snd.results()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := snd.results()
	if len(got) != 1 || got[0].RunID != "r1" || got[0].Measure.Disk == nil {
		t.Fatalf("answers = %+v", got)
	}
}
