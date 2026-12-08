package controller

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	return repo
}

func waitForWorkerOnline(t *testing.T, svc *FleetService, workerID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fs, err := svc.FleetStatus(context.Background())
		if err == nil {
			for _, w := range fs.Workers {
				if w.ID == workerID && w.Status == store.WorkerOnline {
					return
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("worker %s did not come online in time", workerID)
}

// waitForAccountDefaultModel waits until the worker's capabilities report a
// default model for the agent's default account.
func waitForAccountDefaultModel(t *testing.T, svc *FleetService, workerID, agent string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if a, ok := svc.hub.lookupAccount(context.Background(), workerID, agent, ""); ok && a.DefaultModel != "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("worker %s never reported a default model for %s", workerID, agent)
}

func TestEndToEndMCPDispatchGitDiffAndAuth(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "syre.db")
	st, err := sqlitetest.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.RecoveryKey = "admin-tok-456"
	cfg.EnableMCPHTTP = true

	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// 1. Auth checks: unauthorized REST and MCP rejected.
	resp, err := http.Get(ts.URL + "/api/fleet")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauth /api/fleet, got %v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Browser login flow sets cookie.
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", strings.NewReader(`{"token":"admin-tok-456"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil || loginResp.StatusCode != http.StatusOK || len(loginResp.Cookies()) == 0 {
		t.Fatalf("expected 200 + session cookie on login, got status=%d err=%v", loginResp.StatusCode, err)
	}
	_ = loginResp.Body.Close()

	// 2. Start syred worker daemon with mock driver and its machine credential.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = wsURL
	wCfg.Credential = testMachineCredential(t, srv, "worker-e2e-1")
	wCfg.WorkerID = "worker-e2e-1"
	wCfg.Name = "e2e-node"
	wCfg.HostGroup = "homelab-1"
	wCfg.EnableMockDriver = true

	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	daemon.HeartbeatInterval = 500 * time.Millisecond
	daemonDone := make(chan struct{})
	go func() {
		defer close(daemonDone)
		_ = daemon.Run(ctx)
	}()

	waitForWorkerOnline(t, srv.Service(), "worker-e2e-1")

	// 3. Connect an in-memory MCP client to Syre's MCP server and dispatch a task on a git repo.
	mcpSrv := NewMCPServer(srv.Service(), "test")
	cTrans, sTrans := mcp.NewInMemoryTransports()
	mcpSrvSession, err := mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatalf("mcp server connect failed: %v", err)
	}
	defer mcpSrvSession.Close()

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-orch", Version: "1.0"}, nil)
	mcpSession, err := mcpClient.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatalf("mcp client connect failed: %v", err)
	}
	defer mcpSession.Close()

	// Call fleet_status via MCP
	fsRes, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{Name: "fleet_status"})
	if err != nil || fsRes.IsError {
		t.Fatalf("MCP fleet_status failed: %v res=%+v", err, fsRes)
	}

	repo := initTempGitRepo(t)
	dispRes, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "manage_work",
		Arguments: map[string]any{
			"action": "dispatch",
			"items": []map[string]any{{
				"agent":  "mock",
				"repo":   repo,
				"prompt": "TOUCH_FILE=hello.txt STREAM_LINES=3",
			}},
		},
	})
	if err != nil || dispRes.IsError {
		t.Fatalf("MCP manage_work dispatch failed: %v res=%+v", err, dispRes)
	}
	var mwOut struct {
		Action  string           `json:"action"`
		Results []DispatchResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(dispRes.Content[0].(*mcp.TextContent).Text), &mwOut); err != nil || len(mwOut.Results) != 1 {
		t.Fatalf("decode manage_work dispatch result: %v %+v", err, mwOut)
	}
	dispOut := mwOut.Results[0]
	if dispOut.TaskID == "" || dispOut.WorkerID != "worker-e2e-1" {
		t.Fatalf("unexpected dispatch result: %+v", dispOut)
	}

	// Wait for task completion, then inspect(kind="result") via MCP.
	if _, err := srv.Service().GetTaskResult(ctx, dispOut.TaskID, true, 15); err != nil {
		t.Fatalf("wait for task completion: %v", err)
	}
	resCall, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "inspect",
		Arguments: map[string]any{
			"target": dispOut.TaskID,
			"kind":   "result",
		},
	})
	if err != nil || resCall.IsError {
		t.Fatalf("MCP inspect result failed: %v res=%+v", err, resCall)
	}
	var insRes InspectResult
	if err := json.Unmarshal([]byte(resCall.Content[0].(*mcp.TextContent).Text), &insRes); err != nil {
		t.Fatalf("decode inspect result: %v", err)
	}
	var taskRes TaskResult
	if err := json.Unmarshal([]byte(insRes.Text), &taskRes); err != nil {
		t.Fatalf("decode task result: %v", err)
	}
	// The Orchestrator's work for a chat-capable agent runs as an agent chat (SYR-3AZCZ):
	// the result is the agent's reply.
	if taskRes.Status != protocol.TaskStatusCompleted || !strings.Contains(taskRes.Summary, "Mock reply from") {
		t.Fatalf("unexpected task result: %+v", taskRes)
	}

	// A task run (the mock driver) reports its exit and the repo's git diff.
	direct, err := srv.Service().DispatchTask(ctx, DispatchRequest{
		Agent: "mock", RepoPath: repo, Prompt: "TOUCH_FILE=hello.txt STREAM_LINES=3",
		Origin: protocol.TaskOriginDirect, Mode: protocol.TaskModeOneshot,
	})
	if err != nil {
		t.Fatalf("direct dispatch: %v", err)
	}
	taskRes, err = srv.Service().GetTaskResult(ctx, direct.TaskID, true, 15)
	if err != nil {
		t.Fatalf("wait for task completion: %v", err)
	}
	if taskRes.Status != protocol.TaskStatusCompleted || taskRes.ExitCode == nil || *taskRes.ExitCode != 0 {
		t.Fatalf("unexpected task result: %+v", taskRes)
	}
	if !strings.Contains(taskRes.Summary, "Mock agent finished cleanly") {
		t.Fatalf("unexpected summary: %q", taskRes.Summary)
	}
	if taskRes.GitSummary == nil || len(taskRes.GitSummary.DirtyFiles) == 0 {
		t.Fatalf("expected git_summary with dirty hello.txt, got %+v", taskRes.GitSummary)
	}

	cancel()
	<-daemonDone
}

