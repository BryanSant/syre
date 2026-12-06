package procs

import (
	"testing"
	"time"
)

func TestSplitLoad(t *testing.T) {
	t0 := time.Unix(1000, 0)
	unreported := proc(900, 1, 0, 0)
	unreported.Partial = true
	smp := sample(t0,
		proc(1, 0, 1, 10),
		proc(50, 1, 2, 40), proc(51, 50, 3, 5), // syred and a git it runs
		proc(100, 1, 10, 300), proc(102, 100, 50, 200), // a session's agent and build
		proc(300, 1, 90, 1000), proc(301, 1, 5, 2000), proc(302, 1, 5, 100), // the user's own work
		unreported,
	)
	a := NewAttributor()
	usage := a.Attribute(smp, []Root{{Key: "task:t1", PID: 100}})
	sp := SplitLoad(smp, AgentPIDs(smp, usage, 50, nil), 2)
	if sp.AgentCPUPercent != 65 || sp.AgentRSS != 545<<20 {
		t.Fatalf("agent = %.0f%% %d MiB", sp.AgentCPUPercent, sp.AgentRSS>>20)
	}
	if sp.OtherCPUPercent != 101 || sp.OtherRSS != 3110<<20 || sp.Unreported != 1 {
		t.Fatalf("other = %.0f%% %d MiB, unreported %d", sp.OtherCPUPercent, sp.OtherRSS>>20, sp.Unreported)
	}
	// The hand-started build leads; the tie at 5% goes to the bigger process.
	if len(sp.TopOther) != 2 || sp.TopOther[0].PID != 300 || sp.TopOther[1].PID != 301 {
		t.Fatalf("top other = %+v", sp.TopOther)
	}
}

// A deployed service counts as other load even when it descends from syred (it never
// should: the user's systemd starts it), and so do its children.
func TestDeployedServicesAreOtherLoad(t *testing.T) {
	t0 := time.Unix(1000, 0)
	smp := sample(t0,
		proc(1, 0, 1, 10),
		proc(50, 1, 2, 40), proc(51, 50, 3, 5), // syred and a git it runs
		proc(60, 50, 20, 700), proc(61, 60, 4, 100), // a deployed service under syred, and its child
		proc(70, 1, 30, 900),  // a deployed service started by the user's systemd
		proc(100, 1, 10, 300), // a session's agent
	)
	a := NewAttributor()
	usage := a.Attribute(smp, []Root{{Key: "task:t1", PID: 100}})
	deployed := map[int]bool{60: true, 61: true, 70: true}
	agent := AgentPIDs(smp, usage, 50, deployed)
	for _, pid := range []int{60, 61, 70} {
		if agent[pid] {
			t.Fatalf("deployed process %d counted as agent work: %v", pid, agent)
		}
	}
	sp := SplitLoad(smp, agent, 5)
	if sp.AgentRSS != 345<<20 || sp.OtherRSS != 1710<<20 {
		t.Fatalf("agent %d MiB, other %d MiB", sp.AgentRSS>>20, sp.OtherRSS>>20)
	}
}
