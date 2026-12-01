package selfupdate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
	"github.com/spf13/cobra"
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

// TestRestartAfterArgsParse runs the helper with exactly the arguments Prepare passes,
// under a root command that (like syre's) has a persistent --home flag: a helper whose
// flags clash exits at once, and an update on Windows never starts the new binary.
func TestRestartAfterArgsParse(t *testing.T) {
	dir := t.TempDir()
	prev, target, ok := filepath.Join(dir, "prev"), filepath.Join(dir, "target"), filepath.Join(dir, "ok")
	_ = os.WriteFile(prev, []byte("old"), 0o755)
	_ = os.WriteFile(target, []byte("new"), 0o755)
	_ = Confirm(ok, "0.6.0")
	var args []string
	r := Restarter{Exe: target, Args: []string{"serve", "--home", "x"}, Home: dir,
		Service: &running.Service{Mechanism: running.Systemd, Name: "syre.service"},
		Watch:   &Watch{Version: "0.6.0", Confirm: ok, Previous: prev, Target: target, RolledBack: filepath.Join(dir, "rb"), Kind: running.KindHub, Timeout: 5 * time.Second},
		Spawn:   func(_ string, a ...string) error { args = a; return nil }}
	if _, err := r.Prepare(); err != nil {
		t.Fatal(err)
	}
	for i := range args { // the old process: one that is gone (not this test)
		if i > 0 && args[i-1] == "--pid" {
			args[i] = "999999"
		}
	}
	root := &cobra.Command{Use: "syre"}
	var home string
	root.PersistentFlags().StringVar(&home, "home", "", "")
	root.PersistentPreRunE = func(*cobra.Command, []string) error {
		if root.PersistentFlags().Changed("home") && home == "" {
			return errors.New("--home is empty")
		}
		return nil
	}
	root.AddCommand(NewRestartAfterCmd())
	root.SetArgs(args)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	if err := root.Execute(); err != nil {
		t.Fatalf("restart-after %v: %v", args, err)
	}
	if _, err := os.Stat(prev); err == nil {
		t.Fatal("the confirmed update's previous binary was kept: the helper did not run")
	}
}

func TestWatchRestoresDatabaseOnRollback(t *testing.T) {
	dir := t.TempDir()
	target, prev := filepath.Join(dir, "syre"), filepath.Join(dir, "syre.prev")
	db, backup := filepath.Join(dir, "syre.db"), filepath.Join(dir, "syre.db.bak")
	_ = os.WriteFile(target, []byte("new"), 0o755)
	_ = os.WriteFile(prev, []byte("old"), 0o755)
	_ = os.WriteFile(db, []byte("migrated"), 0o600)
	_ = os.WriteFile(db+"-wal", []byte("stale"), 0o600)
	_ = os.WriteFile(backup, []byte("before"), 0o600)
	h := Helper{
		Service:   &running.Service{Mechanism: running.Systemd, Name: "syre.service"},
		Services:  &fakeServices{},
		WatchOnly: true, Alive: func(int) bool { return false },
		Watch: &Watch{Version: "0.6.0", Confirm: filepath.Join(dir, "ok"), Previous: prev, Target: target,
			RolledBack: filepath.Join(dir, "rb"), Kind: running.KindHub, Timeout: 300 * time.Millisecond,
			DBBackup: backup, DB: db},
	}
	if err := h.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(db); string(got) != "before" {
		t.Fatalf("database = %q, want the backup", got)
	}
	if _, err := os.Stat(db + "-wal"); err == nil {
		t.Fatal("a stale WAL was left beside the restored database")
	}
}

// A watch whose target a newer update replaced stands down instead of rolling the newer
// update back to its own (older) previous binary.
func TestWatchStandsDownWhenSuperseded(t *testing.T) {
	dir := t.TempDir()
	target, prev := filepath.Join(dir, "syred"), filepath.Join(dir, "syred.prev")
	_ = os.WriteFile(target, []byte("v2"), 0o755)
	_ = os.WriteFile(prev, []byte("v1"), 0o755)
	h := Helper{WatchOnly: true, Alive: func(int) bool { return false },
		Watch: &Watch{Version: "0.6.0", Confirm: filepath.Join(dir, "ok"), Previous: prev, Target: target,
			RolledBack: filepath.Join(dir, "rb"), Kind: running.KindSyred, Timeout: 1500 * time.Millisecond}}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.WriteFile(target, []byte("v3"), 0o755) // the next update
	}()
	if err := h.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "v3" {
		t.Fatalf("target = %q, want the newer update kept", got)
	}
	if _, ok := TakeRollBack(filepath.Join(dir, "rb")); ok {
		t.Fatal("a superseded watch recorded a rollback")
	}
}