func TestBrowserPtySubscribeInteractiveAndUnsubscribe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "syre.db")
	st, err := sqlitetest.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = wsBase + "/ws/worker"
	wCfg.WorkerID = "worker-pty-1"
	wCfg.EnableMockDriver = true

	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	daemonDone := make(chan struct{})
	go func() {
		defer close(daemonDone)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "worker-pty-1")

	// Dispatch interactive task
	workdir := t.TempDir()
	// A direct dispatch: the Orchestrator's work for a chat-capable agent runs as a chat.
	disp, err := srv.Service().DispatchTask(ctx, DispatchRequest{
		Agent:    "mock",
		RepoPath: workdir,
		Prompt:   "WAIT_INPUT",
		Mode:     protocol.TaskModeInteractive,
		Origin:   protocol.TaskOriginDirect,
	})
	if err != nil {
		t.Fatalf("DispatchTask failed: %v", err)
	}

	// Subscribe once the mock printed its banner and waits for input: the snapshot then
	// holds the banner. Subscribing after a fixed pause raced a slow start under load (the
	// banner came later as live output, never as the snapshot this test waits for).
	waitFor(t, 15*time.Second, "the mock task waiting for input", func() bool {
		tk, err := st.GetTask(ctx, disp.TaskID)
		return err == nil && tk.Status == protocol.TaskStatusWaitingInput
	})

	// Connect browser WebSocket
	bConn, _, err := websocket.Dial(ctx, wsBase+"/ws/client", nil)
	if err != nil {
		t.Fatalf("dial /ws/client failed: %v", err)
	}
	defer bConn.Close(websocket.StatusNormalClosure, "done")

	// Subscribe to task PTY
	subBytes, _ := protocol.NewEnvelope(protocol.MsgPtySubscribe, "", protocol.PtySubscribePayload{TaskID: disp.TaskID})
	if err := bConn.Write(ctx, websocket.MessageText, subBytes); err != nil {
		t.Fatalf("write pty.subscribe failed: %v", err)
	}

	// Expect binary 0x04 snapshot frame (with line numbers)
	gotSnapshot := false
	readDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(readDeadline) && !gotSnapshot {
		rCtx, rCancel := context.WithDeadline(ctx, readDeadline)
		mt, data, err := bConn.Read(rCtx)
		rCancel()
		if err != nil {
			t.Fatalf("browser read failed: %v", err)
		}
		if mt == websocket.MessageBinary {
			ft, tid, payload, err := protocol.DecodeFrame(data)
			// The mock's banner: "[syre-mock]" from sh, "[MOCK:" lines from cmd.exe on Windows.
			if err == nil && ft == protocol.FramePtySnapshotLines && tid == disp.TaskID &&
				(bytes.Contains(payload, []byte("syre-mock")) || bytes.Contains(payload, []byte("[MOCK:"))) {
				gotSnapshot = true
			}
		}
	}
	if !gotSnapshot {
		t.Fatal("did not receive binary 0x04 PTY snapshot")
	}

	// Send interactive 0x03 stdin frame: "exit" and Enter, which a browser terminal sends
	// as CR (a Unix PTY maps it to NL; ConPTY needs it).
	stdinFrame, err := protocol.EncodeFrame(protocol.FramePtyStdin, disp.TaskID, []byte("exit\r"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bConn.Write(ctx, websocket.MessageBinary, stdinFrame); err != nil {
		t.Fatalf("write stdin frame failed: %v", err)
	}

	// Verify task completes cleanly
	res, err := srv.Service().GetTaskResult(ctx, disp.TaskID, true, 10)
	if err != nil || res.Status != protocol.TaskStatusCompleted {
		t.Fatalf("expected completed interactive task, got %+v err=%v", res, err)
	}

	// Unsubscribe cleanly
	unsubBytes, _ := protocol.NewEnvelope(protocol.MsgPtyUnsubscribe, "", protocol.PtyUnsubscribePayload{TaskID: disp.TaskID})
	_ = bConn.Write(ctx, websocket.MessageText, unsubBytes)

	cancel()
	<-daemonDone
}

func TestControllerRestartTaskReadoption(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "syre-restart.db")
	st1, err := sqlitetest.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true

	// Start Controller #1 on a fixed local port so we can restart Controller #2 on the exact same address.
	srv1 := mustNewServer(t, cfg, st1, nil, "test-1")
	defer srv1.Close()
	ts1 := httptest.NewServer(srv1)
	defer ts1.Close()
	addr := ts1.Listener.Addr().String()

	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = "ws://" + addr + "/ws/worker"
	wCfg.WorkerID = "worker-restart-1"
	wCfg.EnableMockDriver = true

	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	daemonDone := make(chan struct{})
	go func() {
		defer close(daemonDone)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv1.Service(), "worker-restart-1")

	// Launch a long-ish interactive task so it stays alive while Controller #1 shuts down.
	// An interactive session of the agent stays a PTY session even though the mock agent
	// runs as a chat on this machine: interactive is never turned into a chat.
	disp, err := srv1.Service().DispatchTask(ctx, DispatchRequest{
		Agent:    "mock",
		RepoPath: t.TempDir(),
		Prompt:   "WAIT_INPUT",
		Mode:     protocol.TaskModeInteractive,
	})
	if err != nil {
		t.Fatalf("DispatchTask failed: %v", err)
	}
	// The worker must be running it before the hub goes: a hub that stops before its
	// task.start is delivered leaves a task no worker knows about.
	waitFor(t, 10*time.Second, "the mock task waiting for input", func() bool {
		tk, err := st1.GetTask(ctx, disp.TaskID)
		return err == nil && tk.Status == protocol.TaskStatusWaitingInput
	})

	// Shut down Controller #1 (closing worker WS cleanly) and close DB #1.
	srv1.Hub().Close()
	ts1.Close()
	_ = st1.Close()

	// Start Controller #2 on the exact same address & SQLite DB.
	st2, err := sqlitetest.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	srv2 := mustNewServer(t, cfg, st2, nil, "test-2")
	defer srv2.Close()
	httpSrv2 := &http.Server{Handler: srv2}
	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("rebind %s failed: %v", addr, err)
	}
	defer ln2.Close()
	go func() { _ = httpSrv2.Serve(ln2) }()
	defer httpSrv2.Close()

	// Wait for worker-restart-1 to reconnect and re-adopt the task!
	waitForWorkerOnline(t, srv2.Service(), "worker-restart-1")

	// Steer the re-adopted task via Controller #2 to prove end-to-end re-adoption works.
	// The worker shows online a moment before its hello's tasks are re-adopted.
	var steerErr error
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, steerErr = srv2.Service().SteerTask(ctx, disp.TaskID, "exit", true); steerErr == nil || time.Now().After(deadline) {
			break
		}
	}
	if steerErr != nil {
		t.Fatalf("SteerTask after restart failed: %v", steerErr)
	}
	res, err := srv2.Service().GetTaskResult(ctx, disp.TaskID, true, 10)
	if err != nil || res.Status != protocol.TaskStatusCompleted {
		t.Fatalf("expected re-adopted task to complete, got %+v err=%v", res, err)
	}

	cancel()
	<-daemonDone
}

