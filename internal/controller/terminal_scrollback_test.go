package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/coder/websocket"
)

// A browser's scrollback range goes through the hub to the worker that ran the task,
// and the worker's answer comes back as is (SYR-HXACJ).
func TestTerminalScrollbackRelaysToTheTasksWorker(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-term", Agent: "shell", SessionKind: "terminal", WorkerID: "w1", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}

	served := make(chan protocol.PtyScrollbackRequest, 1)
	go func() {
		env := fw.expect(protocol.MsgPtyScrollback, 3*time.Second)
		req, _ := protocol.DecodePayload[protocol.PtyScrollbackRequest](env)
		served <- req
		fw.sendWithID(protocol.MsgPtyScrollback, env.ID, protocol.PtyScrollbackResult{
			TaskID: req.TaskID, FirstLine: 0, EndLine: 100001, Line: req.Line, Lines: []string{"1", "2", "3"},
		})
	}()
	code, raw := cs.api(t, http.MethodGet, "/api/tasks/t-term/scrollback?line=0&count=3&end_line=99000", nil)
	req := <-served
	if req.TaskID != "t-term" || req.Line != 0 || req.Count != 3 || req.EndLine != 99000 {
		t.Fatalf("worker got %+v", req)
	}
	var res protocol.PtyScrollbackResult
	if code != http.StatusOK || json.Unmarshal(raw, &res) != nil || res.EndLine != 100001 || len(res.Lines) != 3 || res.Lines[0] != "1" {
		t.Fatalf("range: %d %s", code, raw)
	}

	// A search is relayed the same way.
	go func() {
		env := fw.expect(protocol.MsgPtyScrollback, 3*time.Second)
		req, _ := protocol.DecodePayload[protocol.PtyScrollbackRequest](env)
		fw.sendWithID(protocol.MsgPtyScrollback, env.ID, protocol.PtyScrollbackResult{TaskID: req.TaskID, EndLine: 10, Matches: []int64{4, 7}})
	}()
	code, raw = cs.api(t, http.MethodGet, "/api/tasks/t-term/scrollback?q=needle", nil)
	if code != http.StatusOK || !bytes.Contains(raw, []byte(`"matches":[4,7]`)) {
		t.Fatalf("search: %d %s", code, raw)
	}

	// The worker has nothing for it: not found, with its reason.
	go func() {
		env := fw.expect(protocol.MsgPtyScrollback, 3*time.Second)
		fw.sendWithID(protocol.MsgPtyScrollback, env.ID, protocol.PtyScrollbackResult{TaskID: "t-term", Error: "no scrollback for this terminal"})
	}()
	if code, raw := cs.api(t, http.MethodGet, "/api/tasks/t-term/scrollback", nil); code != http.StatusNotFound || !bytes.Contains(raw, []byte("no scrollback")) {
		t.Fatalf("missing: %d %s", code, raw)
	}

	// Its machine offline: unavailable, naming it.
	fw.close()
	waitFor(t, 3*time.Second, "worker gone", func() bool { return !cs.h.IsWorkerConnected("w1") })
	if code, raw := cs.api(t, http.MethodGet, "/api/tasks/t-term/scrollback", nil); code != http.StatusServiceUnavailable || !bytes.Contains(raw, []byte("box is offline")) {
		t.Fatalf("offline: %d %s", code, raw)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/tasks/t-nope/scrollback", nil); code != http.StatusNotFound {
		t.Fatalf("unknown task: %d", code)
	}
}

// The hub asks workers for snapshots with line numbers and hands them on as sent to a
// browser that asked for them, and as a plain snapshot to one that did not.
func TestPtySnapshotLinesReachOnlyBrowsersThatAsked(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	fw := th.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	th.h.mu.Lock()
	th.h.taskWorker["t-term"] = "w1"
	th.h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func(lines bool) *websocket.Conn {
		c, _, err := websocket.Dial(ctx, th.wsURL("/ws/client"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		sub, _ := protocol.NewEnvelope(protocol.MsgPtySubscribe, "", protocol.PtySubscribePayload{TaskID: "t-term", Lines: lines})
		if err := c.Write(ctx, websocket.MessageText, sub); err != nil {
			t.Fatal(err)
		}
		env := fw.expect(protocol.MsgPtySubscribe, 3*time.Second)
		if p, _ := protocol.DecodePayload[protocol.PtySubscribePayload](env); !p.Lines {
			t.Fatalf("hub subscribed without lines: %+v", p)
		}
		return c
	}
	withLines, plain := dial(true), dial(false)

	frame, _ := protocol.EncodeFrame(protocol.FramePtySnapshotLines, "t-term", protocol.SnapshotLines(41, 7, []byte("line 41\r\n$ ")))
	if err := fw.conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
		t.Fatal(err)
	}
	read := func(c *websocket.Conn) (byte, []byte) {
		for {
			mt, data, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if mt != websocket.MessageBinary {
				continue
			}
			ft, _, payload, err := protocol.DecodeFrame(data)
			if err != nil {
				t.Fatal(err)
			}
			return ft, payload
		}
	}
	ft, payload := read(withLines)
	start, first, data, err := protocol.SplitSnapshotLines(payload)
	if ft != protocol.FramePtySnapshotLines || err != nil || start != 41 || first != 7 || string(data) != "line 41\r\n$ " {
		t.Fatalf("with lines: %x %d %d %q %v", ft, start, first, data, err)
	}
	if ft, payload := read(plain); ft != protocol.FramePtySnapshot || string(payload) != "line 41\r\n$ " {
		t.Fatalf("plain: %x %q", ft, payload)
	}
}
