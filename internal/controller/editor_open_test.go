package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/openeditor"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// fakeEditors makes editorID the only installed editor (program /bin/<id>) and records
// what the hub starts.
type fakeEditors struct {
	mu      sync.Mutex
	started [][]string
}

func useFakeEditor(t *testing.T, srv *Server, editorID string) *fakeEditors {
	t.Helper()
	e, ok := openeditor.EditorByID(editorID)
	if !ok {
		t.Fatalf("no editor %s", editorID)
	}
	f := &fakeEditors{}
	srv.editorDetect = func() []openeditor.Installed { return []openeditor.Installed{{Editor: e, Program: "/bin/" + editorID}} }
	srv.editorStart = func(argv []string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.started = append(f.started, argv)
		return nil
	}
	return f
}

func (f *fakeEditors) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

func (f *fakeEditors) last() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.started) == 0 {
		return nil
	}
	return f.started[len(f.started)-1]
}

// editorCall sends method path with body, optionally as a request relayed by a proxy.
func (cs *chatServer) editorCall(t *testing.T, method, path string, body any, relayed bool) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		b, _ := json.Marshal(body)
		buf.Write(b)
	}
	req, _ := http.NewRequest(method, cs.ts.URL+path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if relayed {
		req.Header.Set("X-Forwarded-For", "100.64.0.9")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, out.String()
}

func TestOpenInEditorSessionFile(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	ed := useFakeEditor(t, cs.srv, "sublime")
	count := ed.count

	info := testWorkerInfo("w1", "box")
	info.Hostname = "hub-host" // the hub's own machine (newChatServer's hub hostname)
	fw := cs.connectWorker(t, info, nil, "w1")
	chat := store.ChatSession{ID: "c-ed", Title: "ed", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "claude", Status: protocol.ChatStatusIdle, Cwd: "/work/repo"}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	base := "/api/chats/" + chat.ID + "/open-in-editor"

	// Available from a loopback browser for a file on a loopback machine.
	if code, raw := cs.editorCall(t, http.MethodGet, base, nil, false); code != 200 || !strings.Contains(raw, `"available":true`) {
		t.Fatalf("probe: %d %s", code, raw)
	}
	// Not from a relayed (Tailscale Serve, proxy) request.
	if code, raw := cs.editorCall(t, http.MethodGet, base, nil, true); code != 200 || !strings.Contains(raw, `"available":false`) {
		t.Fatalf("relayed probe: %d %s", code, raw)
	}

	// The worker's verdict decides, and the path that opens is the one it resolved.
	resolved := "/work/repo/a.go" // as the hub's own machine names it
	if runtime.GOOS == "windows" {
		resolved = `C:\work\repo\a.go`
	}
	reqs := serveOnce(t, fw, protocol.MsgFSRead, func(protocol.FSReadRequest) any {
		return protocol.FSReadResult{Path: resolved, Content: "x", Size: 1}
	})
	code, raw := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "a.go", Line: 9}, false)
	if req := <-reqs; req.Path != "a.go" {
		t.Fatalf("read request: %+v", req)
	}
	if code != 200 || count() != 1 || strings.Join(ed.last(), " ") != "/bin/sublime "+resolved+":9" || !strings.Contains(raw, `"mode":"local"`) || !strings.Contains(raw, `"editor":"Sublime Text"`) {
		t.Fatalf("open: %d %s %q", code, raw, ed.last())
	}

	for _, c := range []struct {
		res  protocol.FSReadResult
		code int
	}{
		{protocol.FSReadResult{Code: protocol.FSReadOutside, Error: "x"}, http.StatusForbidden},
		{protocol.FSReadResult{Code: protocol.FSReadNotFound, Error: "x"}, http.StatusNotFound},
		{protocol.FSReadResult{Code: protocol.FSReadIsDir, Error: "x"}, http.StatusBadRequest},
	} {
		res := c.res
		reqs := serveOnce(t, fw, protocol.MsgFSRead, func(protocol.FSReadRequest) any { return res })
		code, raw := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "/etc/passwd"}, false)
		<-reqs
		if code != c.code {
			t.Fatalf("%+v: %d %s", c.res, code, raw)
		}
	}
	if code, _ := cs.editorCall(t, http.MethodPost, base, editorRequest{}, false); code != http.StatusBadRequest {
		t.Fatalf("no path: %d", code)
	}
	// Off-loopback: refused before the worker is asked.
	if code, _ := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "/work/repo/a.go"}, true); code != http.StatusForbidden {
		t.Fatalf("relayed open: %d", code)
	}
	if code, _ := cs.editorCall(t, http.MethodPost, "/api/chats/nope/open-in-editor", editorRequest{Path: "/x"}, false); code != http.StatusNotFound {
		t.Fatalf("unknown session: %d", code)
	}
	// Offline machine: 503.
	off := store.ChatSession{ID: "c-off2", Title: "off", Backend: store.ChatBackendAgent, WorkerID: "w-gone", Status: protocol.ChatStatusIdle, Cwd: "/x"}
	if err := cs.st.CreateChatSession(ctx, off); err != nil {
		t.Fatal(err)
	}
	if code, _ := cs.editorCall(t, http.MethodPost, "/api/chats/c-off2/open-in-editor", editorRequest{Path: "/x/a"}, false); code != http.StatusServiceUnavailable {
		t.Fatalf("offline: %d", code)
	}
	if n := count(); n != 1 {
		t.Fatalf("%d files were opened, want 1", n)
	}
}