type mockLLMProvider struct {
	step int
}

func (m *mockLLMProvider) Name() string { return "mock-llm" }

func (m *mockLLMProvider) Complete(_ context.Context, _, _ string, _ []orchestrator.Message, _ []orchestrator.ToolDef, onDelta func(string)) (orchestrator.Message, error) {
	m.step++
	if m.step == 1 {
		return orchestrator.Message{
			Role: "assistant",
			ToolCalls: []orchestrator.ToolCall{
				{ID: "call_1", Name: "fleet_status", Arguments: jsontext.Value(`{}`)},
			},
		}, nil
	}
	text := "Checked the fleet: ready for tasks."
	if onDelta != nil {
		onDelta(text)
	}
	return orchestrator.Message{Role: "assistant", Content: text}, nil
}

func TestOrchestratorChatToolLoop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "chat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	cfg.Orchestrator.APIKey = "test-key"
	srv := mustNewServer(t, cfg, st, nil, "test")
	defer srv.Close()
	srv.Orchestrator().SetProvider(&mockLLMProvider{})

	var deltas []string
	var toolStatuses []string
	var doneCalled bool

	err = srv.Orchestrator().HandleUserMessage(ctx, "sess-1", "Check the fleet", orchestrator.StreamCallbacks{
		OnDelta: func(_, d string) { deltas = append(deltas, d) },
		OnTool:  func(p protocol.ChatToolPayload) { toolStatuses = append(toolStatuses, p.Name+":"+p.Status) },
		OnDone:  func(_ string, _ int64) { doneCalled = true },
	})
	if err != nil {
		t.Fatalf("HandleUserMessage failed: %v", err)
	}
	if !doneCalled || len(deltas) == 0 || len(toolStatuses) != 2 {
		t.Fatalf("unexpected callbacks: done=%v deltas=%v tools=%v", doneCalled, deltas, toolStatuses)
	}
	msgs, err := st.ListChatMessages(ctx, "sess-1")
	if err != nil || len(msgs) != 4 { // user, assistant(tool_call), tool(result), assistant(final)
		t.Fatalf("expected 4 persisted chat messages, got %d err=%v", len(msgs), err)
	}
}

func TestSettingsPersistenceAndLiveGitRPC(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "settings-git.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// 1. Settings PUT & GET (API key must be masked as bool, never echoed)
	putBody := `{"llm_provider":"anthropic","llm_model":"claude-sonnet-4-20250514","llm_api_key":"sk-ant-secret","terminal_font_size":14,"chat_font_size":17,"notify_desktop":true}`
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings", strings.NewReader(putBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/settings failed: resp=%v err=%v", resp, err)
	}
	var rawBuf bytes.Buffer
	_, _ = rawBuf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(rawBuf.String(), "sk-ant-secret") {
		t.Fatalf("API key leaked in settings response: %s", rawBuf.String())
	}
	var gotSettings settingsResponse
	if err := json.Unmarshal(rawBuf.Bytes(), &gotSettings); err != nil {
		t.Fatal(err)
	}
	if gotSettings.LLMProvider != "anthropic" || !gotSettings.LLMAPIKeySet || gotSettings.TerminalFontSize != 14 || gotSettings.ChatFontSize != 17 || !gotSettings.NotifyDesktop {
		t.Fatalf("unexpected settings response: %+v", gotSettings)
	}

	// 2. Live Git Inspect & Commit over Worker WS RPC
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = wsURL
	wCfg.WorkerID = "w-git-1"
	wCfg.EnableMockDriver = true

	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "w-git-1")

	repo := initTempGitRepo(t)
	// Configure user inside temp repo for commit
	for _, kv := range [][2]string{{"user.name", "Test"}, {"user.email", "test@example.com"}} {
		cmd := exec.Command("git", "-C", repo, "config", kv[0], kv[1])
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config failed: %v %s", err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\nchanged line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	inspResp, err := http.Get(ts.URL + "/api/git/inspect?worker_id=w-git-1&workdir=" + url.QueryEscape(repo))
	if err != nil || inspResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/git/inspect failed: resp=%v err=%v", inspResp, err)
	}
	var insp protocol.GitInspectResult
	if err := json.UnmarshalRead(inspResp.Body, &insp); err != nil {
		t.Fatal(err)
	}
	_ = inspResp.Body.Close()
	if !insp.IsGitRepo || len(insp.Files) != 1 || insp.Files[0].Path != "README.md" || insp.Added < 1 {
		t.Fatalf("unexpected git inspect result: %+v", insp)
	}

	commitPayload, _ := json.Marshal(map[string]any{
		"worker_id": "w-git-1",
		"workdir":   repo,
		"message":   "update readme via RPC",
		"stage_all": true,
	})
	cResp, err := http.Post(ts.URL+"/api/git/commit", "application/json", bytes.NewReader(commitPayload))
	if err != nil || cResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/git/commit failed: resp=%v err=%v", cResp, err)
	}
	var cRes protocol.GitCommitResult
	_ = json.UnmarshalRead(cResp.Body, &cRes)
	_ = cResp.Body.Close()
	if !cRes.OK || cRes.CommitSHA == "" {
		t.Fatalf("expected successful commit RPC, got %+v", cRes)
	}

	cancel()
	<-done
}

