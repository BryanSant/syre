package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// An observed session's tree arrives apart from its status (SYR-MVBMN): it lands on its
// activity as syred built it (no node moves: a nested node keeps its parent), with
// readable shell summaries, and the session's next status report keeps it.
func TestObservedSessionTreeStaysOnItsActivity(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")
	status := func(s protocol.ChatStatus) {
		th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
			ExternalID: "s1", Agent: "claude", Cwd: "/w", Status: s, Source: protocol.ObservedSourceTranscript, Activity: protocol.ActivityNew,
		})
	}
	status("working")
	task, err := th.st.GetExternalTask(ctx, "w-obs", "s1")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tree := protocol.ExternalSessionNodes{
		ExternalID: "s1",
		Nodes: []protocol.ActivityNode{
			{ID: "ta", Kind: protocol.NodeSubagent, Title: "Survey code", State: protocol.NodeWorking, StartedAt: now},
			{ID: "pid:41:1", ParentID: "ta", Kind: protocol.NodeShell, Command: "go test ./...", State: protocol.NodeRunning, PID: 41, StartedAt: now, Source: protocol.NodeSourceProcess},
			{ID: "pid:7:1", Kind: protocol.NodeServer, Command: "npx -y @playwright/mcp@latest", State: protocol.NodeRunning, PID: 7},
		},
	}
	raw, err := protocol.NewEnvelope(protocol.MsgExternalSessionNodes, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	th.h.onExternalSessionNodes(ctx, &workerConn{id: "w-obs"}, env)

	a, ok := th.h.sessionActivity("task:" + task.ID)
	if !ok || len(a.Nodes) != 3 || shellsOf(a) != 1 {
		t.Fatalf("tree not on the activity: %+v", a)
	}
	if a.Nodes[1].ParentID != "ta" || a.Nodes[1].Summary != "running tests" {
		t.Fatalf("the sub-agent's shell moved or has wrong summary: %+v", a.Nodes[1])
	}
	if a.Nodes[2].Summary != "" {
		t.Fatalf("server node should not get a synthetic nowline summary: %+v", a.Nodes[2])
	}
	status("awaiting_decision")
	if a, _ = th.h.sessionActivity("task:" + task.ID); a.State != protocol.ActivityAsking || len(a.Nodes) != 3 {
		t.Fatalf("a status report dropped the tree: %+v", a)
	}
}
