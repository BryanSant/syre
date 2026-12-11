package controller

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/githost"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/mcprelay"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/coder/websocket"
)

// testHub is a Hub backed by a real SQLite store and served over httptest so
// fake workers and browser clients can talk to it through real WebSockets.
type testHub struct {
	h      *Hub
	st     *sqlite.SQLiteStore
	svc    *FleetService
	ts     *httptest.Server
	dbPath string
	// chatAccounts makes the subscriptions connectWorker provides chat-capable, and the
	// fake workers it connects run chatAgents (empty: every agent they have) as agent
	// chats, as a syred with chat engines for them says in its hello (markChatCapable).
	chatAccounts bool
	chatAgents   []string
	// shutdown stops what serves the hub (nil: the hub alone).
	shutdown func(context.Context) error

	stopOnce sync.Once
}

// mustNewServer is NewServer for tests: it fails the test on a startup error. A config
// without a database path gets one in a temporary directory, so the hub's files
// (signals.db, keys, sessions) never land in the source tree.
func mustNewServer(t testing.TB, cfg config.ControllerConfig, st store.Store, logger *slog.Logger, version string) *Server {
	t.Helper()
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(t.TempDir(), "syre.db")
	}
	if cfg.Git.PollSeconds == 0 {
		// Tests' repos name remotes no one serves: a test that polls opts in (and calls
		// PollRemotes itself).
		cfg.Git.PollSeconds = -1
	}
	srv, err := NewServer(cfg, st, logger, version)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func newTestHub(t *testing.T) *testHub {
	t.Helper()
	return newTestHubAt(t, filepath.Join(t.TempDir(), "hub.db"))
}

func newTestHubAt(t *testing.T, dbPath string) *testHub {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHub(st, nil)
	// The factory domains, as NewServer composes them (no blob store).
	if err := h.compose(composeConfig{gitDir: filepath.Join(filepath.Dir(dbPath), "git"), git: githost.Config{PollInterval: -1}}); err != nil {
		t.Fatal(err)
	}
	// The secret key lives beside the database, as a real hub's does, so a restarted hub
	// (newTestHubAt on the same file) still opens its subscriptions.
	box, err := secrets.Load(filepath.Join(filepath.Dir(dbPath), "hub-secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	h.SetSecretBox(box)
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/worker", func(w http.ResponseWriter, r *http.Request) {
		conn, raw, err := acceptWebSocket(w, r, nil)
		if err != nil {
			return
		}
		h.ServeWorkerConn(withWorkerLoopback(r.Context(), auth.IsLoopbackRemote(r)), conn, raw)
	})
	mux.HandleFunc(protocol.BulkWorkerPath, func(w http.ResponseWriter, r *http.Request) {
		h.HandleWorkerBulkUpgrade(w, r, machineauth.Bound{}, false)
	})
	mux.HandleFunc("/ws/client", func(w http.ResponseWriter, r *http.Request) {
		conn, raw, err := acceptWebSocket(w, r, nil)
		if err != nil {
			return
		}
		h.ServeBrowserConn(r.Context(), conn, raw, "tester")
	})
	th := &testHub{h: h, st: st, svc: NewFleetService(st, h), ts: httptest.NewServer(mux), dbPath: dbPath}
	t.Cleanup(th.stop)
	return th
}

// stop shuts the hub down and closes its store, once (a test that restarts the hub
// stops it before its cleanup does).
func (th *testHub) stop() {
	th.stopOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdown := th.shutdown
		if shutdown == nil {
			shutdown = th.h.Shutdown
		}
		_ = shutdown(ctx)
		th.ts.Close()
		_ = th.st.Close()
	})
}

func (th *testHub) wsURL(path string) string {
	return "ws" + strings.TrimPrefix(th.ts.URL, "http") + path
}

// fakeWorker is a minimal syred stand-in speaking the worker protocol.
type fakeWorker struct {
	t      *testing.T
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	frames chan protocol.Envelope
	// binary are the binary frames the hub sent (blob data of a download), dropped when
	// nothing reads them.
	binary chan []byte
	done   chan struct{}

	mu       sync.Mutex
	closeErr error

	// startRead, when non-nil, holds the reader until closed. A worker that is
	// not reading cannot answer pings, which simulates a half-open connection.
	startRead chan struct{}

	// relay is the worker's per-chat MCP relay (mcpURL starts it); the reader hands it
	// the hub's mcp.* frames.
	relayMu sync.Mutex
	relay   *mcprelay.Local

	// bulk holds the fakeWorker's optional uncompressed bulk WebSocket (opened on demand
	// on MsgBulkDial or sendBulk).
	wsPath    string
	bulkURL   string
	bulkMu    sync.Mutex
	bulkToken string
	bulkReady chan struct{}
	bulkConn  *websocket.Conn
}

