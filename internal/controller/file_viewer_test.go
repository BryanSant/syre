package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/observed"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// serveOnce answers the next msgType request of fw with reply(request).
func serveOnce[Req any](t *testing.T, fw *fakeWorker, msgType string, reply func(Req) any) <-chan Req {
	t.Helper()
	got := make(chan Req, 1)
	go func() {
		env := fw.expect(msgType, 3*time.Second)
		req, _ := protocol.DecodePayload[Req](env)
		got <- req
		fw.sendWithID(msgType, env.ID, reply(req))
	}()
	return got
}

// The chats in these tests are idle: a working chat created right after the worker
// registers races the hello path's sweep of interrupted turns (failInterruptedChats),
// which would add a "lost the connection" error as event 1.
func TestToolDetailStrippedStoredAndServed(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	chat := store.ChatSession{ID: "c-fv", Title: "fv", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "claude", Status: protocol.ChatStatusIdle, Cwd: "/work/repo"}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	full := `{"file_path":"/work/repo/a.txt","content":"` + strings.Repeat("x", 3000) + `"}`
	files := []protocol.AgentToolFile{{Path: "/work/repo/a.txt", Before: "old", After: "new", HasBefore: true, HasAfter: true}}
	for i, tc := range []protocol.AgentToolCall{
		{ID: "tu1", Name: "Write", Kind: "edit", Status: "running", Input: full[:100], FullInput: full},
		{ID: "tu1", Name: "Write", Kind: "edit", Status: "completed", Files: files},
		{ID: "tu2", Name: "Bash", Kind: "execute", Status: "completed"},
	} {
		fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, Seq: int64(i + 1), Kind: protocol.EventToolCall, TurnID: "t1", ToolCall: &tc})
	}
	waitFor(t, 3*time.Second, "events stored", func() bool {
		evs, _ := cs.st.ListChatEvents(ctx, chat.ID, 0, 10)
		return len(evs) == 3
	})
	evs, _ := cs.st.ListChatEvents(ctx, chat.ID, 0, 10)
	for i, e := range evs {
		if strings.Contains(e.JSON, "full_input") || strings.Contains(e.JSON, `"files"`) {
			t.Fatalf("event %d stored its detail: %s", i, e.JSON)
		}
		if want := i < 2; strings.Contains(e.JSON, `"has_detail":true`) != want {
			t.Fatalf("event %d has_detail want %v: %s", i, want, e.JSON)
		}
	}

	code, raw := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/tool-calls/tu1/detail", nil)
	var d toolCallDetail
	if code != http.StatusOK || json.Unmarshal(raw, &d) != nil || d.Input != full || len(d.Files) != 1 || d.Files[0].Before != "old" {
		t.Fatalf("detail: %d %.300s", code, raw)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/tool-calls/tu2/detail", nil); code != http.StatusNotFound {
		t.Fatalf("no detail: %d", code)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/chats/nope/tool-calls/tu1/detail", nil); code != http.StatusNotFound {
		t.Fatalf("unknown chat: %d", code)
	}

	// Path roots: the chat's folders go to its machine; cwd comes from the chat.
	dirs := serveOnce(t, fw, protocol.MsgFSRoots, func(req protocol.FSRootsRequest) any {
		return protocol.FSRootsResult{Home: "/home/u", Roots: []protocol.FSRoot{{Path: "/work/repo", Name: "repo"}}}
	})
	code, raw = cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/path-roots", nil)
	if req := <-dirs; len(req.Dirs) != 1 || req.Dirs[0] != "/work/repo" {
		t.Fatalf("roots request: %+v", req)
	}
	if code != http.StatusOK || !strings.Contains(string(raw), `"home":"/home/u"`) || !strings.Contains(string(raw), `"cwd":"/work/repo"`) || !strings.Contains(string(raw), `"name":"repo"`) {
		t.Fatalf("path-roots: %d %s", code, raw)
	}

	// Current file: the worker's verdict maps to the status.
	for _, c := range []struct {
		res  protocol.FSReadResult
		code int
	}{
		{protocol.FSReadResult{Path: "/work/repo/a.txt", Content: "now", Size: 3}, http.StatusOK},
		{protocol.FSReadResult{Code: protocol.FSReadOutside, Error: "x"}, http.StatusForbidden},
		{protocol.FSReadResult{Code: protocol.FSReadNotFound, Error: "x"}, http.StatusNotFound},
		{protocol.FSReadResult{Code: protocol.FSReadIsDir, Error: "x"}, http.StatusBadRequest},
	} {
		reqs := serveOnce(t, fw, protocol.MsgFSRead, func(protocol.FSReadRequest) any { return c.res })
		code, raw := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/file?path="+url.QueryEscape("/work/repo/a.txt"), nil)
		if req := <-reqs; req.Path != "/work/repo/a.txt" {
			t.Fatalf("read request: %+v", req)
		}
		if code != c.code {
			t.Fatalf("%+v: %d %s", c.res, code, raw)
		}
		if code == http.StatusOK && !strings.Contains(string(raw), `"content":"now"`) {
			t.Fatalf("file: %s", raw)
		}
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/file", nil); code != http.StatusBadRequest {
		t.Fatalf("no path: %d", code)
	}

	// The machine offline: 503.
	offline := store.ChatSession{ID: "c-off", Title: "off", Backend: store.ChatBackendAgent, WorkerID: "w-gone", Status: protocol.ChatStatusIdle, Cwd: "/x"}
	if err := cs.st.CreateChatSession(ctx, offline); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/path-roots", "/file?path=%2Fx%2Fa"} {
		code, raw := cs.api(t, http.MethodGet, "/api/chats/c-off"+p, nil)
		if code != http.StatusServiceUnavailable || !strings.Contains(string(raw), "machine offline") {
			t.Fatalf("%s offline: %d %s", p, code, raw)
		}
	}

	// Deleting the chat deletes its detail.
	if err := cs.st.DeleteChatSession(ctx, chat.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := cs.st.HasChatToolDetail(ctx, chat.ID, "tu1"); ok {
		t.Fatal("detail outlived the chat")
	}
}

