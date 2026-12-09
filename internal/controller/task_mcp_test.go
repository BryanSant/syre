package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A task's MCP server ends with the task: its token stops authorizing, whether the task
// ended through setTaskStatus or behind its back (the reaper's sweep).
func TestTaskMCPEndsWithTheTask(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	for _, id := range []string{"t-mcp-a", "t-mcp-b"} {
		if err := cs.st.CreateTask(ctx, store.Task{ID: id, SID: "s" + id, WorkerID: "w1", Agent: "claude", Status: protocol.TaskStatusRunning}); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := cs.h.ensureTaskMCPServer("w1", "t-mcp-a")
	b, _ := cs.h.ensureTaskMCPServer("w1", "t-mcp-b")
	if _, err := cs.h.setTaskStatus(ctx, "t-mcp-a", protocol.TaskStatusCompleted, "", "", nil, cause.Scheduler); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.st.UpdateTaskStatus(ctx, "t-mcp-b", protocol.TaskStatusCanceled, "", "", nil, cause.Scheduler); err != nil {
		t.Fatal(err)
	}
	cs.h.sweepTaskMCP(ctx)
	for _, srv := range []protocol.AgentMCPServer{a, b} {
		if sess, err := connectChatMCP(t, w.mcpURL(srv), strings.TrimPrefix(srv.Headers["Authorization"], "Bearer ")); err == nil {
			_ = sess.Close()
			t.Fatalf("%s: an ended task's MCP token still connects", srv.URL)
		}
	}
	cs.h.taskMCPMu.Lock()
	n := len(cs.h.taskMCP)
	cs.h.taskMCPMu.Unlock()
	if n != 0 {
		t.Fatalf("%d task MCP servers left", n)
	}
}