func TestOpenInEditorSavedSession(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	dir := t.TempDir()
	cs.srv.cfgMu.Lock()
	cs.srv.cfg.SessionsDir = dir
	cs.srv.cfgMu.Unlock()
	ed := useFakeEditor(t, cs.srv, "zed")
	if err := os.WriteFile(filepath.Join(dir, "s.md"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "d.md"), 0o700); err != nil {
		t.Fatal(err)
	}

	base := "/api/saved-sessions/"
	if code, raw := cs.editorCall(t, http.MethodGet, base+"s.md/open-in-editor", nil, false); code != 200 || !strings.Contains(raw, `"available":true`) {
		t.Fatalf("probe: %d %s", code, raw)
	}
	if code, raw := cs.editorCall(t, http.MethodGet, base+"s.md/open-in-editor", nil, true); code != 200 || !strings.Contains(raw, `"available":false`) {
		t.Fatalf("relayed probe: %d %s", code, raw)
	}
	if code, raw := cs.editorCall(t, http.MethodPost, base+"s.md/open-in-editor", nil, false); code != 200 || ed.count() != 1 || ed.last()[1] != filepath.Join(dir, "s.md")+":1" {
		t.Fatalf("open: %d %s %q", code, raw, ed.last())
	}
	for _, c := range []struct {
		name    string
		relayed bool
		code    int
	}{
		{"s.md", true, http.StatusForbidden},
		{"missing.md", false, http.StatusNotFound},
		{"d.md", false, http.StatusBadRequest},
		{"..%2Fs.md", false, http.StatusBadRequest},
		{"s.go", false, http.StatusBadRequest},
	} {
		if code, raw := cs.editorCall(t, http.MethodPost, base+c.name+"/open-in-editor", nil, c.relayed); code != c.code {
			t.Fatalf("%s relayed=%v: %d %s", c.name, c.relayed, code, raw)
		}
	}
	if ed.count() != 1 {
		t.Fatalf("opened %q", ed.started)
	}
}