func TestObservedToolDetailRoute(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	fw.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{ExternalID: "sess-1", Agent: "claude", Cwd: "/work", Status: "working", Source: protocol.ObservedSourceTranscript})
	var taskID string
	waitFor(t, 3*time.Second, "observed task", func() bool {
		ts, _ := cs.st.ListTasks(ctx, "", "w1", 10)
		for _, tk := range ts {
			if tk.ExternalID == "sess-1" {
				taskID = tk.ID
			}
		}
		return taskID != ""
	})
	reqs := serveOnce(t, fw, protocol.MsgObservedToolDetail, func(req protocol.ObservedToolDetailRequest) any {
		return protocol.ObservedToolDetail{Found: req.CallID == "tu1", Input: "whole"}
	})
	code, raw := cs.api(t, http.MethodGet, "/api/tasks/"+taskID+"/tool-calls/tu1/detail", nil)
	if req := <-reqs; req.ExternalID != "sess-1" || req.CallID != "tu1" {
		t.Fatalf("request: %+v", req)
	}
	if code != http.StatusOK || !strings.Contains(string(raw), `"input":"whole"`) || strings.Contains(string(raw), `"files"`) {
		t.Fatalf("detail: %d %s", code, raw)
	}
	reqs = serveOnce(t, fw, protocol.MsgObservedToolDetail, func(req protocol.ObservedToolDetailRequest) any {
		return protocol.ObservedToolDetail{Reason: "none"}
	})
	if code, _ := cs.api(t, http.MethodGet, "/api/tasks/"+taskID+"/tool-calls/zz/detail", nil); code != http.StatusNotFound {
		t.Fatalf("missing: %d", code)
	}
	<-reqs

	// Relayed observed events never carry detail to browsers.
	evs := []protocol.AgentChatEvent{{Seq: 1, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "tu1", Kind: "edit", FullInput: "x"}}}
	observed.StripDetail(evs)
	if evs[0].ToolCall.FullInput != "" || !evs[0].ToolCall.HasDetail {
		t.Fatalf("relayed: %+v", evs[0].ToolCall)
	}
}

