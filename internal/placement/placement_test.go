package placement

import (
	"fmt"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
)

func hr(ramMB int, weight float64) *capacity.Headroom {
	return &capacity.Headroom{RAMMB: ramMB, Weight: weight}
}

// A synthetic fleet: a big build box, a small laptop, a box cooling down after a shed,
// one full of sessions, and one with the repo checked out.
func fleet() []Candidate {
	now := time.Unix(1_800_000_000, 0)
	return []Candidate{
		{ID: "big", Headroom: hr(40000, 1), Active: 1, Slots: 8, LastSeen: now},
		{ID: "laptop", Headroom: hr(3000, 1), Active: 0, Slots: 2, LastSeen: now},
		{ID: "shed", Headroom: hr(40000, capacity.ShedWeight), Active: 0, Slots: 8, LastSeen: now},
		{ID: "busy", Headroom: hr(20000, 1), Active: 3, Slots: 4, LastSeen: now},
		{ID: "local", Headroom: hr(12000, 1), Active: 1, Slots: 4, LocalityMatched: 1, LocalityTotal: 1, LastSeen: now},
	}
}

func TestKnownBigWorkGoesWhereItFits(t *testing.T) {
	cands := fleet()
	for i := range cands {
		cands[i].LocalityTotal = 1 // one repo bound; only "local" has it
	}
	// 16 GB peak: only big and shed fit; big wins (shed is down-weighted), local can't hold it.
	best, ranked, ok := Choose(Work{PeakMB: 16000, Known: true}, cands)
	if !ok || best.ID != "big" {
		t.Fatalf("best %s, ranked %v", best.ID, ids(ranked))
	}
	for _, s := range ranked {
		if (s.ID == "laptop" || s.ID == "local") && s.Fits {
			t.Fatalf("%s fits 16 GB: %+v", s.ID, s)
		}
	}
	if ranked[len(ranked)-1].Fits {
		t.Fatalf("a machine that doesn't fit isn't last: %v", ids(ranked))
	}
}

func TestKnownSmallWorkPrefersLocality(t *testing.T) {
	cands := fleet()
	for i := range cands {
		cands[i].LocalityTotal = 1
	}
	best, ranked, _ := Choose(Work{PeakMB: 2000, Known: true}, cands)
	if best.ID != "local" {
		t.Fatalf("best %s, ranked %v", best.ID, ids(ranked))
	}
}

func TestUnknownWorkRotatesWeightedByHeadroom(t *testing.T) {
	cands := fleet()
	cands[4].LocalityMatched, cands[4].LocalityTotal = 0, 0 // no repo bound
	counts := map[string]int{}
	for i := range 2000 {
		best, _, _ := Choose(Work{Seed: fmt.Sprintf("task-%d", i)}, cands)
		counts[best.ID]++
	}
	// No locality bound: big (40 GB), local (12 GB), busy (20 GB), laptop (3 GB) and
	// shed (40 GB × 0.25) share the work in proportion; big gets the most, laptop the least.
	if counts["big"] <= counts["busy"] || counts["busy"] <= counts["local"] || counts["local"] <= counts["laptop"] || counts["laptop"] == 0 {
		t.Fatalf("rotation %v", counts)
	}
	share := float64(counts["big"]) / 2000
	if share < 0.40 || share > 0.55 { // 40 / (40+3+10+20+12) ≈ 0.47
		t.Fatalf("big's share %.2f (%v)", share, counts)
	}
}

// Unknown work rotates among the machines whose account has as much quota left as the
// best: one account shared by the machines rotates, a fresher account is preferred.
func TestUnknownWorkRotationPrefersAccountQuota(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cands := func(qa, qb float64) []Candidate {
		return []Candidate{
			{ID: "a", Headroom: hr(20000, 1), Slots: 4, LastSeen: now, Account: "acct-a", Quota: qa, QuotaKnown: true},
			{ID: "b", Headroom: hr(20000, 1), Slots: 4, LastSeen: now, Account: "acct-b", Quota: qb, QuotaKnown: true},
		}
	}
	counts := map[string]int{}
	for i := range 200 {
		best, _, _ := Choose(Work{Seed: fmt.Sprintf("task-%d", i)}, cands(0.15, 0.9))
		counts[best.ID]++
	}
	if counts["b"] != 200 {
		t.Fatalf("fresher account's machine chose %v, want b every time", counts)
	}
	counts = map[string]int{}
	for i := range 200 {
		best, _, _ := Choose(Work{Seed: fmt.Sprintf("task-%d", i)}, cands(0.5, 0.5))
		counts[best.ID]++
	}
	if counts["a"] == 0 || counts["b"] == 0 {
		t.Fatalf("equal quota did not rotate: %v", counts)
	}
}

