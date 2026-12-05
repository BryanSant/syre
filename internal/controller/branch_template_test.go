package controller

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// Autopilot's branch for a ticket with no bound target (SYR-3XZER): the project's
// template, else the fleet's, else syre/<sid>; the same answer later (the date is the
// ticket's), and bad templates are refused.
func TestTicketBranchFollowsTheTemplates(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	created := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	tk, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: store.DefaultProjectID, Kind: store.TicketKindBug,
		Title: "Crash when the cache is empty", Priority: "P2", Status: store.TicketStatusBacklog, CreatedAt: created})
	if err != nil {
		t.Fatal(err)
	}
	tk, _ = cs.st.GetTicket(ctx, tk.ID)
	if got := cs.h.ticketBranch(ctx, tk); got != "syre/"+tk.SID {
		t.Fatalf("no template: %q", got)
	}

	// The fleet's template, with the tracker's ID once the ticket has one.
	if code, raw := cs.api(t, "PUT", "/api/settings", map[string]any{"branch_template": "{type}/{ref}-{slug}"}); code != 200 || !strings.Contains(string(raw), `"branch_template":"{type}/{ref}-{slug}"`) {
		t.Fatalf("fleet template: %d %s", code, raw)
	}
	// Without an external ID, {ref} is the SID as stored (lower case, like the web UI's
	// preview), not the upper-case display form, and {slug} is the ticket's own slug.
	if got, want := cs.h.ticketBranch(ctx, tk), "bug/"+tk.SID+"-crash-cache-empty"; got != want {
		t.Fatalf("fleet template, no external ID: %q, want %q", got, want)
	}
	tk.Slug = "empty-cache"
	if tk, err = cs.st.UpdateTicket(ctx, tk); err != nil {
		t.Fatal(err)
	}
	if got, want := cs.h.ticketBranch(ctx, tk), "bug/"+tk.SID+"-empty-cache"; got != want {
		t.Fatalf("fleet template, explicit slug: %q, want %q", got, want)
	}
	tk.Slug = "crash-cache-empty"
	if _, err = cs.st.UpdateTicket(ctx, tk); err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutExternalRef(ctx, store.ExternalRef{TicketID: tk.ID, Tracker: "ka", ExternalID: "SYR-A1B23", SyncedAt: time.Now()})
	tk, _ = cs.st.GetTicket(ctx, tk.ID)
	if got := cs.h.ticketBranch(ctx, tk); got != "bug/SYR-A1B23-crash-cache-empty" {
		t.Fatalf("fleet template: %q", got)
	}

	// The project's own template wins, and its date is the ticket's.
	if code, raw := cs.api(t, "PATCH", "/api/projects/"+store.DefaultProjectID, map[string]any{"branch_template": "release/{date}-{sid}"}); code != 200 {
		t.Fatalf("project template: %d %s", code, raw)
	}
	want := "release/2026-11-02-" + tk.SID
	if got := cs.h.ticketBranch(ctx, tk); got != want {
		t.Fatalf("project template: %q, want %q", got, want)
	}
	if got := cs.h.ticketBranch(ctx, tk); got != want {
		t.Fatalf("not stable: %q", got)
	}

	// Unknown substitutions are refused on both.
	if code, _ := cs.api(t, "PATCH", "/api/projects/"+store.DefaultProjectID, map[string]any{"branch_template": "{type}/{nope}"}); code != http.StatusBadRequest {
		t.Fatalf("bad project template: %d", code)
	}
	if code, _ := cs.api(t, "PUT", "/api/settings", map[string]any{"branch_template": "{ref"}); code != http.StatusBadRequest {
		t.Fatalf("bad fleet template: %d", code)
	}
	// Cleared, the fleet's applies again.
	if code, _ := cs.api(t, "PATCH", "/api/projects/"+store.DefaultProjectID, map[string]any{"branch_template": ""}); code != 200 {
		t.Fatal("clear")
	}
	if got := cs.h.ticketBranch(ctx, tk); !strings.HasPrefix(got, "bug/SYR-A1B23-") {
		t.Fatalf("after clearing the project's: %q", got)
	}
}

func TestBranchSlugMatchesTheWebUI(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Project-first New session flow":          "project-first-new",
		"Crash when the cache is empty":           "crash-when-the-cache",
		"Supercalifragilisticexpialidocious word": "supercalifragilisticexpi",
		"":   "",
		"!!": "",
	} {
		if got := branchSlug(in); got != want {
			t.Errorf("branchSlug(%q) = %q, want %q", in, got, want)
		}
	}
}