func testWorkerInfo(id, name string) protocol.WorkerInfo {
	return protocol.WorkerInfo{
		ID:        id,
		Name:      name,
		HostGroup: name,
		OS:        "linux",
		Arch:      "amd64",
		Isolation: "host",
		Agents:    []string{"mock"},
		Facts:     testMachineFacts(),
	}
}

// withChatAgents returns info with the agents of accts' chat-capable accounts as its
// chat agents, as syred's hello lists the agents it has a chat engine for.
func withChatAgents(info protocol.WorkerInfo, accts ...protocol.AgentAccount) protocol.WorkerInfo {
	for _, a := range accts {
		if a.ChatSupported && !slices.Contains(info.ChatAgents, a.Agent) {
			info.ChatAgents = append(info.ChatAgents, a.Agent)
		}
	}
	return info
}

// testMachineFacts are the facts a fake syred reports in worker.hello (every syred
// reports some): 16 cores and 64 GiB.
func testMachineFacts() *protocol.MachineFacts {
	return &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536}
}

// testHeartbeat is the heartbeat a fake syred sends right after worker.hello, as a real
// one does (Daemon.connect kicks its heartbeat loop): its active tasks and vitals of an
// idle machine, an eighth of its RAM in use, so the hub knows its headroom.
func testHeartbeat(facts *protocol.MachineFacts, active []protocol.ActiveTaskInfo) protocol.WorkerHeartbeatPayload {
	total := uint64(65536)
	if facts != nil && facts.RAMTotalMB > 0 {
		total = facts.RAMTotalMB
	}
	ids := make([]string, 0, len(active))
	for _, a := range active {
		ids = append(ids, a.TaskID)
	}
	return protocol.WorkerHeartbeatPayload{
		ActiveTaskIDs: ids,
		Metrics:       &protocol.WorkerMetrics{CPUPercent: 5, MemUsedMB: total / 8, MemTotalMB: total},
		At:            time.Now().UTC(),
	}
}

// dialWorker connects and sends worker.hello without waiting for registration.
func (th *testHub) dialWorker(t *testing.T, info protocol.WorkerInfo, active []protocol.ActiveTaskInfo) *fakeWorker {
	t.Helper()
	return th.dialWorkerOpts(t, info, active, false)
}

// dialWorkerOpts dials a fake worker; with paused set its reader does not run
// until resumeReading is called.
func (th *testHub) dialWorkerOpts(t *testing.T, info protocol.WorkerInfo, active []protocol.ActiveTaskInfo, paused bool) *fakeWorker {
	t.Helper()
	fw := th.dialPeer(t, "/ws/worker", paused)
	if info.Facts == nil {
		info.Facts = testMachineFacts()
	}
	fw.send(protocol.MsgWorkerHello, protocol.WorkerHelloPayload{Worker: info, ActiveTasks: active})
	fw.send(protocol.MsgWorkerHeartbeat, testHeartbeat(info.Facts, active))
	return fw
}

// dialBrowser connects a fake PWA client to /ws/client.
func (th *testHub) dialBrowser(t *testing.T) *fakeWorker {
	t.Helper()
	before := th.clientCount()
	fw := th.dialPeer(t, "/ws/client", false)
	waitFor(t, 3*time.Second, "browser client to register", func() bool { return th.clientCount() > before })
	return fw
}

func (th *testHub) clientCount() int {
	th.h.mu.RLock()
	defer th.h.mu.RUnlock()
	return len(th.h.clients)
}

