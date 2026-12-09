package sqlite

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

func TestGuestWorkerRoundTrip(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	wk, err := st.EnsureWorker(ctx, store.Worker{
		ID:             "0195c8a2-0000-7000-8000-000000000101",
		Name:           "winbox-ubuntu",
		HostGroup:      "winbox",
		OS:             "linux",
		Arch:           "amd64",
		Isolation:      "vm",
		Launch:         store.LaunchGuest,
		SSHTarget:      "winbox",
		ParentWorkerID: "0195c8a2-0000-7000-8000-000000000100",
		GuestKind:      "wsl",
		GuestTarget:    "Ubuntu-24.04",
	})
	if err != nil {
		t.Fatalf("EnsureWorker: %v", err)
	}
	got, err := st.GetWorker(ctx, wk.ID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if got.Launch != store.LaunchGuest || got.ParentWorkerID != "0195c8a2-0000-7000-8000-000000000100" ||
		got.GuestKind != "wsl" || got.GuestTarget != "Ubuntu-24.04" || got.SSHTarget != "winbox" {
		t.Fatalf("unexpected guest worker: %+v", got)
	}
}
