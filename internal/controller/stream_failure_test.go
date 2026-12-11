package controller

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A download whose stream is refused at its open is an HTTP error, never a 200; one
// whose stream fails after the response's headers were sent ends short of its
// Content-Length, and the hub logs it at WARN with the stream's kind, machine and error.
func TestDownloadStreamFailureIsAnErrorOrLogged(t *testing.T) {
	t.Parallel()
	logs := &lockedBuffer{}
	cs := newChatServerLogging(t, logs)
	const machineID = "w-dl-fail"
	fw := cs.connectWorker(t, testWorkerInfo(machineID, machineID), nil, machineID)
	chat := store.ChatSession{
		ID: "c-dl-fail", Title: "dl", Backend: store.ChatBackendAgent,
		WorkerID: machineID, Agent: "claude", Status: protocol.ChatStatusIdle, Cwd: "/work",
	}
	if err := cs.st.CreateChatSession(context.Background(), chat); err != nil {
		t.Fatal(err)
	}
	fileURL := cs.ts.URL + "/api/chats/" + chat.ID + "/file?view=download&path=" + url.QueryEscape("/work/a.txt")
	const size = 7199
	// download asks for the file; the machine answers the metadata request, then the
	// stream's open with answer.
	download := func(answer func(open protocol.StreamOpen)) (int, int, error) {
		t.Helper()
		go func() {
			env := fw.expect(protocol.MsgFSRead, 5*time.Second)
			fw.sendWithID(protocol.MsgFSRead, env.ID, protocol.FSReadResult{Path: "/work/a.txt", Size: size, Version: "v1"})
			open, err := protocol.DecodePayload[protocol.StreamOpen](fw.expect(protocol.MsgStreamOpen, 5*time.Second))
			if err != nil {
				t.Error(err)
				return
			}
			answer(open)
		}()
		resp, err := http.Get(fileURL)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return resp.StatusCode, len(body), err
	}

	for _, c := range []struct {
		ready protocol.StreamReady
		code  int
	}{
		{protocol.StreamReady{Error: "cannot open"}, http.StatusBadGateway},
		{protocol.StreamReady{Code: protocol.FSReadInvalid, Error: "file changed"}, http.StatusConflict},
		{protocol.StreamReady{Code: protocol.FSReadNotFound, Error: "gone"}, http.StatusNotFound},
		// An open that succeeds for other bytes than the ones asked for.
		{protocol.StreamReady{OK: true, Size: size - 1, Version: "v1"}, http.StatusConflict},
	} {
		code, n, _ := download(func(open protocol.StreamOpen) {
			c.ready.ID = open.ID
			fw.send(protocol.MsgStreamReady, c.ready)
		})
		if code != c.code {
			t.Fatalf("open answered %+v: status %d with %d bytes, want %d", c.ready, code, n, c.code)
		}
	}
	if strings.Contains(logs.String(), "stream failed") {
		t.Fatalf("a refused open, which its client was told, was logged as a failed stream:\n%s", logs.String())
	}

	// The open succeeds, so the headers go out; then the stream breaks (its first frame
	// is numbered 2).
	code, n, err := download(func(open protocol.StreamOpen) {
		fw.send(protocol.MsgStreamReady, protocol.StreamReady{ID: open.ID, OK: true, Size: size, Version: "v1"})
		frame, ferr := protocol.EncodeStreamData(open.ID, 2, protocol.StreamFlagEOF, compressibleText(size))
		if ferr != nil {
			t.Error(ferr)
			return
		}
		fw.sendBulk(frame)
	})
	if code != http.StatusOK || n != 0 || err == nil {
		t.Fatalf("broken stream: status %d, %d bytes, err %v; want a 200 cut short", code, n, err)
	}
	waitFor(t, 5*time.Second, "the failed stream's warning", func() bool { return strings.Contains(logs.String(), "stream failed") })
	var line string
	for l := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(l, "stream failed") {
			line = l
		}
	}
	for _, want := range []string{"level=WARN", "kind=fs.read", "worker_id=" + machineID, "stream frame 2 arrived after 0"} {
		if !strings.Contains(line, want) {
			t.Fatalf("the warning lacks %q: %s", want, line)
		}
	}
}
