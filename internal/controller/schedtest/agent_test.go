package schedtest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The agent orchestrator's MCP traffic goes through a proxy that records each tool call,
// so an agent's run is scored on the same calls as the scripted one.
func TestRecordingProxyRecordsToolCalls(t *testing.T) {
	var gotAuth, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	rec := &Recorder{}
	url, stop, err := recordingProxy(upstream.URL+"/mcp/chat/c1", rec)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"manage_work","arguments":{"action":"explain"}}}`))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	echo, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(echo), "manage_work") || gotAuth != "Bearer tok" || gotPath != "/mcp/chat/c1" {
		t.Fatalf("forwarded %q %q %q", echo, gotAuth, gotPath)
	}
	calls := rec.Calls()
	if len(calls) != 1 || calls[0].String() != "manage_work action=explain" {
		t.Fatalf("recorded %+v", calls)
	}
}
