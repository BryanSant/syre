package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

type openedFile struct {
	path string
	line int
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
	var mu sync.Mutex
	var opened []openedFile
	cs.srv.openFile = func(path string, line int) error {
		mu.Lock()
		defer mu.Unlock()
		opened = append(opened, openedFile{path, line})
		return nil
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(opened) }

	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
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
	reqs := serveOnce(t, fw, protocol.MsgFSRead, func(protocol.FSReadRequest) any {
		return protocol.FSReadResult{Path: "/work/repo/a.go", Content: "x", Size: 1}
	})
	code, raw := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "a.go", Line: 9}, false)
	if req := <-reqs; req.Path != "a.go" || len(req.Roots) != 1 || req.Roots[0] != "/work/repo" {
		t.Fatalf("read request: %+v", req)
	}
	if code != 200 || count() != 1 || opened[0] != (openedFile{"/work/repo/a.go", 9}) {
		t.Fatalf("open: %d %s %+v", code, raw, opened)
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
	// A machine that is not the hub's: no button, no open.
	cs.h.mu.Lock()
	cs.h.workers["w1"].loopback = false
	cs.h.mu.Unlock()
	if code, raw := cs.editorCall(t, http.MethodGet, base, nil, false); code != 200 || !strings.Contains(raw, `"available":false`) {
		t.Fatalf("remote probe: %d %s", code, raw)
	}
	if code, _ := cs.editorCall(t, http.MethodPost, base, editorRequest{Path: "/work/repo/a.go"}, false); code != http.StatusForbidden {
		t.Fatalf("remote open: %d", code)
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
	var opened []openedFile
	cs.srv.openFile = func(path string, line int) error { opened = append(opened, openedFile{path, line}); return nil }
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
	if code, raw := cs.editorCall(t, http.MethodPost, base+"s.md/open-in-editor", nil, false); code != 200 || len(opened) != 1 || opened[0].path != filepath.Join(dir, "s.md") {
		t.Fatalf("open: %d %s %+v", code, raw, opened)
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
	if len(opened) != 1 {
		t.Fatalf("opened %+v", opened)
	}
}
