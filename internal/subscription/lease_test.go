package subscription

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// TestRefreshedCredentialReachesOnlyItsHolders: a rotated lease goes to the machine
// running a task on the subscription and the one with an open chat on it, never to a
// connected machine that isn't running on it, and never carries the refresh token.
func TestRefreshedCredentialReachesOnlyItsHolders(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := context.Background()

	cred := protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthOAuthBundle, RefreshSupported: true, Bundle: &protocol.CredentialBundle{Files: map[string][]byte{
		".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"tok","refreshToken":"secret-ref"}}`),
	}}}
	p, err := r.s.SaveHarvested(ctx, "claude-personal", "claude", cred, 2, HarvestReplace)
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.s.SaveHarvested(ctx, "claude-work", "claude", cred, 2, HarvestReplace)
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"w-task", "w-chat", "w-idle", "w-other"} {
		if err := r.st.UpsertWorker(ctx, store.Worker{ID: id, Name: id, Status: store.WorkerOnline, Agents: []string{"claude"}}); err != nil {
			t.Fatal(err)
		}
	}
	r.s.mu.Lock()
	r.s.leases["task:t1"] = p.ID
	r.s.mu.Unlock()
	r.m.mu.Lock()
	r.m.open = map[string][]string{"w-chat": {"c1"}, "w-other": {"c2"}}
	r.m.mu.Unlock()
	now := time.Now().UTC()
	if err := r.st.CreateTask(ctx, store.Task{ID: "t1", WorkerID: "w-task", Agent: "claude", Workdir: "/work", Prompt: "go", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	for _, cs := range []store.ChatSession{
		{ID: "c1", Backend: store.ChatBackendAgent, WorkerID: "w-chat", Agent: "claude", AccountID: p.ID, Status: protocol.ChatStatusIdle, CreatedAt: now, UpdatedAt: now},
		{ID: "c2", Backend: store.ChatBackendAgent, WorkerID: "w-other", Agent: "claude", AccountID: other.ID, Status: protocol.ChatStatusIdle, CreatedAt: now, UpdatedAt: now},
	} {
		if err := r.st.CreateChatSession(ctx, cs); err != nil {
			t.Fatal(err)
		}
	}
	r.fleet.Take()

	r.s.PushRefreshed(ctx, p.ID)

	got := map[string]int{}
	for _, m := range r.fleet.TakeType(protocol.MsgCredentialRefresh) {
		got[m.Machine]++
		ref := m.Payload.(protocol.CredentialRefresh)
		if ref.Lease.SubscriptionID != p.ID {
			t.Fatalf("%s got subscription %s", m.Machine, ref.Lease.SubscriptionID)
		}
		if strings.Contains(string(ref.Lease.Files[".credentials.json"]), "secret-ref") {
			t.Fatalf("%s got the refresh token", m.Machine)
		}
	}
	for _, id := range []string{"w-task", "w-chat", "w-idle", "w-other"} {
		want := id == "w-task" || id == "w-chat"
		if want != (got[id] == 1) {
			t.Fatalf("%s got %d credential.refresh, want holder=%v", id, got[id], want)
		}
	}
}
