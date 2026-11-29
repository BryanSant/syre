package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// A ticket reads with the ID people know it by (SYR-0Q9FS): its most recently synced
// external ref's, else its SID; a renamed ref shows on the next read.
func TestTicketDisplayIDFollowsItsPrimaryRef(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	tk, err := st.CreateTicket(ctx, store.Ticket{ProjectID: store.DefaultProjectID, Kind: store.TicketKindFeature, Title: "Show tracker IDs", Priority: "P2", Status: store.TicketStatusBacklog})
	if err != nil {
		t.Fatal(err)
	}
	if tk.DisplayID != tk.SID {
		t.Fatalf("created: display %q, sid %q", tk.DisplayID, tk.SID)
	}
	got, _ := st.GetTicket(ctx, tk.ID)
	if got.DisplayID != tk.SID || got.Ref != nil {
		t.Fatalf("no ref: %+v", got)
	}
	old := time.Now().Add(-time.Hour)
	if err := st.PutExternalRef(ctx, store.ExternalRef{TicketID: tk.ID, Tracker: "jira", ExternalID: "PLAT-1043", URL: "https://jira.example/PLAT-1043", SyncedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutExternalRef(ctx, store.ExternalRef{TicketID: tk.ID, Tracker: "ka", ExternalID: "SYR-A1B23", SyncedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetTicket(ctx, tk.ID)
	if got.DisplayID != "SYR-A1B23" || got.Ref == nil || got.Ref.Tracker != "ka" || got.SID != tk.SID {
		t.Fatalf("most recently synced ref: %+v", got)
	}
	// Renamed in the tracker: the next read has the new ID.
	if err := st.RemoveExternalRef(ctx, tk.ID, "ka", "SYR-A1B23"); err != nil {
		t.Fatal(err)
	}
	if err := st.PutExternalRef(ctx, store.ExternalRef{TicketID: tk.ID, Tracker: "ka", ExternalID: "SYR-ZZ9Q1", SyncedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListTickets(ctx, store.TicketFilter{ProjectID: store.DefaultProjectID})
	if err != nil || len(list) != 1 || list[0].DisplayID != "SYR-ZZ9Q1" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if got := store.TicketDisplayID(list[0]); got != "SYR-ZZ9Q1" {
		t.Fatalf("TicketDisplayID = %q", got)
	}
	// The Jira ref, with its URL, once it is the only one.
	_ = st.RemoveExternalRef(ctx, tk.ID, "ka", "SYR-ZZ9Q1")
	got, _ = st.GetTicket(ctx, tk.ID)
	if got.DisplayID != "PLAT-1043" || got.Ref.URL != "https://jira.example/PLAT-1043" {
		t.Fatalf("jira ref: %+v", got.Ref)
	}
}