// serveRemoteFile answers fs.read metadata requests and fs.read stream.open pulls over
// the uncompressed bulk channel until the test ends.
func serveRemoteFile(t *testing.T, fw *fakeWorker, path string, data []byte) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case <-done:
				return
			case env := <-fw.frames:
				switch env.Type {
				case protocol.MsgFSRead:
					fw.sendWithID(protocol.MsgFSRead, env.ID, protocol.FSReadResult{
						Path: path, Size: int64(len(data)), Version: "v1", Content: "redacted",
					})
				case protocol.MsgStreamOpen:
					open, _ := protocol.DecodePayload[protocol.StreamOpen](env)
					if open.Kind != protocol.StreamKindFSRead {
						continue
					}
					if open.Version != "" && open.Version != "v1" {
						fw.send(protocol.MsgStreamReady, protocol.StreamReady{ID: open.ID, Code: protocol.FSReadInvalid, Error: "changed"})
						continue
					}
					start := open.Offset
					want := int64(len(data)) - start
					if open.Length > 0 && open.Length < want {
						want = open.Length
					}
					slice := data[start : start+want]
					fw.send(protocol.MsgStreamReady, protocol.StreamReady{
						ID: open.ID, OK: true, Encoding: protocol.TransferEncodingNone, Size: int64(len(slice)), Version: "v1",
					})
					go func(id string, payload []byte) {
						var seq uint64
						for off := 0; off < len(payload); off += protocol.MaxStreamChunk {
							end := min(off+protocol.MaxStreamChunk, len(payload))
							seq++
							var flags byte
							if end == len(payload) {
								flags = protocol.StreamFlagEOF
							}
							frame, _ := protocol.EncodeStreamData(id, seq, flags, payload[off:end])
							fw.sendBulk(frame)
						}
						if len(payload) == 0 {
							frame, _ := protocol.EncodeStreamData(id, 1, protocol.StreamFlagEOF, nil)
							fw.sendBulk(frame)
						}
					}(open.ID, slice)
				}
			}
		}
	}()
}

func TestOpenInEditorRemoteMachine(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	cs.srv.remoteCopyDir = t.TempDir()
	fw := cs.connectWorker(t, testWorkerInfo("w2", "box"), nil, "w2")
	cs.h.mu.Lock()
	cs.h.workers["w2"].loopback = false
	cs.h.workers["w2"].hostname = "box.lan"
	cs.h.mu.Unlock()
	chat := store.ChatSession{ID: "c-rem", Title: "r", Backend: store.ChatBackendAgent, WorkerID: "w2", Agent: "claude", Status: protocol.ChatStatusIdle, Cwd: "/work/repo"}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	base := "/api/chats/" + chat.ID + "/open-in-editor"
	data := bytes.Repeat([]byte("secret=abc\n"), (protocol.MaxStreamChunk*5)/11) // multi-chunk, unredacted
	serveRemoteFile(t, fw, "/work/repo/a b.go", data)

	// The button shows for a browser on the hub's machine, with the file's machine.
	if code, raw := cs.editorCall(t, http.MethodGet, base, nil, false); code != 200 || !strings.Contains(raw, `"available":true`) || !strings.Contains(raw, `"ssh_host":"box.lan"`) || !strings.Contains(raw, `"hub_local":false`) {
		t.Fatalf("probe: %d %s", code, raw)
	}

	// Zed opens it over SSH when the host answers.
	ed := useFakeEditor(t, cs.srv, "zed")
	var probed []string
	var probeMu sync.Mutex
	probeErr := error(nil)
	cs.srv.sshProbeFn = func(_ context.Context, host string) error {
		probeMu.Lock()
		defer probeMu.Unlock()
		probed = append(probed, host)
		return probeErr
	}
	code, raw := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "a b.go", Line: 4}, false)
	if code != 200 || !strings.Contains(raw, `"mode":"remote"`) || strings.Join(ed.last(), " ") != "/bin/zed ssh://box.lan/work/repo/a b.go" {
		t.Fatalf("remote open: %d %s %q", code, raw, ed.last())
	}
	// An unreachable host falls back to a read-only copy, saying why.
	cs.srv.sshProbes.forget()
	probeMu.Lock()
	probeErr = errors.New("Permission denied (publickey).")
	probeMu.Unlock()
	code, raw = cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "a b.go", Line: 4}, false)
	want := filepath.Join(cs.srv.remoteCopyDir, "box", "work", "repo", "a b.go")
	if code != 200 || !strings.Contains(raw, `"mode":"copy"`) || !strings.Contains(raw, "Permission denied") || strings.Join(ed.last(), " ") != "/bin/zed "+want+":4" {
		t.Fatalf("copy: %d %s %q", code, raw, ed.last())
	}
	got, err := os.ReadFile(want)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("copy content: %d bytes, %v", len(got), err)
	}
	if fi, _ := os.Stat(want); runtime.GOOS != "windows" && fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("copy is writable: %v", fi.Mode())
	}
	// Reopening replaces the read-only copy.
	if code, raw := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "a b.go"}, false); code != 200 {
		t.Fatalf("reopen: %d %s", code, raw)
	}
	// An editor without SSH support always copies, and never probes.
	ed = useFakeEditor(t, cs.srv, "sublime")
	probeMu.Lock()
	probed = nil
	probeMu.Unlock()
	code, raw = cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "a b.go", Line: 2}, false)
	if code != 200 || !strings.Contains(raw, `"mode":"copy"`) || !strings.Contains(raw, "can't open files over SSH") || len(probed) != 0 || strings.Join(ed.last(), " ") != "/bin/sublime "+want+":2" {
		t.Fatalf("sublime: %d %s %q %q", code, raw, probed, ed.last())
	}
	// Not for a browser elsewhere.
	if code, _ := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "a b.go"}, true); code != http.StatusForbidden {
		t.Fatalf("relayed: %d", code)
	}
}

