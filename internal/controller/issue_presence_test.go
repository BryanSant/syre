package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// Sessions that went quiet long ago leave presence when another session is seen.
func TestIssuePresenceForgetsLongQuietSessions(t *testing.T) {
	p := newIssuePresence()
	p.sessions["old"] = PresenceSession{SessionID: "old", LastSeen: time.Now().UTC().Add(-2 * presenceRetention)}
	p.sessions["recent"] = PresenceSession{SessionID: "recent", LastSeen: time.Now().UTC().Add(-time.Minute)}
	p.Touch(IssueCaller{Actor: "agent/a", SessionID: "new"}, "issue_get", "")
	if _, ok := p.sessions["old"]; ok {
		t.Error("a session quiet for two hours is still held")
	}
	if len(p.sessions) != 2 {
		t.Errorf("sessions = %v, want recent and new", p.sessions)
	}
}

// The progress throttle holds only the entries still inside its window.
func TestProgressThrottleForgetsExpiredEntries(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	tk, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Progress", Status: store.IssueStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	th.h.progressMu.Lock()
	th.h.progressThrottle["gone:agent/x"] = time.Now().UTC().Add(-time.Hour)
	th.h.progressMu.Unlock()
	op := IssueCaller{Actor: "agent/a", IsOperator: true}
	in := IssueCommentIn{ID: tk.ID, Type: store.CommentKindProgress, Body: "step"}
	if _, _, err := th.h.IssueComment(ctx, op, in); err != nil {
		t.Fatal(err)
	}
	if _, _, err := th.h.IssueComment(ctx, op, in); issueErrCode(err) != ErrCodeThrottled {
		t.Fatalf("second progress comment: %v, want throttled", err)
	}
	th.h.progressMu.Lock()
	defer th.h.progressMu.Unlock()
	if _, ok := th.h.progressThrottle["gone:agent/x"]; ok || len(th.h.progressThrottle) != 1 {
		t.Errorf("throttle = %v, want only the live entry", th.h.progressThrottle)
	}
}

// Bus activity renews a session's external leases at most once per leaseRenewEvery.
func TestLeaseRenewalIsDueOncePerInterval(t *testing.T) {
	p := newIssuePresence()
	now := time.Now().UTC()
	if !p.renewDue("s1", now) {
		t.Fatal("first call is not due")
	}
	if p.renewDue("s1", now.Add(leaseRenewEvery/2)) {
		t.Error("due again inside the interval")
	}
	if !p.renewDue("s2", now) {
		t.Error("another session is not due")
	}
	if !p.renewDue("s1", now.Add(leaseRenewEvery)) {
		t.Error("not due after the interval")
	}
}
