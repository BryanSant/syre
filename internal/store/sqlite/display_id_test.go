package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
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
	if tk.DisplayID != strings.ToUpper(tk.SID) {
		t.Fatalf("created: display %q, sid %q", tk.DisplayID, tk.SID)
	}
	got, _ := st.GetTicket(ctx, tk.ID)
	if got.DisplayID != strings.ToUpper(tk.SID) || got.Ref != nil {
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

func TestTicketSlugAndExternalID(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Auto-derived slug (stop-words stripped, <= 3 words), hyphenless 'i' SID, uppercase display.
	tk1, err := st.CreateTicket(ctx, store.Ticket{
		ProjectID: store.DefaultProjectID,
		Kind:      store.TicketKindBug,
		Title:     "Fix the compiler warnings",
		Priority:  "P1",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ids.Valid(ids.Ticket, tk1.SID) || !strings.HasPrefix(tk1.SID, "i") || strings.Contains(tk1.SID, "-") {
		t.Fatalf("unexpected sid %q", tk1.SID)
	}
	if tk1.Slug != "fix-compiler-warnings" {
		t.Fatalf("derived slug = %q, want fix-compiler-warnings", tk1.Slug)
	}
	if got, want := store.TicketRef(tk1), strings.ToUpper(tk1.SID)+"-fix-compiler-warnings"; got != want {
		t.Fatalf("TicketRef = %q, want %q", got, want)
	}

	// Non-ASCII title falls back cleanly to non-empty slug.
	tkNonASCII, err := st.CreateTicket(ctx, store.Ticket{
		ProjectID: store.DefaultProjectID,
		Kind:      store.TicketKindBug,
		Title:     "!!!",
		Priority:  "P2",
		Status:    store.TicketStatusBacklog,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tkNonASCII.Slug != "bug" {
		t.Fatalf("fallback slug = %q, want bug", tkNonASCII.Slug)
	}

	// Duplicate slug on a different ticket is allowed (uniqueness is on ID, not slug).
	tk2, err := st.CreateTicket(ctx, store.Ticket{
		ProjectID:  store.DefaultProjectID,
		Kind:       store.TicketKindFeature,
		Title:      "Another ticket",
		Slug:       "fix-compiler-warnings",
		ExternalID: "PLAT-1043",
		Priority:   "P2",
		Status:     store.TicketStatusReady,
	})
	if err != nil {
		t.Fatalf("duplicate slug should succeed: %v", err)
	}
	if got, want := store.TicketRef(tk2), "PLAT-1043-fix-compiler-warnings"; got != want {
		t.Fatalf("TicketRef with external_id = %q, want %q", got, want)
	}

	// Duplicate external_id in same project is rejected (case-insensitive).
	_, err = st.CreateTicket(ctx, store.Ticket{
		ProjectID:  store.DefaultProjectID,
		Kind:       store.TicketKindFeature,
		Title:      "Double add",
		ExternalID: "plat-1043",
	})
	if !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("duplicate external_id err = %v, want ErrDuplicate", err)
	}

	// Same external_id in a different project is allowed.
	otherProj := store.Project{Name: "OtherProj"}
	if err := st.CreateProject(ctx, otherProj); err != nil {
		t.Fatal(err)
	}
	projs, _ := st.ListProjects(ctx)
	var otherProjID string
	for _, p := range projs {
		if p.Name == "OtherProj" {
			otherProjID = p.ID
		}
	}
	if _, err := st.CreateTicket(ctx, store.Ticket{
		ProjectID:  otherProjID,
		Kind:       store.TicketKindFeature,
		Title:      "Other project same key",
		ExternalID: "PLAT-1043",
	}); err != nil {
		t.Fatalf("same external_id in other project should succeed: %v", err)
	}

	// Invalid explicit slug is rejected.
	if _, err := st.CreateTicket(ctx, store.Ticket{
		ProjectID: store.DefaultProjectID,
		Kind:      store.TicketKindFeature,
		Title:     "Bad slug",
		Slug:      "one-two-three-four-five",
	}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("over-long slug err = %v, want ErrInvalidWork", err)
	}

	// Mutating slug preserves ID/SID; stale slug references still resolve!
	oldRef := store.TicketRef(tk1)
	tk1.Slug = "warnings-cleanup"
	updated, err := st.UpdateTicket(ctx, tk1)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != tk1.ID || updated.SID != tk1.SID || updated.Slug != "warnings-cleanup" {
		t.Fatalf("updated = %+v", updated)
	}
	for _, q := range []string{tk1.SID, strings.ToUpper(tk1.SID), oldRef, store.TicketRef(updated)} {
		found, err := st.GetTicketByRef(ctx, q)
		if err != nil || found.ID != tk1.ID {
			t.Fatalf("GetTicketByRef(%q) = %v, %v; want %s", q, found.ID, err, tk1.ID)
		}
	}

	// External ID lookup works with exact ID, current slug, or stale slug.
	for _, q := range []string{"PLAT-1043", "plat-1043", "PLAT-1043-fix-compiler-warnings", "PLAT-1043-stale-slug"} {
		found, err := st.GetTicketByRef(ctx, q)
		if err != nil || found.ID != tk2.ID {
			t.Fatalf("GetTicketByRef(%q) = %v, %v; want %s", q, found.ID, err, tk2.ID)
		}
	}
}