func TestRemoteFSListAndDeleteWorkerAPI(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "fs-del.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = wsURL
	wCfg.WorkerID = "w-fs-1"
	wCfg.Name = "fs-node"
	wCfg.EnableMockDriver = true

	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "w-fs-1")

	// Prepare nested directories including a git repo inside a temp root.
	rootDir := t.TempDir()
	alphaRepo := filepath.Join(rootDir, "alpha-repo")
	betaDir := filepath.Join(rootDir, "beta-tools")
	if err := os.MkdirAll(filepath.Join(alphaRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(betaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Browse full directory
	fsResp, err := http.Get(ts.URL + "/api/fs/list?worker_id=w-fs-1&path=" + url.QueryEscape(rootDir))
	if err != nil || fsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/fs/list failed: resp=%v err=%v", fsResp, err)
	}
	var fsRes protocol.FSListResult
	if err := json.UnmarshalRead(fsResp.Body, &fsRes); err != nil {
		t.Fatal(err)
	}
	_ = fsResp.Body.Close()
	if len(fsRes.Entries) != 2 || fsRes.Entries[0].Name != "alpha-repo" || !fsRes.Entries[0].IsGitRepo {
		t.Fatalf("unexpected fs list result: %+v", fsRes)
	}

	// 2. Type-ahead partial path prefix match
	partialPath := filepath.Join(rootDir, "alp")
	taResp, err := http.Get(ts.URL + "/api/fs/list?worker_id=w-fs-1&path=" + url.QueryEscape(partialPath))
	if err != nil || taResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/fs/list type-ahead failed: resp=%v err=%v", taResp, err)
	}
	var taRes protocol.FSListResult
	if err := json.UnmarshalRead(taResp.Body, &taRes); err != nil {
		t.Fatal(err)
	}
	_ = taResp.Body.Close()
	if len(taRes.Entries) != 1 || taRes.Entries[0].Name != "alpha-repo" {
		t.Fatalf("expected single alpha-repo match for partial path, got %+v", taRes)
	}

	// 3. SSH hosts endpoint returns valid JSON array
	sshResp, err := http.Get(ts.URL + "/api/ssh/hosts")
	if err != nil || sshResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/ssh/hosts failed: resp=%v err=%v", sshResp, err)
	}
	_ = sshResp.Body.Close()

	// 4. Delete worker via REST API
	cancel() // stop daemon reconnect loop before deleting so it doesn't immediately re-register
	<-done

	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/workers/w-fs-1", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/workers/w-fs-1 failed: resp=%v err=%v", delResp, err)
	}
	_ = delResp.Body.Close()

	// Confirm worker is gone from /api/fleet
	fleetResp, err := http.Get(ts.URL + "/api/fleet")
	if err != nil || fleetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/fleet failed: %v", err)
	}
	var fleetOut struct {
		Workers []map[string]any `json:"workers"`
	}
	_ = json.UnmarshalRead(fleetResp.Body, &fleetOut)
	_ = fleetResp.Body.Close()
	if len(fleetOut.Workers) != 0 {
		t.Fatalf("expected 0 workers after delete, got %d", len(fleetOut.Workers))
	}
}

