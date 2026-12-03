package policy

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func intPtr(v int) *int { return &v }

func TestResolveSharePresetsAndBoostWhenAway(t *testing.T) {
	t.Parallel()

	// Default (nil policy): Dedicated 100%, no boost.
	r := ResolveShare(nil, 0)
	if r.SharePct != 100 || r.EffectiveSharePct != 100 || r.BoostActive {
		t.Fatalf("nil policy: %+v", r)
	}

	// Shared 50% with BoostWhenAway: active while user is present (idle 30s < 300s).
	p := &protocol.MachinePolicy{SharePct: intPtr(50), BoostWhenAway: true}
	r = ResolveShare(p, 30)
	if r.SharePct != 50 || r.EffectiveSharePct != 50 || r.BoostActive {
		t.Fatalf("active user should stay at 50%%: %+v", r)
	}

	// User away for 5m (300s) -> boosts to 100%.
	r = ResolveShare(p, 300)
	if r.SharePct != 50 || r.EffectiveSharePct != 100 || !r.BoostActive {
		t.Fatalf("away user should boost to 100%%: %+v", r)
	}

	// User returns (idle 2s) -> immediately reverts to 50%.
	r = ResolveShare(p, 2)
	if r.EffectiveSharePct != 50 || r.BoostActive {
		t.Fatalf("returned user should revert to 50%%: %+v", r)
	}

	// Paused (0%) with custom away share 75% after 600s.
	p2 := &protocol.MachinePolicy{SharePct: intPtr(0), BoostWhenAway: true, AwaySharePct: 75, AwayAfterS: 600}
	if r := ResolveShare(p2, 100); r.EffectiveSharePct != 0 || r.BoostActive {
		t.Fatalf("paused active: %+v", r)
	}
	if r := ResolveShare(p2, 600); r.EffectiveSharePct != 75 || !r.BoostActive {
		t.Fatalf("paused away boost: %+v", r)
	}
}

func TestEffectiveReservesAndHardCapScaling(t *testing.T) {
	t.Parallel()
	// Daybreak: 32768 MB total, 2048 MB survival reserve -> 30720 MB usable, 24 cores.
	p := &protocol.MachinePolicy{SharePct: intPtr(50), BoostWhenAway: true}

	// Active (50%): reserves ~15360 MB and 12 cores; hardCap 8 -> 4.
	if got := EffectiveReserveRAMMB(p, 32768, 2048, 10); got != 15360 {
		t.Fatalf("50%% RAM reserve = %d, want 15360", got)
	}
	if got := EffectiveReserveCPU(p, 24, 10); got != 12 {
		t.Fatalf("50%% CPU reserve = %v, want 12", got)
	}
	if got := ScaleHardCap(8, 50); got != 4 {
		t.Fatalf("50%% hardCap = %d, want 4", got)
	}

	// Away (boosted to 100%): reserves drop to 0; hardCap 8 -> 8.
	if got := EffectiveReserveRAMMB(p, 32768, 2048, 600); got != 0 {
		t.Fatalf("boosted RAM reserve = %d, want 0", got)
	}
	if got := EffectiveReserveCPU(p, 24, 600); got != 0 {
		t.Fatalf("boosted CPU reserve = %v, want 0", got)
	}
	if got := ScaleHardCap(8, 100); got != 8 {
		t.Fatalf("boosted hardCap = %d, want 8", got)
	}

	// Explicit advanced override takes precedence when stricter than share reserve.
	pOverride := &protocol.MachinePolicy{SharePct: intPtr(75), MinFreeRAMMB: 20000}
	if got := EffectiveReserveRAMMB(pOverride, 32768, 2048, 10); got != 20000 {
		t.Fatalf("explicit override RAM reserve = %d, want 20000", got)
	}

	// Paused (0%) scales hardCap to 0.
	if got := ScaleHardCap(8, 0); got != 0 {
		t.Fatalf("0%% hardCap = %d, want 0", got)
	}
}