// dialPeer opens a WebSocket to path and starts a frame reader.
func (th *testHub) dialPeer(t *testing.T, path string, paused bool) *fakeWorker {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	conn, _, err := websocket.Dial(ctx, th.wsURL(path), nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	conn.SetReadLimit(20 * 1024 * 1024)
	fw := &fakeWorker{
		t:         t,
		conn:      conn,
		ctx:       ctx,
		cancel:    cancel,
		frames:    make(chan protocol.Envelope, 1024),
		binary:    make(chan []byte, 256),
		done:      make(chan struct{}),
		wsPath:    path,
		bulkURL:   protocol.BulkURL(th.wsURL(path)),
		bulkReady: make(chan struct{}),
	}
	if paused {
		fw.startRead = make(chan struct{})
	}
	go func() {
		defer close(fw.done)
		if fw.startRead != nil {
			select {
			case <-fw.startRead:
			case <-ctx.Done():
				return
			}
		}
		for {
			mt, data, err := conn.Read(ctx)
			if err != nil {
				fw.mu.Lock()
				fw.closeErr = err
				fw.mu.Unlock()
				return
			}
			if mt != websocket.MessageText {
				select {
				case fw.binary <- data:
				default:
				}
				continue
			}
			env, err := protocol.DecodeEnvelope(data)
			if err != nil {
				continue
			}
			if env.Type == protocol.MsgBulkReady {
				if p, perr := protocol.DecodePayload[protocol.BulkReadyPayload](env); perr == nil && p.Token != "" {
					fw.bulkMu.Lock()
					first := fw.bulkToken == ""
					fw.bulkToken = p.Token
					fw.bulkMu.Unlock()
					if first {
						close(fw.bulkReady)
					}
				}
				continue
			}
			if env.Type == protocol.MsgBulkDial {
				go func() { _, _ = fw.ensureBulk() }()
				continue
			}
			fw.relayMu.Lock()
			relay := fw.relay
			fw.relayMu.Unlock()
			if relay != nil && relay.Deliver(env) {
				continue
			}
			select {
			case fw.frames <- env:
			default:
			}
		}
	}()
	t.Cleanup(fw.close)
	return fw
}

// connectWorker dials and waits until the hub registers the worker under wantID. Each
// agent it has gets a subscription, read, if it has none
// (provideSubscriptions).
func (th *testHub) connectWorker(t *testing.T, info protocol.WorkerInfo, active []protocol.ActiveTaskInfo, wantID string) *fakeWorker {
	t.Helper()
	th.provideSubscriptions(t, wantID, info.Agents)
	if th.chatAccounts {
		for _, a := range info.Agents {
			if a != "shell" && (len(th.chatAgents) == 0 || slices.Contains(th.chatAgents, a)) && !slices.Contains(info.ChatAgents, a) {
				info.ChatAgents = append(info.ChatAgents, a)
			}
		}
	}
	fw := th.dialWorker(t, info, active)
	waitFor(t, 5*time.Second, "worker "+wantID+" to connect", func() bool { return th.h.IsWorkerConnected(wantID) })
	waitFor(t, 5*time.Second, "worker "+wantID+" vitals", func() bool { return th.h.WorkerMetrics(wantID) != nil })
	// The hello heartbeat is applied to the end (its load is computed last, from the
	// machine's policy as read then): a test that changes the policy next must not race it,
	// or a control-only policy read by that heartbeat leaves the machine's load at 100%
	// memory for the smoothing's release time and holds automatic work.
	waitFor(t, 5*time.Second, "worker "+wantID+" load", func() bool { return th.h.workerLoad(wantID) != nil })
	return fw
}

func (fw *fakeWorker) resumeReading() {
	if fw.startRead != nil {
		close(fw.startRead)
	}
}

func (fw *fakeWorker) send(msgType string, payload any) {
	fw.sendWithID(msgType, "", payload)
}

func (fw *fakeWorker) sendWithID(msgType, id string, payload any) {
	fw.t.Helper()
	raw, err := protocol.NewEnvelope(msgType, id, payload)
	if err != nil {
		fw.t.Fatal(err)
	}
	if err := fw.conn.Write(fw.ctx, websocket.MessageText, raw); err != nil {
		fw.t.Logf("fake worker write %s: %v", msgType, err)
	}
}

// expect returns the next frame of msgType, skipping others, or fails after timeout.
func (fw *fakeWorker) expect(msgType string, timeout time.Duration) protocol.Envelope {
	fw.t.Helper()
	deadline := time.After(waitTimeout(timeout))
	for {
		select {
		case env := <-fw.frames:
			if env.Type == msgType {
				return env
			}
		case <-deadline:
			fw.t.Fatalf("timed out waiting for %s", msgType)
			return protocol.Envelope{}
		}
	}
}

// drain collects frames of msgType arriving within d.
func (fw *fakeWorker) drain(msgType string, d time.Duration) []protocol.Envelope {
	var out []protocol.Envelope
	deadline := time.After(d)
	for {
		select {
		case env := <-fw.frames:
			if env.Type == msgType {
				out = append(out, env)
			}
		case <-deadline:
			return out
		}
	}
}

// waitClosed waits for the hub to close the connection and returns the close status.
func (fw *fakeWorker) waitClosed(timeout time.Duration) websocket.StatusCode {
	fw.t.Helper()
	select {
	case <-fw.done:
	case <-time.After(waitTimeout(timeout)):
		fw.t.Fatal("timed out waiting for hub to close the worker connection")
	}
	fw.mu.Lock()
	defer fw.mu.Unlock()
	return websocket.CloseStatus(fw.closeErr)
}

func (fw *fakeWorker) close() {
	_ = fw.conn.Close(websocket.StatusNormalClosure, "")
	fw.cancel()
}

func startedTaskIDs(t *testing.T, envs []protocol.Envelope) []string {
	t.Helper()
	ids := make([]string, 0, len(envs))
	for _, env := range envs {
		p, err := protocol.DecodePayload[protocol.TaskStartPayload](env)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.TaskID)
	}
	return ids
}

