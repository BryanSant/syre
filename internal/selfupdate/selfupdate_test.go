package selfupdate

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

func TestReplaceExecutable(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "new"), filepath.Join(dir, "bin", "syred")
	if err := os.WriteFile(from, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceExecutable(from, to); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(to)
	if string(got) != "v2" {
		t.Fatalf("got %q", got)
	}
}

func TestPlanFor(t *testing.T) {
	cases := []struct {
		svc  *running.Service
		goos string
		want Plan
	}{
		{&running.Service{Mechanism: running.Launchd}, "darwin", PlanExit},
		{&running.Service{Mechanism: running.Systemd}, "linux", PlanExit},
		{&running.Service{Mechanism: running.Schtasks}, "windows", PlanHelperService},
		{&running.Service{Mechanism: running.WinSvc}, "windows", PlanHelperService},
		{nil, "linux", PlanExec},
		{nil, "darwin", PlanExec},
		{nil, "windows", PlanHelperSpawn},
	}
	for _, c := range cases {
		if got := PlanFor(c.svc, c.goos); got != c.want {
			t.Errorf("PlanFor(%v, %s) = %v, want %v", c.svc, c.goos, got, c.want)
		}
	}
}

type fakeServices struct{ started []running.Service }

func (f *fakeServices) Stop(context.Context, running.Service) error { return nil }
func (f *fakeServices) Start(_ context.Context, s running.Service) error {
	f.started = append(f.started, s)
	return nil
}
func (f *fakeServices) Runs(context.Context, running.Service, running.Entry) bool { return false }

func TestHelperWaitsThenStartsService(t *testing.T) {
	alive := 3
	svcs := &fakeServices{}
	h := Helper{
		PID:      42,
		Service:  &running.Service{Mechanism: running.Schtasks, Name: "Syre syred"},
		Services: svcs,
		Alive:    func(int) bool { alive--; return alive > 0 },
		Wait:     5 * time.Second,
	}
	if err := h.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(svcs.started) != 1 || svcs.started[0].Name != "Syre syred" {
		t.Fatalf("started %v", svcs.started)
	}
}

func TestPrepareSpawnsHelperForService(t *testing.T) {
	var gotName string
	var gotArgs []string
	r := Restarter{
		Exe:     "/x/syred",
		Service: &running.Service{Mechanism: running.Schtasks, Name: "T"},
		Spawn:   func(n string, a ...string) error { gotName, gotArgs = n, a; return nil },
	}
	exit, err := r.Prepare()
	if err != nil || !exit {
		t.Fatalf("exit=%v err=%v", exit, err)
	}
	if gotName != "/x/syred" || gotArgs[0] != "restart-after" || gotArgs[len(gotArgs)-1] != "schtasks:T" {
		t.Fatalf("spawned %s %v", gotName, gotArgs)
	}
}

func TestWatchRollsBackWhenNotConfirmed(t *testing.T) {
	dir := t.TempDir()
	target, prev := filepath.Join(dir, "syred"), filepath.Join(dir, "syred.prev")
	_ = os.WriteFile(target, []byte("new"), 0o755)
	_ = os.WriteFile(prev, []byte("old"), 0o755)
	svcs := &fakeServices{}
	h := Helper{
		Service:   &running.Service{Mechanism: running.Systemd, Name: "syred.service"},
		Services:  svcs,
		WatchOnly: true,
		Watch: &Watch{Version: "0.6.0", Confirm: filepath.Join(dir, "ok"), Previous: prev, Target: target,
			RolledBack: filepath.Join(dir, "rolled"), Kind: running.KindSyred, Timeout: 600 * time.Millisecond},
		Alive: func(int) bool { return false },
	}
	if err := h.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "old" {
		t.Fatalf("target = %q, want the old binary back", got)
	}
	if rb, ok := TakeRollBack(filepath.Join(dir, "rolled")); !ok || rb.Version != "0.6.0" {
		t.Fatalf("rollback record %+v %v", rb, ok)
	}
	if len(svcs.started) != 1 {
		t.Fatalf("service not restarted: %v", svcs.started)
	}
}

func TestWatchKeepsConfirmedUpdate(t *testing.T) {
	dir := t.TempDir()
	target, prev := filepath.Join(dir, "syred"), filepath.Join(dir, "syred.prev")
	_ = os.WriteFile(target, []byte("new"), 0o755)
	_ = os.WriteFile(prev, []byte("old"), 0o755)
	if err := Confirm(filepath.Join(dir, "ok"), "0.6.0"); err != nil {
		t.Fatal(err)
	}
	h := Helper{WatchOnly: true, Alive: func(int) bool { return false },
		Watch: &Watch{Version: "0.6.0", Confirm: filepath.Join(dir, "ok"), Previous: prev, Target: target,
			RolledBack: filepath.Join(dir, "rolled"), Timeout: 5 * time.Second}}
	if err := h.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "new" {
		t.Fatalf("target = %q", got)
	}
	if _, err := os.Stat(prev); err == nil {
		t.Fatal("previous copy kept after a confirmed update")
	}
}