func TestRemoteCopyPath(t *testing.T) {
	t.Parallel()
	root := filepath.FromSlash("/cache/remote")
	for _, c := range []struct {
		machine, os, path string
		want              string
	}{
		{"box", "linux", "/home/u/a.go", "/cache/remote/box/home/u/a.go"},
		{"win", "windows", `C:\Users\u\a.go`, "/cache/remote/win/C/Users/u/a.go"},
		{"box", "linux", "/a/../../etc/x", "/cache/remote/box/a/etc/x"},
		{"../evil", "linux", "/a", "/cache/remote/.._evil/a"},
		{"..", "linux", "/a", "/cache/remote/_/a"},
		{"box", "linux", `/a/x:y?.go`, "/cache/remote/box/a/x_y_.go"},
	} {
		got, err := remoteCopyPath(root, c.machine, c.os, c.path)
		if err != nil || got != filepath.FromSlash(c.want) {
			t.Errorf("%s %s %q: %q %v; want %q", c.machine, c.os, c.path, got, err, c.want)
		}
	}
	if _, err := remoteCopyPath(root, "box", "linux", "/"); err == nil {
		t.Error("an empty path was accepted")
	}
}

func TestPruneRemoteCopies(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	old := filepath.Join(root, "box", "old", "a.go")
	fresh := filepath.Join(root, "box", "new.go")
	for _, p := range []string{old, fresh} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	pruneRemoteCopies(root, time.Now())
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old copy kept: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(old)); !os.IsNotExist(err) {
		t.Fatalf("empty folder kept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh copy removed: %v", err)
	}
}