// minWait is the least any wait in these tests allows. The hub, the fake or real syred
// and the rest of the parallel suite share the machine, and a deadline of a few seconds
// fails a loaded machine rather than the code. A wait returns as soon as its condition
// holds, so the floor costs nothing when a test passes; it only delays the report of a
// real failure.
const minWait = 30 * time.Second

// waitTimeout is the time a wait asked for d allows.
func waitTimeout(d time.Duration) time.Duration { return max(d, minWait) }

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout(timeout))
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func mustTask(t *testing.T, st store.Store, id string) store.Task {
	t.Helper()
	task, err := st.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// mcpURL is the URL an agent on this fake worker uses for a relayed MCP server: the
// worker's own loopback relay, which carries requests over this connection as syred
// does.
func (fw *fakeWorker) mcpURL(srv protocol.AgentMCPServer) string {
	fw.t.Helper()
	if !srv.Relay || !strings.HasPrefix(srv.URL, protocol.MCPChatPathPrefix) {
		fw.t.Fatalf("MCP server is not relayed: %+v", srv)
	}
	fw.relayMu.Lock()
	defer fw.relayMu.Unlock()
	if fw.relay == nil {
		fw.relay = mcprelay.NewLocal()
		fw.relay.WaitLink = time.Second
		fw.relay.SetLink(&mcprelay.Link{
			Send: func(msgType string, payload any) bool {
				raw, err := protocol.NewEnvelope(msgType, "", payload)
				if err != nil {
					return false
				}
				return fw.conn.Write(fw.ctx, websocket.MessageText, raw) == nil
			},
			Done: fw.done,
		})
		relay := fw.relay
		fw.t.Cleanup(func() { _ = relay.Close() })
	}
	base, err := fw.relay.Start()
	if err != nil {
		fw.t.Fatal(err)
	}
	return base + srv.URL
}

// ensureBulk opens fw's uncompressed bulk WebSocket on demand (and reads its binary
// frames into fw.binary).
func (fw *fakeWorker) ensureBulk() (*websocket.Conn, error) {
	fw.bulkMu.Lock()
	if fw.bulkConn != nil {
		bc := fw.bulkConn
		fw.bulkMu.Unlock()
		return bc, nil
	}
	fw.bulkMu.Unlock()
	select {
	case <-fw.bulkReady:
	case <-fw.ctx.Done():
		return nil, fw.ctx.Err()
	case <-time.After(5 * time.Second):
		return nil, context.DeadlineExceeded
	}
	fw.bulkMu.Lock()
	if fw.bulkConn != nil {
		bc := fw.bulkConn
		fw.bulkMu.Unlock()
		return bc, nil
	}
	tok := fw.bulkToken
	fw.bulkMu.Unlock()
	bc, _, err := websocket.Dial(fw.ctx, fw.bulkURL, &websocket.DialOptions{
		HTTPHeader:      http.Header{protocol.LinkTokenHeader: []string{tok}},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return nil, err
	}
	bc.SetReadLimit(2 << 20)
	fw.bulkMu.Lock()
	if fw.bulkConn != nil {
		existing := fw.bulkConn
		fw.bulkMu.Unlock()
		_ = bc.CloseNow()
		return existing, nil
	}
	fw.bulkConn = bc
	fw.bulkMu.Unlock()
	go func() {
		defer func() {
			fw.bulkMu.Lock()
			if fw.bulkConn == bc {
				fw.bulkConn = nil
			}
			fw.bulkMu.Unlock()
			_ = bc.CloseNow()
		}()
		for {
			mt, data, err := bc.Read(fw.ctx)
			if err != nil {
				return
			}
			if mt == websocket.MessageBinary {
				select {
				case fw.binary <- data:
				default:
				}
			}
		}
	}()
	return bc, nil
}

func (fw *fakeWorker) sendBulk(frame []byte) {
	fw.t.Helper()
	bc, err := fw.ensureBulk()
	if err != nil {
		fw.t.Fatalf("fakeWorker dial bulk: %v", err)
	}
	if err := bc.Write(fw.ctx, websocket.MessageBinary, frame); err != nil {
		fw.t.Fatalf("fakeWorker bulk write: %v", err)
	}
}