func TestTaxonomyAPIAndUnifiedSessionCascade(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "tax-session.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// Connect a localhost-named worker with mock driver
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = wsURL
	wCfg.WorkerID = "w-local-1"
	wCfg.Name = "localhost"
	wCfg.EnableMockDriver = true

	// Only the mock (and shell) drivers, so the agent guess doesn't depend on
	// which agent CLIs happen to be installed on the test host.
	reg := drivers.NewRegistry()
	reg.Register(&drivers.MockDriver{})
	reg.Register(&drivers.ShellDriver{})
	daemon := newTestDaemon(t, wCfg, reg, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "w-local-1")

	// 1. Verify GET /api/projects starts with built-in Default Project
	projsResp, err := http.Get(ts.URL + "/api/projects")
	if err != nil || projsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/projects failed: resp=%v err=%v", projsResp, err)
	}
	var projsOut struct {
		Projects []map[string]any `json:"projects"`
	}
	_ = json.UnmarshalRead(projsResp.Body, &projsOut)
	_ = projsResp.Body.Close()
	if len(projsOut.Projects) != 1 {
		t.Fatalf("expected Default project, got %+v", projsOut)
	}

	// 2. Create Project -> Repo registry entry
	projResp, err := http.Post(ts.URL+"/api/projects", "application/json", strings.NewReader(`{"name":"Platform"}`))
	if err != nil || projResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/projects failed: %v", err)
	}
	var projObj struct {
		ID string `json:"id"`
	}
	_ = json.UnmarshalRead(projResp.Body, &projObj)
	_ = projResp.Body.Close()

	repoDir := t.TempDir()
	repoBody, _ := json.Marshal(map[string]string{
		"name":           "platform-core",
		"remote_url":     "https://github.com/acme/platform-core.git",
		"default_branch": "main",
	})
	repoResp, err := http.Post(ts.URL+"/api/projects/"+projObj.ID+"/repos", "application/json", bytes.NewReader(repoBody))
	if err != nil || repoResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/projects/{id}/repos failed: %v", err)
	}
	var repoObj struct {
		ID string `json:"id"`
	}
	_ = json.UnmarshalRead(repoResp.Body, &repoObj)
	_ = repoResp.Body.Close()

	// 3. Session defaults cascade: localhost machine; the model comes from the
	// agent's reported capabilities (never a guess). Capabilities arrive
	// asynchronously after registration, so wait for them first.
	waitForAccountDefaultModel(t, srv.Service(), "w-local-1", "mock")
	defResp, err := http.Get(ts.URL + "/api/sessions/defaults")
	if err != nil || defResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/sessions/defaults failed: %v", err)
	}
	var defs SessionDefaultsResult
	_ = json.UnmarshalRead(defResp.Body, &defs)
	_ = defResp.Body.Close()
	if defs.MachineID != "w-local-1" || defs.MachineSource != "localhost" || defs.Agent != "mock" || defs.Model != "mock-smart" || defs.ModelSource != "capabilities" {
		t.Fatalf("unexpected initial session defaults: %+v", defs)
	}

	// 4. Start a unified Chat Session bound to repo_id with explicit model -> persists as last_used
	sessBody, _ := json.Marshal(map[string]any{
		"session_kind": "chat",
		"origin":       "direct",
		"repo_id":      repoObj.ID,
		"repo_path":    repoDir,
		"agent":        "mock",
		"model":        "claude-sonnet-4-5",
		"mode":         "oneshot",
		"prompt":       "STREAM_LINES=1",
	})
	sessResp, err := http.Post(ts.URL+"/api/tasks", "application/json", bytes.NewReader(sessBody))
	if err != nil || sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/tasks failed: resp=%v err=%v", sessResp, err)
	}
	var disp DispatchResult
	_ = json.UnmarshalRead(sessResp.Body, &disp)
	_ = sessResp.Body.Close()
	if disp.ProjectID != projObj.ID || disp.RepoID != repoObj.ID || disp.Model != "claude-sonnet-4-5" {
		t.Fatalf("unexpected unified session result: %+v", disp)
	}

	// 5. Verify last-used cascade now picks mock + claude-sonnet-4-5
	defResp2, err := http.Get(ts.URL + "/api/sessions/defaults")
	if err != nil || defResp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/sessions/defaults (2) failed: %v", err)
	}
	var defs2 SessionDefaultsResult
	_ = json.UnmarshalRead(defResp2.Body, &defs2)
	_ = defResp2.Body.Close()
	if defs2.Agent != "mock" || defs2.AgentSource != "last_used" || defs2.Model != "claude-sonnet-4-5" || defs2.ModelSource != "last_used" {
		t.Fatalf("expected last_used cascade after session start, got %+v", defs2)
	}

	// 6. Configured default overrides last_used
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings", strings.NewReader(`{"default_agent":"mock","default_model":"gemini-2.5-pro"}`))
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/settings default agent/model failed: %v", err)
	}
	_ = putResp.Body.Close()

	defResp3, _ := http.Get(ts.URL + "/api/sessions/defaults")
	var defs3 SessionDefaultsResult
	_ = json.UnmarshalRead(defResp3.Body, &defs3)
	_ = defResp3.Body.Close()
	if defs3.Agent != "mock" || defs3.AgentSource != "default" || defs3.Model != "gemini-2.5-pro" || defs3.ModelSource != "default" {
		t.Fatalf("expected configured default to override last_used, got %+v", defs3)
	}

	// Deleting built-in default project via REST returns 400
	delDefReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/projects/"+store.DefaultProjectID, nil)
	delDefResp, err := http.DefaultClient.Do(delDefReq)
	if err != nil || delDefResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting default project, got %v err=%v", delDefResp, err)
	}
	_ = delDefResp.Body.Close()

	cancel()
	<-done
}

type capturingLLMProvider struct {
	lastSystem string
	lastCount  int
}

func (p *capturingLLMProvider) Name() string { return "capture-llm" }

func (p *capturingLLMProvider) Complete(_ context.Context, _, system string, msgs []orchestrator.Message, _ []orchestrator.ToolDef, onDelta func(string)) (orchestrator.Message, error) {
	p.lastSystem = system
	p.lastCount = len(msgs)
	text := "Compact snapshot received."
	if onDelta != nil {
		onDelta(text)
	}
	return orchestrator.Message{Role: "assistant", Content: text}, nil
}