func TestDeterministicGivenInputs(t *testing.T) {
	cands := fleet()
	for _, w := range []Work{{Seed: "task-7"}, {PeakMB: 8000, Known: true}, {Seed: "ticket-abc", PeakMB: 500}} {
		first, firstRanked, _ := Choose(w, cands)
		for range 20 {
			again, ranked, _ := Choose(w, cands)
			if again.ID != first.ID || fmt.Sprint(ids(ranked)) != fmt.Sprint(ids(firstRanked)) {
				t.Fatalf("%+v: %s then %s", w, first.ID, again.ID)
			}
		}
	}
}

func TestNothingFitsStillPlacesOnTheRoomiest(t *testing.T) {
	cands := []Candidate{{ID: "a", Headroom: hr(1000, 1), Slots: 2}, {ID: "b", Headroom: hr(3000, 1), Slots: 2}}
	best, _, _ := Choose(Work{PeakMB: 64000, Known: true}, cands)
	if best.ID != "b" || best.Fits {
		t.Fatalf("best %+v", best)
	}
	// Unknown headroom (no heartbeat yet) neither helps nor hurts.
	best, _, _ = Choose(Work{PeakMB: 2000, Known: true}, []Candidate{{ID: "x", Slots: 2}, {ID: "y", Slots: 2, Active: 1}})
	if best.ID != "x" {
		t.Fatalf("spread: %+v", best)
	}
}

func TestCPUAwareRankingPrefersIdleHost(t *testing.T) {
	idleCPU := 12.0
	busyCPU := -1.0
	cands := []Candidate{
		{ID: "cpu-saturated", Headroom: &capacity.Headroom{RAMMB: 16000, CPUs: 16, CPU: &busyCPU, Weight: 1}, Slots: 4},
		{ID: "cpu-idle", Headroom: &capacity.Headroom{RAMMB: 16000, CPUs: 16, CPU: &idleCPU, Weight: 1}, Slots: 4},
	}
	best, ranked, ok := Choose(Work{PeakMB: 4000, Known: true}, cands)
	if !ok || best.ID != "cpu-idle" {
		t.Fatalf("expected cpu-idle to beat cpu-saturated, got %s (%+v)", best.ID, ranked)
	}
	if ranked[0].CPUFit <= ranked[1].CPUFit {
		t.Fatalf("expected higher CPUFit for idle host: %+v", ranked)
	}
}

func ids(s []Scored) []string {
	out := make([]string, len(s))
	for i, x := range s {
		out[i] = x.ID
	}
	return out
}

func TestEpicAffinityBeatsSpreadAndRotation(t *testing.T) {
	hr := &capacity.Headroom{RAMMB: 16384, Weight: 1}
	cands := []Candidate{
		{ID: "w-sibling", Headroom: hr, Active: 1, Slots: 2, LocalityMatched: 1, LocalityTotal: 1, EpicAffinity: 1.0},
		{ID: "w-idle", Headroom: hr, Active: 0, Slots: 2, LocalityMatched: 1, LocalityTotal: 1, EpicAffinity: 0},
	}
	// Known work: epic affinity (+2.5) overcomes spread difference (-0.5).
	got, ranked, ok := Choose(Work{PeakMB: 1024, Known: true, Seed: "ticket-1"}, cands)
	if !ok || got.ID != "w-sibling" {
		t.Fatalf("known work chose %q (ranked=%+v), want w-sibling", got.ID, ranked)
	}
	// Unknown work: must deterministically stay on w-sibling across all seeds (never rotate off affinity).
	for _, seed := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		got, _, ok := Choose(Work{PeakMB: 0, Known: false, Seed: seed}, cands)
		if !ok || got.ID != "w-sibling" {
			t.Fatalf("unknown work seed=%q chose %q, want w-sibling", seed, got.ID)
		}
	}
}

func TestEpicAffinityNeverOverridesFitOrRules(t *testing.T) {
	small := &capacity.Headroom{RAMMB: 512, Weight: 1}
	big := &capacity.Headroom{RAMMB: 16384, Weight: 1}
	// w-sibling doesn't fit PeakMB=4096 -> w-big must win despite affinity.
	got, _, ok := Choose(Work{PeakMB: 4096, Known: true, Seed: "ticket-fit"}, []Candidate{
		{ID: "w-sibling", Headroom: small, Active: 0, Slots: 2, EpicAffinity: 1.0},
		{ID: "w-big", Headroom: big, Active: 0, Slots: 2, EpicAffinity: 0},
	})
	if !ok || got.ID != "w-big" {
		t.Fatalf("fit check chose %q, want w-big", got.ID)
	}
	// Explicit placement rule (RuleBonus) beats epic affinity.
	got, _, ok = Choose(Work{PeakMB: 1024, Known: true, Seed: "ticket-rule"}, []Candidate{
		{ID: "w-sibling", Headroom: big, Active: 0, Slots: 2, EpicAffinity: 1.0},
		{ID: "w-ruled", Headroom: big, Active: 0, Slots: 2, EpicAffinity: 0, RuleBonus: RuleBonus},
	})
	if !ok || got.ID != "w-ruled" {
		t.Fatalf("rule check chose %q, want w-ruled", got.ID)
	}
}
