package controller

import (
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestPatchWorkerShareAndBoostWhenAway(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	facts, _ := json.Marshal(protocol.MachineFacts{RAMTotalMB: 32768, CPUCores: 24, SurvivalReserveMB: 2048}, protocol.JSONOptions)
	w := store.Worker{
		ID: "w-share", Name: "daybreak", OS: "windows", Arch: "amd64",
		Status: store.WorkerOnline, FactsJSON: string(facts), LastSeenAt: time.Now().UTC(),
	}
	if err := cs.st.UpsertWorker(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	idle := int64(15)
	cs.h.workerMetrics["w-share"] = &protocol.WorkerMetrics{
		MemTotalMB: 32768, MemUsedMB: 12000, CPUPercent: 15,
		Load: &protocol.MachineLoad{UserIdleS: &idle},
	}

	pct := 50
	boost := true
	code, raw := cs.api(t, http.MethodPatch, "/api/workers/w-share/share", SharePatchRequest{
		SharePct: &pct, BoostWhenAway: &boost,
	})
	if code != http.StatusOK {
		t.Fatalf("PATCH share = %d: %s", code, raw)
	}
	var resp struct {
		OK     bool                   `json:"ok"`
		Policy protocol.MachinePolicy `json:"policy"`
		Share  policy.ShareResolution `json:"share"`
	}
	if err := json.Unmarshal(raw, &resp, protocol.JSONOptions); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.OK || resp.Share.SharePct != 50 || resp.Share.EffectiveSharePct != 50 || resp.Share.BoostActive {
		t.Fatalf("active user share = %+v", resp.Share)
	}

	// Simulate user stepping away for 6 minutes -> boosts to 100%, expanding RAM headroom.
	away := int64(360)
	cs.h.workerMetrics["w-share"].Load.UserIdleS = &away
	updated, _ := cs.st.GetWorker(t.Context(), "w-share")
	share := cs.h.workerShare(updated)
	if !share.BoostActive || share.EffectiveSharePct != 100 {
		t.Fatalf("away share = %+v", share)
	}
	hrBoosted := cs.h.workerHeadroom(t.Context(), updated)
	if hrBoosted == nil || hrBoosted.PolicyReserveMB != 0 {
		t.Fatalf("boosted headroom = %+v, want PolicyReserveMB=0", hrBoosted)
	}

	// User returns -> reverts to 50%, restoring the 50% policy RAM reserve.
	back := int64(2)
	cs.h.workerMetrics["w-share"].Load.UserIdleS = &back
	hrBack := cs.h.workerHeadroom(t.Context(), updated)
	if hrBack == nil || hrBack.PolicyReserveMB <= 0 || hrBack.RAMMB >= hrBoosted.RAMMB {
		t.Fatalf("returned headroom = %+v (boosted %+v)", hrBack, hrBoosted)
	}
}