func TestMachineFactsCachingDaemonFirstToolsAndOrchestratorMemory(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "facts-mem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// Start worker daemon that ships real MachineFacts on worker.hello
	rootDir := t.TempDir()
	wtDir := gitutil.CheckoutPath(rootDir, "epic-123-cleanup", "app1")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = wsURL
	wCfg.WorkerID = "w-facts-1"
	wCfg.Name = "foo1"
	wCfg.EnableMockDriver = true
	wCfg.AllowedRoots = []string{rootDir}

	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "w-facts-1")

	// 1. Verify cached MachineFacts via GET /api/workers/{id}/facts
	fResp, err := http.Get(ts.URL + "/api/workers/w-facts-1/facts")
	if err != nil || fResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/workers/w-facts-1/facts failed: resp=%v err=%v", fResp, err)
	}
	var fOut struct {
		WorkerID string                 `json:"worker_id"`
		Facts    *protocol.MachineFacts `json:"facts"`
	}
	if err := json.UnmarshalRead(fResp.Body, &fOut); err != nil {
		t.Fatal(err)
	}
	_ = fResp.Body.Close()
	if fOut.Facts == nil || fOut.Facts.CPUCores <= 0 || fOut.Facts.OSName == "" || fOut.Facts.Virtualization == "" {
		t.Fatalf("expected populated cached machine facts, got %+v", fOut.Facts)
	}

	// 2. Deterministic daemon-first scan: ScanTempCheckouts finds epic-123 checkout with 0 agent LLM calls
	scanRes, err := srv.Service().ScanCheckouts(ctx, "", "", "epic-123")
	if err != nil {
		t.Fatalf("ScanTempCheckouts failed: %v", err)
	}
	scanBytes, _ := json.Marshal(scanRes)
	if !strings.Contains(string(scanBytes), "epic-123-cleanup") {
		t.Fatalf("expected deterministic scan to find epic-123-cleanup, got %s", string(scanBytes))
	}

	// 3. Deterministic memory(action=save) + Orchestrator context-window compaction checkpointing
	if _, err := srv.Service().ExecuteTool(ctx, "memory", jsontext.Value(`{"action":"save","scope":"fleet","key":"gcp-box","summary":"foo1 has gcloud logged in"}`)); err != nil {
		t.Fatalf("memory save failed: %v", err)
	}

	// Seed 30 old chat messages so loadBoundedHistory compacts older turns into SQLite thread_checkpoint
	_ = st.CreateChatSession(ctx, store.ChatSession{ID: "sess-compact", Title: "Long Thread"})
	for i := 0; i < 30; i++ {
		_, _ = st.AppendChatMessage(ctx, store.ChatMessage{
			SessionID: "sess-compact",
			Role:      "user",
			Content:   "Earlier fleet instruction about app1",
		})
	}

	capProv := &capturingLLMProvider{}
	srv.Orchestrator().SetProvider(capProv)
	if err := srv.Orchestrator().HandleUserMessage(ctx, "sess-compact", "What do we know about foo1?", orchestrator.StreamCallbacks{}); err != nil {
		t.Fatalf("HandleUserMessage failed: %v", err)
	}
	if capProv.lastCount > 25 {
		t.Fatalf("expected bounded history <= 25 messages, got %d", capProv.lastCount)
	}
	if !strings.Contains(capProv.lastSystem, "foo1") || !strings.Contains(capProv.lastSystem, "foo1 has gcloud logged in") || !strings.Contains(capProv.lastSystem, "Thread Checkpoint") {
		t.Fatalf("expected compact fleet snapshot + memory + thread checkpoint in system prompt, got:\n%s", capProv.lastSystem)
	}

	cancel()
	<-done
}

func TestFanOutQuotasAndExternalSessionTaxonomyMapping(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "wave3.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// Worker 1 has an epic-123 temp worktree; Worker 2 is clean (no-op).
	root1 := t.TempDir()
	root2 := t.TempDir()
	if err := os.MkdirAll(gitutil.CheckoutPath(root1, "epic-123-wt", "app1"), 0o755); err != nil {
		t.Fatal(err)
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	startWorker := func(id, name, root string) chan struct{} {
		wCfg := config.DefaultWorkerConfig()
		wCfg.ControllerURL = wsURL
		wCfg.WorkerID = id
		wCfg.Name = name
		wCfg.EnableMockDriver = true
		wCfg.AllowedRoots = []string{root}
		d := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = d.Run(ctx)
		}()
		waitForWorkerOnline(t, srv.Service(), id)
		return done
	}
	done1 := startWorker("w-match", "box-a", root1)
	done2 := startWorker("w-noop", "box-b", root2)

	// 1. Fleet-wide fan-out deterministically short-circuits w-noop and matches w-match (0 agent LLM calls)
	fanBody := `{"kind":"checkout_cleanup","query":"epic-123","apply":false}`
	fResp, err := http.Post(ts.URL+"/api/fleet/fanout", "application/json", strings.NewReader(fanBody))
	if err != nil || fResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/fleet/fanout failed: resp=%v err=%v", fResp, err)
	}
	var fanOut FanOutResult
	if err := json.UnmarshalRead(fResp.Body, &fanOut); err != nil {
		t.Fatal(err)
	}
	_ = fResp.Body.Close()
	if fanOut.TotalMachines != 2 || fanOut.NoOpMachines != 1 || fanOut.ActedMachines != 1 || fanOut.TotalMatches != 1 {
		t.Fatalf("unexpected fanout result: %+v", fanOut)
	}

	// 2. Subscription-first quotas upsert & retrieval via /api/usage
	qBody := `{"quotas":[{"provider":"codex","label":"Codex","window_label":"5h","used_percent":21},{"provider":"agy","label":"Antigravity","window_label":"8h","used_percent":15}]}`
	qResp, err := http.Post(ts.URL+"/api/usage/quotas", "application/json", strings.NewReader(qBody))
	if err != nil || qResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/usage/quotas failed: resp=%v err=%v", qResp, err)
	}
	var usageOut store.UsageSummary
	if err := json.UnmarshalRead(qResp.Body, &usageOut); err != nil {
		t.Fatal(err)
	}
	_ = qResp.Body.Close()
	if len(usageOut.Quotas) != 2 {
		t.Fatalf("expected 2 subscription quotas in usage summary, got %+v", usageOut.Quotas)
	}

	// 3. External SSH-launched sessions record under Default Project with their cwd/branch.
	app1Dir := filepath.Join(root1, "app1")
	srv.Hub().handleExternalSession(ctx, "w-match", protocol.ExternalSessionPayload{
		ExternalID:   "ssh-agy-42",
		Agent:        "agy",
		Cwd:          filepath.Join(app1Dir, "cmd"),
		Branch:       "feat/deploy",
		Status:       "working",
		ChangedFiles: []string{"cmd/main.go"},
		Source:       protocol.ObservedSourceHook,
	})
	mapped, err := externalTask(ctx, st, "w-match", "ssh-agy-42")
	if err != nil || mapped.ProjectID != store.DefaultProjectID || mapped.Branch != "feat/deploy" || mapped.Status != protocol.TaskStatusRunning {
		t.Fatalf("expected external session recorded under Default project, got %+v err=%v", mapped, err)
	}

	srv.Hub().handleExternalSession(ctx, "w-match", protocol.ExternalSessionPayload{
		ExternalID: "ssh-claude-99",
		Agent:      "claude",
		Cwd:        "/tmp/ad-hoc-scratch",
		Status:     "awaiting_decision",
		Source:     protocol.ObservedSourcePassive,
	})
	fallback, err := externalTask(ctx, st, "w-match", "ssh-claude-99")
	if err != nil || fallback.ProjectID != store.DefaultProjectID || fallback.Status != protocol.TaskStatusWaitingInput {
		t.Fatalf("expected unmanaged external session under Default Project, got %+v err=%v", fallback, err)
	}

	cancel()
	<-done1
	<-done2
}

