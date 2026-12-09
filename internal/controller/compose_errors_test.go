package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/store"
)

// A failing read is not a missing record: only not-found errors become the runbook
// domain's ErrNotFound.
func TestRunbookAdaptersMapOnlyNotFound(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	machines := coreRunbookMachines{h: th.h}
	if _, err := machines.Machine(context.Background(), "w-missing"); !errors.Is(err, runbook.ErrNotFound) {
		t.Fatalf("missing machine: %v, want runbook.ErrNotFound", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := machines.Machine(ctx, "w-missing")
	if err == nil || errors.Is(err, runbook.ErrNotFound) {
		t.Fatalf("failed read: %v, want an error that is not runbook.ErrNotFound", err)
	}
}

// A system issue without a label or a marker is refused, not a panic or an issue that
// every later filing would be deduplicated against.
func TestFileSystemIssueNeedsLabelAndMarker(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	if _, err := th.h.fileSystemIssue(context.Background(), store.Issue{Title: "x"}, "marker", ""); err == nil {
		t.Fatal("filed a system issue without a label")
	}
	if _, err := th.h.fileSystemIssue(context.Background(), store.Issue{Title: "x", Labels: []string{"incident"}}, " ", ""); err == nil {
		t.Fatal("filed a system issue without a marker")
	}
}