func TestChatImagesStrippedStoredAndServed(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	chat := store.ChatSession{ID: "c-img", Title: "img", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "claude", Status: protocol.ChatStatusIdle, Cwd: "/work/repo"}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3, 4}
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Seq: 1, Kind: protocol.EventToolCall, TurnID: "t1",
		ToolCall: &protocol.AgentToolCall{
			ID: "tu1", Name: "screenshot", Kind: "other", Status: "completed",
			Images: []protocol.AgentImage{{ID: "abc123", MediaType: "image/png", Name: "shot.png", Size: int64(len(png)), Data: png}},
		},
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Seq: 2, Kind: protocol.EventMessage, TurnID: "t1", MessageID: "m1", Text: "Here it is",
		Images: []protocol.AgentImage{{ID: "def456", MediaType: "image/png", Size: int64(len(png)), Data: png}},
	})
	waitFor(t, 3*time.Second, "image events stored", func() bool {
		evs, _ := cs.st.ListChatEvents(ctx, chat.ID, 0, 10)
		return len(evs) == 2
	})
	evs, _ := cs.st.ListChatEvents(ctx, chat.ID, 0, 10)
	for i, e := range evs {
		if strings.Contains(e.JSON, `"data"`) {
			t.Fatalf("event %d stored raw image data: %s", i, e.JSON)
		}
	}
	if !strings.Contains(evs[0].JSON, `"id":"abc123"`) || !strings.Contains(evs[1].JSON, `"id":"def456"`) {
		t.Fatalf("stored events missing image refs: %+v", evs)
	}

	// Inline image served from hub store with safe headers.
	resp, err := http.Get(cs.ts.URL + "/api/chats/" + chat.ID + "/image?id=abc123")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(body, png) {
		t.Fatalf("inline image response: status=%d ct=%q nosniff=%q body=%x", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("X-Content-Type-Options"), body)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/image?id=missing", nil); code != http.StatusNotFound {
		t.Fatalf("missing inline image: %d", code)
	}

	// Path-backed image proxied to worker with status mapping.
	for _, c := range []struct {
		res  protocol.FSImageResult
		code int
	}{
		{protocol.FSImageResult{Path: "/work/repo/shot.png", MediaType: "image/png", Data: png, Size: int64(len(png))}, http.StatusOK},
		{protocol.FSImageResult{Code: protocol.FSReadOutside, Error: "out"}, http.StatusForbidden},
		{protocol.FSImageResult{Code: protocol.FSReadNotFound, Error: "nope"}, http.StatusNotFound},
		{protocol.FSImageResult{Code: protocol.FSReadTooLarge, Error: "big"}, http.StatusRequestEntityTooLarge},
		{protocol.FSImageResult{Code: protocol.FSReadInvalid, Error: "bad"}, http.StatusBadRequest},
	} {
		reqs := serveOnce(t, fw, protocol.MsgFSImage, func(protocol.FSImageRequest) any { return c.res })
		code, raw := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/image?path="+url.QueryEscape("/work/repo/shot.png"), nil)
		if req := <-reqs; req.Path != "/work/repo/shot.png" || req.MaxBytes != protocol.ChatImageMax {
			t.Fatalf("image request: %+v", req)
		}
		if code != c.code {
			t.Fatalf("%+v: status %d %s", c.res, code, raw)
		}
		if code == http.StatusOK && !bytes.Equal(raw, png) {
			t.Fatalf("path image bytes mismatch")
		}
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/image", nil); code != http.StatusBadRequest {
		t.Fatalf("no query: %d", code)
	}
}