func TestFullControlMCPToolsAndProgressNotifications(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "mcp-full.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	cfg.EnableMCPHTTP = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	srv.Orchestrator().SetProvider(&capturingLLMProvider{})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// Connect via in-memory transport (covers stdio MCP parity)
	mcpSrv := NewMCPServer(srv.Service(), "test", srv.Orchestrator())
	cTrans, sTrans := mcp.NewInMemoryTransports()
	srvSess, err := mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatalf("mcp server connect failed: %v", err)
	}
	defer srvSess.Close()

	var progressMsgs []string
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-mcp-client", Version: "1.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			if req != nil && req.Params != nil {
				progressMsgs = append(progressMsgs, req.Params.Message)
			}
		},
	})
	clientSess, err := mcpClient.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatalf("mcp client connect failed: %v", err)
	}
	defer clientSess.Close()

	// 1. memory (save + recall) + ask_orchestrator
	if res, err := clientSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "memory",
		Arguments: map[string]any{"action": "save", "scope": "fleet", "key": "mcp-note", "summary": "verified via MCP"},
	}); err != nil || res.IsError {
		t.Fatalf("memory save failed: %v res=%+v", err, res)
	}
	memRes, err := clientSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "memory",
		Arguments: map[string]any{"action": "recall", "scope": "fleet"},
	})
	if err != nil || memRes.IsError || !strings.Contains(memRes.Content[0].(*mcp.TextContent).Text, "verified via MCP") {
		t.Fatalf("memory recall failed: %v res=%+v", err, memRes)
	}
	orchRes, err := clientSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ask_orchestrator",
		Arguments: map[string]any{"prompt": "Summarize fleet status"},
	})
	if err != nil || orchRes.IsError || !strings.Contains(orchRes.Content[0].(*mcp.TextContent).Text, "Compact snapshot received.") {
		t.Fatalf("ask_orchestrator failed: %v res=%+v", err, orchRes)
	}

	// 2. Verify Streamable HTTP (/mcp) endpoint responds cleanly to MCP HTTP client
	httpClient := mcp.NewClient(&mcp.Implementation{Name: "http-mcp-client", Version: "1.0"}, nil)
	httpSess, err := httpClient.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("Streamable HTTP /mcp connect failed: %v", err)
	}
	defer httpSess.Close()
	factsRes, err := httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fleet_status",
		Arguments: map[string]any{"detail": "machines"},
	})
	if err != nil || factsRes.IsError {
		t.Fatalf("HTTP /mcp fleet_status machines failed: %v res=%+v", err, factsRes)
	}
}

func TestChatSessionRenameDeleteAndAttachments(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "chat-attach.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// Connect worker daemon so POST /api/attachments routes over worker RPC to OS scratch dir.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = wsURL
	wCfg.WorkerID = "w-att-1"
	wCfg.Name = "localhost"
	wCfg.EnableMockDriver = true

	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "w-att-1")

	// 1. Create -> Rename -> Delete chat session
	createResp, err := http.Post(ts.URL+"/api/chats", "application/json", strings.NewReader(`{"title":"Initial"}`))
	if err != nil || createResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/chats failed: resp=%v err=%v", createResp, err)
	}
	var cs store.ChatSession
	_ = json.UnmarshalRead(createResp.Body, &cs)
	_ = createResp.Body.Close()

	patchReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/chats/"+cs.ID, strings.NewReader(`{"title":"Renamed Thread"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil || patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/chats failed: resp=%v err=%v", patchResp, err)
	}
	var renamed store.ChatSession
	_ = json.UnmarshalRead(patchResp.Body, &renamed)
	_ = patchResp.Body.Close()
	if renamed.Title != "Renamed Thread" {
		t.Fatalf("expected Renamed Thread, got %q", renamed.Title)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/chats/"+cs.ID, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/chats failed: resp=%v err=%v", delResp, err)
	}
	_ = delResp.Body.Close()

	// 2. Upload local attachment -> forwarded via MsgFileUpload RPC to syred OS scratch dir
	attachBody := `{"worker_id":"w-att-1","session_id":"sess-1","filename":"trace.log","data_base64":"aGVsbG8gc3lyZQo="}`
	attResp, err := http.Post(ts.URL+"/api/attachments", "application/json", strings.NewReader(attachBody))
	if err != nil || attResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/attachments failed: resp=%v err=%v", attResp, err)
	}
	var attOut struct {
		OK         bool   `json:"ok"`
		WorkerID   string `json:"worker_id"`
		RemotePath string `json:"remote_path"`
		Filename   string `json:"filename"`
		Size       int64  `json:"size"`
	}
	_ = json.UnmarshalRead(attResp.Body, &attOut)
	_ = attResp.Body.Close()
	if !attOut.OK || attOut.WorkerID != "w-att-1" || attOut.RemotePath == "" || attOut.Size != 11 {
		t.Fatalf("unexpected attachment upload response: %+v", attOut)
	}
	content, err := os.ReadFile(attOut.RemotePath)
	if err != nil || string(content) != "hello syre\n" {
		t.Fatalf("expected uploaded file at %q with content, got %q err=%v", attOut.RemotePath, string(content), err)
	}
	_ = os.Remove(attOut.RemotePath)

	cancel()
	<-done
}

