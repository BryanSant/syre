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
	if a.Nodes[2].Summary != "Playwright" {
		t.Fatalf("server node should get its friendly name: %+v", a.Nodes[2])
	}
	status("awaiting_decision")
	if a, _ = th.h.sessionActivity("task:" + task.ID); a.State != protocol.ActivityAsking || len(a.Nodes) != 3 {
		t.Fatalf("a status report dropped the tree: %+v", a)
	}
}

// A node's command reaches a browser with its secrets redacted, whichever source sent it
// (a process's argv is never redacted on the worker: ownership matches it raw), and its
// summary is read from the redacted command.
func TestSummarizeNodesRedactsCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cmd, want, summary string
	}{
		{"GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123 gh pr list", "GITHUB_TOKEN=… gh pr list", "gh pr list"},
		{"export NPM_TOKEN=s3cr3t && npm publish", "export NPM_TOKEN=… && npm publish", ""},
		{"mysql -u root -phunter2 shop", "mysql -u root -p… shop", ""},
		{"docker login -u me -p hunter2 ghcr.io", "docker login -u me -p … ghcr.io", ""},
		{"psql --password=hunter2 -h db", "psql --password=… -h db", ""},
		{`curl -H "Authorization: Bearer abc.def" https://api.example.com/v1`, "curl -H 'Authorization: …' https://api.example.com/v1", "fetching api.example.com"},
		{"git clone https://me:hunter2@github.com/o/r.git", "git clone https://me:…@github.com/o/r.git", "git clone"},
		{"$env:GITHUB_TOKEN = 'ghp_abcdefghijklmnopqrstuvwxyz0123'; gh auth status", "$env:GITHUB_TOKEN = …; gh auth status", "gh auth status"},
		{"go test ./... -run TestÜnïcode", "go test ./... -run TestÜnïcode", "running tests"},
	}
	for _, tc := range cases {
		got := summarizeNodes([]protocol.ActivityNode{{ID: "s", Kind: protocol.NodeShell, Command: tc.cmd}}, "/w")[0]
		if got.Command != tc.want || got.Summary != tc.summary {
			t.Errorf("summarizeNodes(%q) = %q / %q, want %q / %q", tc.cmd, got.Command, got.Summary, tc.want, tc.summary)
		}
	}
}

// A shell's or server's readable line is ready from the hub: the agent's description,
// else nowline's summary of a recognised shell command, never the command itself.
func TestProcLine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		node protocol.ActivityNode
		want string
	}{
		{"description wins", protocol.ActivityNode{Kind: protocol.NodeShell, Title: "Run E2E suite", Command: "npx playwright test"}, "Run E2E suite"},
		{"recognised command", protocol.ActivityNode{Kind: protocol.NodeShell, Command: "go test ./..."}, "running tests"},
		{"unrecognised command", protocol.ActivityNode{Kind: protocol.NodeShell, Command: "./scripts/release.sh v1"}, ""},
		{"summary equal to the command", protocol.ActivityNode{Kind: protocol.NodeShell, Command: "git status"}, ""},
		{"description equal to the command", protocol.ActivityNode{Kind: protocol.NodeShell, Title: "make e2e", Command: "make e2e"}, "running e2e tests"},
		{"server: unrecognised command", protocol.ActivityNode{Kind: protocol.NodeServer, Command: "npm run dev"}, ""},
		{"server: MCP package", protocol.ActivityNode{Kind: protocol.NodeServer, Command: "npx chrome-devtools-mcp@1.11.0"}, "Chrome DevTools"},
		{"server: scoped MCP package", protocol.ActivityNode{Kind: protocol.NodeServer, Command: "npx @playwright/mcp@latest"}, "Playwright"},
		{"server: bare LSP matches command", protocol.ActivityNode{Kind: protocol.NodeServer, Command: "gopls"}, ""},
		{"server with a description", protocol.ActivityNode{Kind: protocol.NodeServer, Title: "Browser MCP", Command: "npx chrome-devtools-mcp"}, "Browser MCP"},
		{"wrapped in WSL", protocol.ActivityNode{Kind: protocol.NodeShell, Command: "wsl -d Ubuntu -- cargo build"}, "building"},
		{"no command", protocol.ActivityNode{Kind: protocol.NodeShell}, ""},
		{"sub-agent", protocol.ActivityNode{Kind: protocol.NodeSubagent, Title: "Survey code", Command: "go test ./..."}, ""},
		{"nested agent", protocol.ActivityNode{Kind: protocol.NodeAgent, Command: "grok -m grok-4.6"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := summarizeNodes([]protocol.ActivityNode{tc.node}, "/w")[0].Summary; got != tc.want {
				t.Errorf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}
