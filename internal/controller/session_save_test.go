package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestSaveChatMarkdownAndOverwrite(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	sessDir := t.TempDir()
	cs.srv.cfgMu.Lock()
	cs.srv.cfg.SessionsDir = sessDir
	cs.srv.cfgMu.Unlock()

	ctx := context.Background()
	started := time.Date(2026, 11, 29, 10, 15, 0, 0, time.UTC)
	ended := time.Date(2026, 11, 29, 10, 42, 30, 0, time.UTC)

	if err := cs.st.UpsertWorker(ctx, store.Worker{ID: "w1", SID: "mbox01", Name: "devbox", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, store.Project{ID: "p1", SID: "psyre1", Name: "syre"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ID: "r1", SID: "rsyre1", ProjectIDs: []string{"p1"}, Name: "syre-repo", RemoteURL: "https://example.com/syre.git"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.st.CreateIssue(ctx, store.Issue{ID: "tk1", SID: "iabc12", ProjectID: "p1", Title: "Session save", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutExternalRef(ctx, store.ExternalRef{
		IssueID:    "tk1",
		Tracker:    "ka",
		ExternalID: "SYR-3HRV2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateTask(ctx, store.Task{
		ID:        "task1",
		SID:       "t11111",
		WorkerID:  "w1",
		ProjectID: "p1",
		RepoID:    "r1",
		IssueID:   "tk1",
		Branch:    "agy/SYR-3HRV2",
		Status:    protocol.TaskStatusRunning,
		CreatedAt: started,
	}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{
		ID:        "chat-1",
		SID:       "cyvp2f",
		Title:     "Save session: Markdown & text!",
		Backend:   store.ChatBackendAgent,
		WorkerID:  "w1",
		Agent:     "claude",
		Model:     "claude-sonnet-4-20250514",
		TaskID:    "task1",
		IssueID:   "tk1",
		Status:    protocol.ChatStatusDone,
		CreatedAt: started,
		UpdatedAt: started.Add(5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	exitFail := 2
	events := []protocol.AgentChatEvent{
		{ChatID: "chat-1", TurnID: "u1", Seq: 1, Kind: protocol.EventUserMessage, Text: "Inspect status and update foo.go", At: started},
		{ChatID: "chat-1", TurnID: "u1", Seq: 2, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{
			ID: "tc1", Name: "Bash", Kind: "execute", Title: "Run: git status", Status: "running",
			Input: `{"command":"git status"}`,
		}, At: started.Add(time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 3, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{
			ID: "tc1", Name: "Bash", Kind: "execute", Title: "Run: git status", Status: "completed",
			Input: `{"command":"git status"}`, Output: "HUGE RAW OUTPUT THAT MUST NOT APPEAR",
		}, At: started.Add(2 * time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 4, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{
			ID: "tc2", Name: "Edit", Kind: "edit", Status: "completed",
			Paths: []string{"internal/foo.go"}, Output: "diff noise",
		}, At: started.Add(3 * time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 5, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{
			ID: "tc3", Name: "Write", Kind: "edit", Status: "completed",
			Input: `{"file_path":"internal/bar.go","content":"package x"}`,
		}, At: started.Add(4 * time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 6, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{
			ID: "tc4", Name: "Edit", Kind: "edit", Status: "completed",
			Paths: []string{"internal/foo.go"}, // duplicate path: must be deduplicated
		}, At: started.Add(5 * time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 7, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{
			ID: "tc5", Name: "Bash", Kind: "execute", Status: "failed", ExitCode: &exitFail,
			Input: `{"command":"go test ./..."}`,
		}, At: started.Add(6 * time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 8, Kind: protocol.EventMessageDelta, MessageID: "m1", Text: "Here is the summary:\n\n", At: started.Add(7 * time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 9, Kind: protocol.EventMessageDelta, MessageID: "m1", Text: "| File | Status |\n| --- | --- |\n| internal/foo.go | updated |\n\n```go\nfunc main() {}\n```", At: started.Add(8 * time.Second)},
		{ChatID: "chat-1", TurnID: "u1", Seq: 10, Kind: protocol.EventTurnEnd, StopReason: "end_turn", At: ended},
	}
	for _, ev := range events {
		raw, _ := json.Marshal(ev)
		if _, err := cs.st.AppendChatEvent(ctx, store.ChatEvent{
			ChatID:    ev.ChatID,
			Seq:       ev.Seq,
			TurnID:    ev.TurnID,
			Kind:      ev.Kind,
			JSON:      string(raw),
			CreatedAt: ev.At,
		}); err != nil {
			t.Fatal(err)
		}
	}

	code, raw := cs.api(t, http.MethodPost, "/api/chats/chat-1/save", nil)
	if code != http.StatusOK {
		t.Fatalf("POST save = %d %s", code, raw)
	}
	var res SaveSessionResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	wantName := "2026-11-29-save-session-markdown-text-cyvp2f.md"
	if res.Filename != wantName {
		t.Fatalf("filename = %q, want %q", res.Filename, wantName)
	}
	if res.Path != filepath.Join(sessDir, wantName) {
		t.Fatalf("path = %q, want %q", res.Path, filepath.Join(sessDir, wantName))
	}
	if res.Updated {
		t.Fatalf("first save updated = true, want false")
	}

	data, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	md := string(data)

	// Header block checks.
	for _, want := range []string{
		"# Save session: Markdown & text!",
		"- **Agent:** claude (claude-sonnet-4-20250514)",
		"- **Project:** syre",
		"- **Issue:** SYR-3HRV2",
		"- **Machine:** devbox",
		"- **Repo:** syre-repo (`agy/SYR-3HRV2`)",
		"- **Started:** 2026-11-29 10:15:00 UTC",
		"- **Ended:** 2026-11-29 10:42:30 UTC",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing header line %q\nfull:\n%s", want, md)
		}
	}

	// Turns, tables, code blocks, one-line tool calls, no tool output.
	for _, want := range []string{
		"## You\n\nInspect status and update foo.go",
		"## Agent",
		"- Ran: git status",
		"- Edited: internal/foo.go",
		"- Edited: internal/bar.go",
		"- Ran: go test ./... (exit 2)",
		"| File | Status |\n| --- | --- |\n| internal/foo.go | updated |",
		"```go\nfunc main() {}\n```",
		"## Files changed\n\n- internal/foo.go\n- internal/bar.go\n",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q\nfull:\n%s", want, md)
		}
	}
	if strings.Contains(md, "HUGE RAW OUTPUT") {
		t.Errorf("markdown must not include tool output")
	}
	// tc1 was emitted twice (running + completed) and must appear only once.
	if strings.Count(md, "- Ran: git status") != 1 {
		t.Errorf("tool call tc1 duplicated: count=%d", strings.Count(md, "- Ran: git status"))
	}

	// Rename the chat and re-save: must rewrite the exact same file and set updated=true.
	if _, err := cs.h.updateChatSettings(ctx, "chat-1", ChatSettingsPatch{Title: ptr("Completely Different Title")}); err != nil {
		t.Fatal(err)
	}
	code2, raw2 := cs.api(t, http.MethodPost, "/api/chats/chat-1/save", nil)
	if code2 != http.StatusOK {
		t.Fatalf("second save = %d %s", code2, raw2)
	}
	var res2 SaveSessionResult
	if err := json.Unmarshal(raw2, &res2); err != nil {
		t.Fatal(err)
	}
	if res2.Filename != wantName || res2.Path != res.Path || !res2.Updated {
		t.Fatalf("second save = %+v, want same path %q with updated=true", res2, res.Path)
	}
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file in sessions dir after overwrite, got %d", len(entries))
	}
	data2, _ := os.ReadFile(res2.Path)
	if !strings.Contains(string(data2), "# Completely Different Title") {
		t.Fatalf("rewritten file did not reflect updated title:\n%s", string(data2))
	}

	// GET /api/saved-sessions/{name} reads the saved file for the file viewer.
	code3, raw3 := cs.api(t, http.MethodGet, "/api/saved-sessions/"+res2.Filename, nil)
	if code3 != http.StatusOK {
		t.Fatalf("GET saved-session = %d %s", code3, raw3)
	}
	var got struct {
		Path      string `json:"path"`
		Content   string `json:"content"`
		Size      int64  `json:"size"`
		Truncated bool   `json:"truncated"`
		Binary    bool   `json:"binary"`
	}
	if err := json.Unmarshal(raw3, &got); err != nil {
		t.Fatal(err)
	}
	if got.Path != res2.Path || got.Content != string(data2) || got.Truncated || got.Binary {
		t.Fatalf("GET saved-session mismatch: path=%q len=%d want=%d", got.Path, len(got.Content), len(data2))
	}

	// Path traversal and invalid names are rejected.
	for _, bad := range []string{"..%2Fsyre.db", "foo.json", ".hidden.md"} {
		if bad == ".hidden.md" {
			// .hidden.md is a valid basename with .md ext, just not found.
			codeBad, _ := cs.api(t, http.MethodGet, "/api/saved-sessions/"+bad, nil)
			if codeBad != http.StatusNotFound {
				t.Fatalf("GET %q = %d, want 404", bad, codeBad)
			}
			continue
		}
		codeBad, _ := cs.api(t, http.MethodGet, "/api/saved-sessions/"+bad, nil)
		if codeBad != http.StatusBadRequest {
			t.Fatalf("GET %q = %d, want 400", bad, codeBad)
		}
	}
}

func TestSaveChatStreams5kEvents(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	sessDir := t.TempDir()
	cs.srv.cfgMu.Lock()
	cs.srv.cfg.SessionsDir = sessDir
	cs.srv.cfgMu.Unlock()

	ctx := context.Background()
	started := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{
		ID:        "c-5k-save",
		SID:       "c5ksav",
		Title:     "Big 5k chat",
		Backend:   store.ChatBackendAgent,
		Agent:     "codex",
		Status:    protocol.ChatStatusDone,
		CreatedAt: started,
		UpdatedAt: started,
	}); err != nil {
		t.Fatal(err)
	}

	const turns = 1700 // 3 events each = 5,100 events (> 10 pages of 500)
	var seq int64
	for i := 0; i < turns; i++ {
		tid := fmt.Sprintf("t-%d", i)
		evs := []protocol.AgentChatEvent{
			{ChatID: "c-5k-save", TurnID: tid, Seq: seq + 1, Kind: protocol.EventUserMessage, Text: fmt.Sprintf("Prompt %d", i)},
			{ChatID: "c-5k-save", TurnID: tid, Seq: seq + 2, Kind: protocol.EventMessage, MessageID: "m-" + tid, Text: fmt.Sprintf("Reply %d", i)},
			{ChatID: "c-5k-save", TurnID: tid, Seq: seq + 3, Kind: protocol.EventTurnEnd, StopReason: "end_turn"},
		}
		for _, ev := range evs {
			b, _ := json.Marshal(ev)
			if _, err := cs.st.AppendChatEvent(ctx, store.ChatEvent{
				ChatID: "c-5k-save", Seq: ev.Seq, TurnID: ev.TurnID, Kind: ev.Kind, JSON: string(b), CreatedAt: started,
			}); err != nil {
				t.Fatal(err)
			}
		}
		seq += 3
	}

	code, raw := cs.api(t, http.MethodPost, "/api/chats/c-5k-save/save", nil)
	if code != http.StatusOK {
		t.Fatalf("POST save 5k = %d %s", code, raw)
	}
	var res SaveSessionResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	md := string(data)
	if !strings.Contains(md, "Prompt 0") || !strings.Contains(md, "Reply 1699") {
		t.Fatalf("saved 5k markdown missing start or end turns (len=%d)", len(md))
	}
	if got := strings.Count(md, "## You\n"); got != turns {
		t.Fatalf("turn count = %d, want %d", got, turns)
	}
}

func TestSaveTerminalScrollbackStripsANSIAndPages(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	sessDir := t.TempDir()
	cs.srv.cfgMu.Lock()
	cs.srv.cfg.SessionsDir = sessDir
	cs.srv.cfgMu.Unlock()

	ctx := context.Background()
	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	started := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	if err := cs.st.CreateTask(ctx, store.Task{
		ID:          "t-term-save",
		SID:         "t7qk3m",
		Title:       "Build & deploy",
		Agent:       "shell",
		SessionKind: "terminal",
		WorkerID:    "w1",
		Status:      protocol.TaskStatusRunning,
		CreatedAt:   started,
	}); err != nil {
		t.Fatal(err)
	}

	// Serve 2 pages of scrollback with ANSI color codes.
	go func() {
		env1 := fw.expect(protocol.MsgPtyScrollback, 3*time.Second)
		fw.sendWithID(protocol.MsgPtyScrollback, env1.ID, protocol.PtyScrollbackResult{
			TaskID:    "t-term-save",
			FirstLine: 0,
			EndLine:   4,
			Line:      0,
			Lines:     []string{"\x1b[32mPASS\x1b[0m pkg/a", "line two\r"},
		})
		env2 := fw.expect(protocol.MsgPtyScrollback, 3*time.Second)
		fw.sendWithID(protocol.MsgPtyScrollback, env2.ID, protocol.PtyScrollbackResult{
			TaskID:    "t-term-save",
			FirstLine: 0,
			EndLine:   4,
			Line:      2,
			Lines:     []string{"\x1b[1;31mFAIL\x1b[0m pkg/b", "done"},
		})
	}()

	code, raw := cs.api(t, http.MethodPost, "/api/tasks/t-term-save/save", nil)
	if code != http.StatusOK {
		t.Fatalf("POST terminal save = %d %s", code, raw)
	}
	var res SaveSessionResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	wantName := "2026-11-29-build-deploy-t7qk3m.txt"
	if res.Filename != wantName || res.Updated {
		t.Fatalf("terminal save result = %+v, want filename %q updated=false", res, wantName)
	}
	data, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	wantText := "PASS pkg/a\nline two\nFAIL pkg/b\ndone\n"
	if string(data) != wantText {
		t.Fatalf("saved terminal text = %q, want %q", string(data), wantText)
	}

	// Re-save overwrites the same .txt file.
	go func() {
		env := fw.expect(protocol.MsgPtyScrollback, 3*time.Second)
		fw.sendWithID(protocol.MsgPtyScrollback, env.ID, protocol.PtyScrollbackResult{
			TaskID: "t-term-save", FirstLine: 0, EndLine: 1, Line: 0, Lines: []string{"updated"},
		})
	}()
	code2, raw2 := cs.api(t, http.MethodPost, "/api/tasks/t-term-save/save", nil)
	if code2 != http.StatusOK {
		t.Fatalf("second terminal save = %d %s", code2, raw2)
	}
	var res2 SaveSessionResult
	_ = json.Unmarshal(raw2, &res2)
	if res2.Filename != wantName || !res2.Updated {
		t.Fatalf("second terminal save = %+v, want updated=true", res2)
	}
	data2, _ := os.ReadFile(res2.Path)
	if string(data2) != "updated\n" {
		t.Fatalf("overwritten terminal text = %q, want %q", string(data2), "updated\n")
	}

	// Machine offline -> 503.
	fw.close()
	waitFor(t, 3*time.Second, "worker offline", func() bool { return !cs.h.IsWorkerConnected("w1") })
	if code3, _ := cs.api(t, http.MethodPost, "/api/tasks/t-term-save/save", nil); code3 != http.StatusServiceUnavailable {
		t.Fatalf("offline terminal save = %d, want 503", code3)
	}
}

// A turn Syre started is a block of its own in the saved Markdown, with its note as what
// started it: two in a row stay two, and neither joins the user's turn before them. A
// note that goes with a prompt is not saved.
func TestSaveChatMarkdownSyreStartedTurns(t *testing.T) {
	t.Parallel()
	evs := []protocol.AgentChatEvent{
		{Kind: protocol.EventUserMessage, TurnID: "t1", Text: "run the tests"},
		{Kind: protocol.EventSyreNote, TurnID: "t1", Text: "[Syre] Since your last turn: paused box"},
		{Kind: protocol.EventMessage, TurnID: "t1", MessageID: "m1", Text: "Started them."},
		// No turn end: the next turn's note alone must close this block.
		{Kind: protocol.EventSyreNote, TurnID: "t2", Text: "[SYRE PULSE | autopilot off | 18:48]\nTrigger: exec finished", StartsTurn: true},
		{Kind: protocol.EventMessage, TurnID: "t2", MessageID: "m2", Text: "The tests passed."},
		{Kind: protocol.EventSyreNote, TurnID: "t3", Text: "[SYRE PULSE | autopilot off | 19:02]\nTrigger: board idle", StartsTurn: true},
		{Kind: protocol.EventMessage, TurnID: "t3", MessageID: "m3", Text: "No action needed."},
		{Kind: protocol.EventTurnEnd, TurnID: "t3"},
	}
	var b strings.Builder
	err := writeChatMarkdown(&b, sessionSaveMeta{Title: "Orchestrator"}, func(yield func(protocol.AgentChatEvent) error) error {
		for _, ev := range evs {
			if err := yield(ev); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	md := b.String()
	want := "## You\n\nrun the tests\n\n" +
		"## Agent\n\nStarted them.\n\n" +
		"## Syre\n\n[SYRE PULSE | autopilot off | 18:48]\nTrigger: exec finished\n\n" +
		"## Agent\n\nThe tests passed.\n\n" +
		"## Syre\n\n[SYRE PULSE | autopilot off | 19:02]\nTrigger: board idle\n\n" +
		"## Agent\n\nNo action needed.\n\n"
	if !strings.HasSuffix(md, want) {
		t.Fatalf("saved turns:\n%s\nwant it to end with:\n%s", md, want)
	}
	if strings.Contains(md, "Since your last turn") {
		t.Fatalf("a note that goes with a prompt was saved:\n%s", md)
	}
}