func TestDuplicateIdentityAndCleanRemoval(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "dedup-remove.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"

	// 1. Start first syred instance for machine "devbox" with ID "w-devbox-1"
	wCfg1 := config.DefaultWorkerConfig()
	wCfg1.ControllerURL = wsURL
	wCfg1.WorkerID = "w-devbox-1"
	wCfg1.Name = "devbox"
	wCfg1.HostGroup = "devbox"
	wCfg1.Isolation = "host"
	wCfg1.EnableMockDriver = true

	d1Ctx, d1Cancel := context.WithCancel(ctx)
	d1 := newTestDaemon(t, wCfg1, drivers.DefaultRegistry, nil)
	d1Done := make(chan struct{})
	go func() {
		defer close(d1Done)
		_ = d1.Run(d1Ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "w-devbox-1")

	// 2. A second syred with the same identity (same state dir) -> must not add a worker.
	wCfg2 := config.DefaultWorkerConfig()
	wCfg2.ControllerURL = wsURL
	wCfg2.WorkerID = "w-devbox-1"
	wCfg2.Name = "devbox"
	wCfg2.HostGroup = "devbox"
	wCfg2.Isolation = "host"
	wCfg2.EnableMockDriver = true

	d2 := newTestDaemon(t, wCfg2, drivers.DefaultRegistry, nil)
	d2Done := make(chan struct{})
	go func() {
		defer close(d2Done)
		_ = d2.Run(ctx)
	}()

	// d1 is still alive, so the duplicate d2 is turned away with a reconnectable
	// close code (SYR-FWDRN) and d1 must keep running rather than being kicked off.
	select {
	case <-d1Done:
		t.Fatal("a live syred must not be shut down by a duplicate connection")
	case <-time.After(1500 * time.Millisecond):
	}

	// Verify only 1 canonical worker exists in fleet (no redundant duplicate!)
	fs, err := srv.Service().FleetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.Workers) != 1 || fs.Workers[0].ID != "w-devbox-1" || fs.Workers[0].Status != store.WorkerOnline {
		t.Fatalf("expected 1 reconciled online worker w-devbox-1, got %+v", fs.Workers)
	}

	// Once d1 stops, d2's retry takes over the canonical w-devbox-1 identity.
	srv.Hub().mu.RLock()
	d1Conn := srv.Hub().workers["w-devbox-1"]
	srv.Hub().mu.RUnlock()
	d1Cancel()
	<-d1Done
	deadline := time.Now().Add(15 * time.Second)
	for {
		srv.Hub().mu.RLock()
		cur := srv.Hub().workers["w-devbox-1"]
		srv.Hub().mu.RUnlock()
		if cur != nil && cur != d1Conn {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expected d2 to reconnect as w-devbox-1 after d1 stopped")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 3. DELETE /api/workers/<sid> while d2 is actively running -> d2 must exit cleanly and NOT reconnect!
	sid := fs.Workers[0].SID
	if !ids.Valid(ids.Machine, sid) {
		t.Fatalf("worker sid %q is not an m- sid", sid)
	}
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/workers/"+sid, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/workers/%s failed: resp=%v err=%v", sid, delResp, err)
	}
	_ = delResp.Body.Close()

	select {
	case <-d2Done:
	case <-time.After(5 * time.Second):
		t.Fatal("expected removed syred to stop instead of reconnecting")
	}

	fsAfter, err := srv.Service().FleetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(fsAfter.Workers) != 0 {
		t.Fatalf("expected 0 workers after removal, got %+v", fsAfter.Workers)
	}
}

// TestAuditLogEndToEndWithRealWorker drives Take Control and steer over REST
// against a real syred (mock driver) and reads them back from GET /api/audit.
func TestAuditLogEndToEndWithRealWorker(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "syre-audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Hub().Close()

	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg.WorkerID = "worker-audit-1"
	wCfg.EnableMockDriver = true
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	daemonDone := make(chan struct{})
	go func() {
		defer close(daemonDone)
		_ = daemon.Run(ctx)
	}()
	waitForWorkerOnline(t, srv.Service(), "worker-audit-1")

	disp, err := srv.Service().DispatchTask(ctx, DispatchRequest{
		Agent:    "mock",
		RepoPath: t.TempDir(),
		Prompt:   "WAIT_INPUT",
		Mode:     protocol.TaskModeInteractive,
	})
	if err != nil {
		t.Fatalf("DispatchTask failed: %v", err)
	}
	waitFor(t, 10*time.Second, "task running", func() bool {
		tk, err := st.GetTask(ctx, disp.TaskID)
		return err == nil && (tk.Status == protocol.TaskStatusRunning || tk.Status == protocol.TaskStatusWaitingInput)
	})

	post := func(path, body string) {
		t.Helper()
		resp := doReq(t, http.MethodPost, ts.URL+path, strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s: %d", path, resp.StatusCode)
		}
	}
	post("/api/tasks/"+disp.TaskID+"/control", `{"enabled":true}`)
	post("/api/tasks/"+disp.TaskID+"/steer", `{"input_text":"exit"}`)
	res, err := srv.Service().GetTaskResult(ctx, disp.TaskID, true, 10)
	if err != nil || res.Status != protocol.TaskStatusCompleted {
		t.Fatalf("expected task to complete, got %+v err=%v", res, err)
	}

	resp := doReq(t, http.MethodGet, ts.URL+"/api/audit?task_id="+disp.TaskID, nil, nil)
	var out AuditListResponse
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, ev := range out.Events {
		if ev.User != "local" || ev.WorkerID != "worker-audit-1" {
			t.Fatalf("audit event %+v: want user local on worker-audit-1", ev)
		}
		actions = append(actions, ev.Action)
	}
	if strings.Join(actions, ",") != AuditSteer+","+AuditTakeControl {
		t.Fatalf("audit actions (newest first) = %v", actions)
	}

	cancel()
	<-daemonDone
}

// externalTask finds the task recorded for a worker's discovered session.
func externalTask(ctx context.Context, st *sqlite.SQLiteStore, workerID, externalID string) (store.Task, error) {
	tasks, err := st.ListTasks(ctx, "", workerID, 0)
	if err != nil {
		return store.Task{}, err
	}
	for _, t := range tasks {
		if t.ExternalID == externalID {
			if !ids.IsUUIDv7(t.ID) || !ids.Valid(ids.Task, t.SID) {
				return t, fmt.Errorf("external task id %q / sid %q: want a UUIDv7 and a t- sid", t.ID, t.SID)
			}
			return t, nil
		}
	}
	return store.Task{}, store.ErrNotFound
}
