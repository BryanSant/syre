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

// An issue reads with the ID people know it by (SYR-0Q9FS): its most recently synced
// external ref's, else its SID; a renamed ref shows on the next read.
func TestIssueDisplayIDFollowsItsPrimaryRef(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Show tracker IDs", Priority: "P2", Status: store.IssueStatusBacklog})
	if err != nil {
		t.Fatal(err)
	}
	if tk.DisplayID != strings.ToUpper(tk.SID) {
		t.Fatalf("created: display %q, sid %q", tk.DisplayID, tk.SID)
	}
	got, _ := st.GetIssue(ctx, tk.ID)
	if got.DisplayID != strings.ToUpper(tk.SID) || got.Ref != nil {
		t.Fatalf("no ref: %+v", got)
	}
	old := time.Now().Add(-time.Hour)
	if err := st.PutExternalRef(ctx, store.ExternalRef{IssueID: tk.ID, Tracker: "jira", ExternalID: "PLAT-1043", URL: "https://jira.example/PLAT-1043", SyncedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutExternalRef(ctx, store.ExternalRef{IssueID: tk.ID, Tracker: "ka", ExternalID: "SYR-A1B23", SyncedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetIssue(ctx, tk.ID)
	if got.DisplayID != "SYR-A1B23" || got.Ref == nil || got.Ref.Tracker != "ka" || got.SID != tk.SID {
		t.Fatalf("most recently synced ref: %+v", got)
	}
	// Renamed in the tracker: the next read has the new ID.
	if err := st.RemoveExternalRef(ctx, tk.ID, "ka", "SYR-A1B23"); err != nil {
		t.Fatal(err)
	}
	if err := st.PutExternalRef(ctx, store.ExternalRef{IssueID: tk.ID, Tracker: "ka", ExternalID: "SYR-ZZ9Q1", SyncedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListIssues(ctx, store.IssueFilter{ProjectID: store.DefaultProjectID})
	if err != nil || len(list) != 1 || list[0].DisplayID != "SYR-ZZ9Q1" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if got := store.IssueDisplayID(list[0]); got != "SYR-ZZ9Q1" {
		t.Fatalf("IssueDisplayID = %q", got)
	}
	// The Jira ref, with its URL, once it is the only one.
	_ = st.RemoveExternalRef(ctx, tk.ID, "ka", "SYR-ZZ9Q1")
	got, _ = st.GetIssue(ctx, tk.ID)
	if got.DisplayID != "PLAT-1043" || got.Ref.URL != "https://jira.example/PLAT-1043" {
		t.Fatalf("jira ref: %+v", got.Ref)
	}
}

func TestIssueSlugAndExternalID(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Auto-derived slug (stop-words stripped, <= 3 words), hyphenless 'i' SID, uppercase display.
	tk1, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: store.DefaultProjectID,
		Kind:      store.IssueKindBug,
		Title:     "Fix the compiler warnings",
		Priority:  "P1",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ids.Valid(ids.Issue, tk1.SID) || !strings.HasPrefix(tk1.SID, "i") || strings.Contains(tk1.SID, "-") {
		t.Fatalf("unexpected sid %q", tk1.SID)
	}
	if tk1.Slug != "fix-compiler-warnings" {
		t.Fatalf("derived slug = %q, want fix-compiler-warnings", tk1.Slug)
	}
	if got, want := store.IssueRef(tk1), strings.ToUpper(tk1.SID)+"-fix-compiler-warnings"; got != want {
		t.Fatalf("IssueRef = %q, want %q", got, want)
	}

	// Non-ASCII title falls back cleanly to non-empty slug.
	tkNonASCII, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: store.DefaultProjectID,
		Kind:      store.IssueKindBug,
		Title:     "!!!",
		Priority:  "P2",
		Status:    store.IssueStatusBacklog,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tkNonASCII.Slug != "bug" {
		t.Fatalf("fallback slug = %q, want bug", tkNonASCII.Slug)
	}

	// Duplicate slug on a different issue is allowed (uniqueness is on ID, not slug).
	tk2, err := st.CreateIssue(ctx, store.Issue{
		ProjectID:  store.DefaultProjectID,
		Kind:       store.IssueKindFeature,
		Title:      "Another issue",
		Slug:       "fix-compiler-warnings",
		ExternalID: "PLAT-1043",
		Priority:   "P2",
		Status:     store.IssueStatusReady,
	})
	if err != nil {
		t.Fatalf("duplicate slug should succeed: %v", err)
	}
	if got, want := store.IssueRef(tk2), "PLAT-1043-fix-compiler-warnings"; got != want {
		t.Fatalf("IssueRef with external_id = %q, want %q", got, want)
	}

	// Duplicate external_id in same project is rejected (case-insensitive).
	_, err = st.CreateIssue(ctx, store.Issue{
		ProjectID:  store.DefaultProjectID,
		Kind:       store.IssueKindFeature,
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
	other, err := st.CreateIssue(ctx, store.Issue{
		ProjectID:  otherProjID,
		Kind:       store.IssueKindFeature,
		Title:      "Other project same key",
		ExternalID: "PLAT-1043",
	})
	if err != nil {
		t.Fatalf("same external_id in other project should succeed: %v", err)
	}
	// Now PLAT-1043 names two issues: lookups by it are ambiguous, never an arbitrary pick.
	for _, q := range []string{"PLAT-1043", "plat-1043-fix-compiler-warnings"} {
		if _, err := st.GetIssueByRef(ctx, q); !errors.Is(err, store.ErrAmbiguousRef) {
			t.Fatalf("GetIssueByRef(%q) with two projects' PLAT-1043: err = %v, want ErrAmbiguousRef", q, err)
		}
	}
	other.ExternalID = "OPS-7"
	if _, err := st.UpdateIssue(ctx, other); err != nil {
		t.Fatal(err)
	}

	// Invalid explicit slug is rejected.
	if _, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: store.DefaultProjectID,
		Kind:      store.IssueKindFeature,
		Title:     "Bad slug",
		Slug:      "one-two-three-four-five",
	}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("over-long slug err = %v, want ErrInvalidWork", err)
	}

	// Mutating slug preserves ID/SID; stale slug references still resolve!
	oldRef := store.IssueRef(tk1)
	tk1.Slug = "warnings-cleanup"
	updated, err := st.UpdateIssue(ctx, tk1)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != tk1.ID || updated.SID != tk1.SID || updated.Slug != "warnings-cleanup" {
		t.Fatalf("updated = %+v", updated)
	}
	for _, q := range []string{tk1.SID, strings.ToUpper(tk1.SID), oldRef, store.IssueRef(updated)} {
		found, err := st.GetIssueByRef(ctx, q)
		if err != nil || found.ID != tk1.ID {
			t.Fatalf("GetIssueByRef(%q) = %v, %v; want %s", q, found.ID, err, tk1.ID)
		}
	}

	// External ID lookup works with exact ID, current slug, or stale slug.
	for _, q := range []string{"PLAT-1043", "plat-1043", "PLAT-1043-fix-compiler-warnings", "PLAT-1043-stale-slug"} {
		found, err := st.GetIssueByRef(ctx, q)
		if err != nil || found.ID != tk2.ID {
			t.Fatalf("GetIssueByRef(%q) = %v, %v; want %s", q, found.ID, err, tk2.ID)
		}
	}
	// An external ID with a non-ASCII letter is found by its own spelling: the ref is
	// folded the way SQLite folds the column (ASCII only).
	tk3, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Umlaut", ExternalID: "ÄRGER-7"})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"ÄRGER-7", "Ärger-7", "ÄRGER-7-some-slug"} {
		found, err := st.GetIssueByRef(ctx, q)
		if err != nil || found.ID != tk3.ID {
			t.Fatalf("GetIssueByRef(%q) = %v, %v; want %s", q, found.ID, err, tk3.ID)
		}
	}
}

// Lookup order: an exact external ID wins over reading the same text as a Syre ID plus a
// slug, and an external ID shaped like another kind's sid (Phabricator's T12345) still
// resolves to its issue.
func TestGetIssueByRefExternalIDsThatLookLikeSIDs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	mk := func(sid, ext, title string) store.Issue {
		t.Helper()
		tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, SID: sid, ExternalID: ext, Title: title})
		if err != nil {
			t.Fatalf("create %q/%q: %v", sid, ext, err)
		}
		return tk
	}
	impact := mk("impact", "", "Measure the impact")
	jira := mk("", "IMPACT-5", "Jira issue in project IMPACT")
	phab := mk("", "T12345", "Phabricator task")
	cases := map[string]string{
		"impact":                impact.ID,
		"IMPACT":                impact.ID,
		"IMPACT-measure-impact": impact.ID, // Syre ID + slug
		"impact-5x":             impact.ID, // Syre ID + stale slug
		"IMPACT-5":              jira.ID,   // exact external ID beats Syre ID + slug "5"
		"impact-5":              jira.ID,
		"IMPACT-5-jira-issue":   jira.ID,
		"T12345":                phab.ID,
		"t12345-phabricator":    phab.ID,
	}
	for q, want := range cases {
		got, err := st.GetIssueByRef(ctx, q)
		if err != nil || got.ID != want {
			t.Errorf("GetIssueByRef(%q) = %s, %v; want %s", q, got.ID, err, want)
		}
		if id, err := st.ResolveID(ctx, ids.Issue, q); err != nil || id != want {
			t.Errorf("ResolveID(issue, %q) = %s, %v; want %s", q, id, err, want)
		}
	}
	for _, q := range []string{"t7qk3m", "-5", "PLAT-9", "PLAT-9-slug"} {
		if _, err := st.GetIssueByRef(ctx, q); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("GetIssueByRef(%q) err = %v, want ErrNotFound", q, err)
		}
	}
}

// external_id is validated, and unique per project case-insensitively on create, on update,
// and when a move carries a child into a project that already uses its external ID.
func TestIssueExternalIDValidationAndUniqueness(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	for _, bad := range []string{"I7QK3M", "i7qk3m", "PLAT 1043", strings.Repeat("X", 65)} {
		if _, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Title: "bad", ExternalID: bad}); !errors.Is(err, store.ErrInvalidWork) {
			t.Errorf("external_id %q: err = %v, want ErrInvalidWork", bad, err)
		}
	}
	a, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Title: "A", ExternalID: " PLAT-1 "})
	if err != nil || a.ExternalID != "PLAT-1" {
		t.Fatalf("create a: %+v %v", a, err)
	}
	b, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Title: "B", ExternalID: "PLAT-2"})
	if err != nil {
		t.Fatal(err)
	}
	b.ExternalID = "plat-1"
	if _, err := st.UpdateIssue(ctx, b); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("update to a taken external_id (other case): err = %v, want ErrDuplicate", err)
	}
	b.ExternalID = ""
	if _, err := st.UpdateIssue(ctx, b); err != nil {
		t.Fatalf("clearing external_id: %v", err)
	}
	// A move whose child collides in the destination project.
	if err := st.CreateProject(ctx, store.Project{Name: "Dest"}); err != nil {
		t.Fatal(err)
	}
	var destID string
	projs, _ := st.ListProjects(ctx)
	for _, p := range projs {
		if p.Name == "Dest" {
			destID = p.ID
		}
	}
	if _, err := st.CreateIssue(ctx, store.Issue{ProjectID: destID, Title: "taken", ExternalID: "OPS-1"}); err != nil {
		t.Fatal(err)
	}
	epic, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindEpic, Title: "Epic"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, ParentID: epic.ID, Title: "child", ExternalID: "ops-1"}); err != nil {
		t.Fatal(err)
	}
	epic.ProjectID = destID
	if _, err := st.UpdateIssue(ctx, epic); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("moving a subtree onto a taken external_id: err = %v, want ErrDuplicate", err)
	}
}
