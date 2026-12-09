package controller

import (
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

// A guest machine's view says which host it runs on and what it is, which the
// machine detail page shows as "as a wsl guest (Ubuntu-24.04) on host-1".
func TestWorkerViewCarriesGuestPlacement(t *testing.T) {
	w := store.Worker{ID: "g1", Launch: "guest", ParentWorkerID: "host-1", GuestKind: "wsl", GuestTarget: "Ubuntu-24.04"}
	v := toWorkerView(w, 0, nil)
	if v.ParentWorkerID != "host-1" || v.GuestKind != "wsl" || v.GuestTarget != "Ubuntu-24.04" {
		t.Fatalf("guest placement = %q %q %q", v.ParentWorkerID, v.GuestKind, v.GuestTarget)
	}
}
