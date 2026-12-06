package guard

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Deployed services are found by their slice, beside the worker slice, never in it.
func TestDeployedPIDsAreTheDeploySlicesProcesses(t *testing.T) {
	root := t.TempDir()
	write := func(rel, procs string) {
		t.Helper()
		dir := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(procs), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := cgroupProcs(deploySliceDir(root, 1000)); got != nil {
		t.Fatalf("nothing deployed: %v", got)
	}
	user := "user.slice/user-1000.slice/user@1000.service/"
	write(user+"syre-deploys.slice", "")
	write(user+"syre-deploys.slice/syre-deploy-shop.prod.api.service", "10\n11\n")
	write(user+"syre-deploys.slice/syre-deploy-shop.prod.web.service", "12\n")
	write(user+"syre-workers.slice/syre-task-77-1.scope", "20\n")
	write(user+"app.slice/syred.service", "30\n")
	got := cgroupProcs(deploySliceDir(root, 1000))
	var pids []int
	for pid := range got {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	if !slices.Equal(pids, []int{10, 11, 12}) {
		t.Fatalf("deployed pids %v", pids)
	}
	if !IsDeployUnit("syre-deploy-shop.prod.api.service") || IsDeployUnit("syre-task-77-1.scope") {
		t.Fatal("IsDeployUnit")
	}
}

// The watchdog sheds managed sessions only. A host made short by deployed services
// (which are no session) sheds the agent session running beside them, never a service;
// with no session left, nothing is watched at all.
func TestWatchdogNeverShedsDeployedServices(t *testing.T) {
	g, p, clk := testGuard(ModeAuto)
	reserve := g.baseline.Reserve
	// The deployed services (pids 10 and 11) hold most of the memory; the issue run is small.
	p.rssBy = map[int]uint64{10: 5 << 30, 11: 1 << 30, 100: 200 * mib}
	s := attach(g, clk, 100, PriorityIssue, "issue-run")
	p.set(Signal{Avail: reserve - 1, AvailOK: true})
	g.tick()
	clk.add(600 * time.Millisecond)
	g.tick()
	for _, pid := range append(append([]int{}, p.frozen...), p.killed...) {
		if pid == 10 || pid == 11 {
			t.Fatalf("a deployed service was frozen or killed: frozen %v killed %v", p.frozen, p.killed)
		}
	}
	if !slices.Equal(p.killed, []int{100}) || s.Shed() == nil || !s.Shed().Bystander {
		t.Fatalf("killed %v, evidence %+v: want the issue run, shed as a bystander", p.killed, s.Shed())
	}
	// Pressure stays (the services still hold it): nothing else is a candidate.
	clk.add(3 * time.Second)
	g.tick()
	clk.add(600 * time.Millisecond)
	g.tick()
	if len(p.killed) != 1 {
		t.Fatalf("killed %v after the only session went", p.killed)
	}
}
