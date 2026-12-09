package controller

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// TestRefreshedCredentialReachesOnlyItsHolders: a rotated lease goes to the machine
// running a task on the subscription and the one with an open chat on it, never to a
// connected machine that isn't running on it, and never carries the refresh token.
func TestRefreshedCredentialReachesOnlyItsHolders(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) { c.NoAuth = true })
	h := srv.hub
	ctx := context.Background()

	bundle := &protocol.CredentialBundle{Files: map[string][]byte{
		".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"tok","refreshToken":"secret-ref"}}`),
	}}
	p, err := h.saveHarvestedSubscription(ctx, "claude-personal", "claude", protocol.SubscriptionAuthOAuthBundle, bundle, nil, true, 2, harvestReplace)
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.saveHarvestedSubscription(ctx, "claude-work", "claude", protocol.SubscriptionAuthOAuthBundle, bundle, nil, true, 2, harvestReplace)
	if err != nil {
		t.Fatal(err)
	}

	conns := map[string]*workerConn{}
	for _, id := range []string{"w-task", "w-chat", "w-idle", "w-other"} {
		if err := h.store.UpsertWorker(ctx, store.Worker{ID: id, Name: id, Status: store.WorkerOnline, Agents: []string{"claude"}}); err != nil {
			t.Fatal(err)
		}
		conns[id] = &workerConn{id: id, sendCh: make(chan wsFrame, 8)}
	}
	h.mu.Lock()
	for id, wc := range conns {
		h.workers[id] = wc
	}
	if h.subscriptionLeases == nil {
		h.subscriptionLeases = map[string]string{}
	}
	h.subscriptionLeases["task:t1"] = p.ID
	h.workerMetrics["w-chat"] = &protocol.WorkerMetrics{OpenChats: []string{"c1"}}
	h.workerMetrics["w-other"] = &protocol.WorkerMetrics{OpenChats: []string{"c2"}}
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		for id := range conns {
			delete(h.workers, id)
		}
		h.mu.Unlock()
	})
	now := time.Now().UTC()
	if err := h.store.CreateTask(ctx, store.Task{ID: "t1", WorkerID: "w-task", Agent: "claude", Workdir: "/work", Prompt: "go", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	for _, cs := range []store.ChatSession{
		{ID: "c1", Backend: store.ChatBackendAgent, WorkerID: "w-chat", Agent: "claude", AccountID: p.ID, Status: protocol.ChatStatusIdle, CreatedAt: now, UpdatedAt: now},
		{ID: "c2", Backend: store.ChatBackendAgent, WorkerID: "w-other", Agent: "claude", AccountID: other.ID, Status: protocol.ChatStatusIdle, CreatedAt: now, UpdatedAt: now},
	} {
		if err := h.store.CreateChatSession(ctx, cs); err != nil {
			t.Fatal(err)
		}
	}

	h.pushRefreshedCredential(ctx, p.ID)

	for id, wc := range conns {
		got := drainRefreshes(t, wc)
		want := id == "w-task" || id == "w-chat"
		if want != (len(got) == 1) {
			t.Fatalf("%s got %d credential.refresh, want holder=%v", id, len(got), want)
		}
		for _, r := range got {
			if r.Lease.SubscriptionID != p.ID {
				t.Fatalf("%s got subscription %s", id, r.Lease.SubscriptionID)
			}
			if strings.Contains(string(r.Lease.Files[".credentials.json"]), "secret-ref") {
				t.Fatalf("%s got the refresh token", id)
			}
		}
	}
}

func drainRefreshes(t *testing.T, wc *workerConn) []protocol.CredentialRefresh {
	t.Helper()
	var out []protocol.CredentialRefresh
	for {
		select {
		case frame := <-wc.sendCh:
			var env protocol.Envelope
			if err := json.Unmarshal(frame.data, &env); err != nil {
				t.Fatal(err)
			}
			if env.Type != protocol.MsgCredentialRefresh {
				continue
			}
			r, err := protocol.DecodePayload[protocol.CredentialRefresh](env)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		default:
			return out
		}
	}
}