func TestEditorSettings(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	useFakeEditor(t, cs.srv, "zed")
	cs.connectWorker(t, testWorkerInfo("w3", "box"), nil, "w3")

	code, raw := cs.editorCall(t, http.MethodGet, "/api/settings/editor", nil, false)
	if code != 200 || !strings.Contains(raw, `"app":"auto"`) || !strings.Contains(raw, `"local":true`) || !strings.Contains(raw, `{"id":"zed","name":"Zed","remote":true}`) || !strings.Contains(raw, `"name":"Zed"}`) {
		t.Fatalf("get: %d %s", code, raw)
	}
	if !strings.Contains(raw, `"worker_id":"w3"`) {
		t.Fatalf("machines missing: %s", raw)
	}
	// Any browser picks a detected editor or the system default.
	if code, raw := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "system"}, true); code != 200 || !strings.Contains(raw, `"app":"system"`) || !strings.Contains(raw, `"kind":"system"`) {
		t.Fatalf("system: %d %s", code, raw)
	}
	if code, _ := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "nope"}, false); code != http.StatusBadRequest {
		t.Fatalf("unknown app: %d", code)
	}
	// A custom command only from the hub's machine.
	if code, _ := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "custom", "command": "evil {path}"}, true); code != http.StatusForbidden {
		t.Fatalf("relayed custom: %d", code)
	}
	if code, _ := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "zed", "command": "evil {path}"}, true); code != http.StatusForbidden {
		t.Fatalf("relayed command change: %d", code)
	}
	if code, _ := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "custom", "command": ""}, false); code != http.StatusBadRequest {
		t.Fatalf("empty custom: %d", code)
	}
	if code, _ := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "custom", "command": "{path}"}, false); code != http.StatusBadRequest {
		t.Fatalf("placeholder program: %d", code)
	}
	if code, raw := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "custom", "command": "subl {path}:{line}"}, false); code != 200 || !strings.Contains(raw, `"command":"subl {path}:{line}"`) || !strings.Contains(raw, `"kind":"custom"`) {
		t.Fatalf("custom: %d %s", code, raw)
	}
	// Switching away keeps the command for later; a remote browser may switch away.
	if code, raw := cs.editorCall(t, http.MethodPut, "/api/settings/editor", map[string]any{"app": "auto"}, true); code != 200 || !strings.Contains(raw, `"kind":"editor"`) {
		t.Fatalf("auto: %d %s", code, raw)
	}

	// SSH hosts: the hostname by default, an override from the hub's machine only.
	cs.h.mu.Lock()
	cs.h.workers["w3"].hostname = "box.lan"
	cs.h.mu.Unlock()
	if _, raw := cs.editorCall(t, http.MethodGet, "/api/settings/editor", nil, false); !strings.Contains(raw, `"ssh_host":"box.lan","default_ssh_host":"box.lan","override":false`) {
		t.Fatalf("default host: %s", raw)
	}
	if code, _ := cs.editorCall(t, http.MethodPut, "/api/workers/w3/ssh-host", map[string]any{"ssh_host": "me@box"}, true); code != http.StatusForbidden {
		t.Fatalf("relayed host: %d", code)
	}
	for _, bad := range []string{"-oProxyCommand=x", "box:2222", "a b"} {
		if code, _ := cs.editorCall(t, http.MethodPut, "/api/workers/w3/ssh-host", map[string]any{"ssh_host": bad}, false); code != http.StatusBadRequest {
			t.Fatalf("host %q: %d", bad, code)
		}
	}
	if code, raw := cs.editorCall(t, http.MethodPut, "/api/workers/w3/ssh-host", map[string]any{"ssh_host": "me@box"}, false); code != 200 || !strings.Contains(raw, `"ssh_host":"me@box","default_ssh_host":"box.lan","override":true`) {
		t.Fatalf("set host: %d %s", code, raw)
	}
	cs.srv.sshProbeFn = func(_ context.Context, host string) error {
		if host != "me@box" {
			return errors.New("wrong host " + host)
		}
		return errors.New("Connection refused")
	}
	if code, raw := cs.editorCall(t, http.MethodPost, "/api/workers/w3/ssh-test", nil, false); code != 200 || !strings.Contains(raw, `"ok":false`) || !strings.Contains(raw, "Connection refused") {
		t.Fatalf("test: %d %s", code, raw)
	}
	if code, raw := cs.editorCall(t, http.MethodPut, "/api/workers/w3/ssh-host", map[string]any{"ssh_host": ""}, false); code != 200 || !strings.Contains(raw, `"ssh_host":"box.lan"`) {
		t.Fatalf("reset host: %d %s", code, raw)
	}
}
