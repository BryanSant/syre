package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transfer/payload"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

func startRealWorker(t *testing.T, cs *chatServer, machineID, root string, configure func(*worker.Daemon)) *worker.Daemon {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID, wCfg.Name, wCfg.HostGroup = machineID, machineID, machineID
	wCfg.StateDir, wCfg.AllowedRoots = t.TempDir(), []string{root}
	d := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	if configure != nil {
		configure(d)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitFor(t, 10*time.Second, "syred "+machineID+" to connect", func() bool { return cs.h.IsWorkerConnected(machineID) })
	return d
}

// TestBulkChannelUncompressedAndSelectiveZstd verifies end-to-end with a real hub and
// real syred that:
//  1. Bulk streams travel over /ws/worker/bulk with NO permessage-deflate.
//  2. Incompressible media (MP4) bypasses zstd (TransferEncodingNone) while compressible
//     logs use zstd (TransferEncodingZstd).
//  3. File viewer downloads support HTTP Range (206 Partial Content) over bulk streams.
func TestBulkChannelUncompressedAndSelectiveZstd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	root := t.TempDir()
	const machineID = "w-bulk-e2e"
	startRealWorker(t, cs, machineID, root, nil)

	// Prepare an incompressible MP4 (> 3 chunks) and a compressible log (> 3 chunks).
	mp4Data := make([]byte, 800<<10)
	copy(mp4Data, []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	if _, err := rand.Read(mp4Data[12:]); err != nil {
		t.Fatal(err)
	}
	mp4Path := filepath.Join(root, "screen-recording.mp4")
	if err := os.WriteFile(mp4Path, mp4Data, 0o600); err != nil {
		t.Fatal(err)
	}

	logData := bytes.Repeat([]byte("2026-12-10T20:00:00Z INFO handler=bulkstream msg=streaming\n"), 15000)
	logPath := filepath.Join(root, "daemon.log")
	if err := os.WriteFile(logPath, logData, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Pull MP4: must bypass zstd (TransferEncodingNone).
	ready, body, err := cs.h.PullStream(ctx, machineID, protocol.StreamOpen{
		Kind: protocol.StreamKindFSRead,
		Path: mp4Path,
	}, int64(len(mp4Data)))
	if err != nil {
		t.Fatalf("pull mp4: %v", err)
	}
	gotMP4, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		t.Fatalf("read mp4: %v", err)
	}
	if ready.Encoding != protocol.TransferEncodingNone {
		t.Fatalf("mp4 stream encoding = %q, want %q", ready.Encoding, protocol.TransferEncodingNone)
	}
	if !bytes.Equal(gotMP4, mp4Data) {
		t.Fatalf("mp4 content mismatch: got %d bytes, want %d", len(gotMP4), len(mp4Data))
	}

	// 2. Pull compressible log: must pick zstd (TransferEncodingZstd).
	ready, body, err = cs.h.PullStream(ctx, machineID, protocol.StreamOpen{
		Kind: protocol.StreamKindFSRead,
		Path: logPath,
	}, int64(len(logData)))
	if err != nil {
		t.Fatalf("pull log: %v", err)
	}
	gotLog, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if ready.Encoding != protocol.TransferEncodingZstd {
		t.Fatalf("log stream encoding = %q, want %q", ready.Encoding, protocol.TransferEncodingZstd)
	}
	if !bytes.Equal(gotLog, logData) {
		t.Fatalf("log content mismatch: got %d bytes, want %d", len(gotLog), len(logData))
	}

	// 3. HTTP download + Range (206 Partial Content) via /api/chats/{id}/file?view=download.
	chat := store.ChatSession{
		ID: "c-bulk-view", Title: "bulk", Backend: store.ChatBackendAgent,
		WorkerID: machineID, Agent: "claude", Status: protocol.ChatStatusIdle, Cwd: root,
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	fileURL := cs.ts.URL + "/api/chats/" + chat.ID + "/file?path=" + url.QueryEscape(mp4Path) + "&view=download"

	// Full download
	resp, err := http.Get(fileURL)
	if err != nil {
		t.Fatal(err)
	}
	fullBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Accept-Ranges") != "bytes" || !bytes.Equal(fullBody, mp4Data) {
		t.Fatalf("full download: status=%d accept-ranges=%q len=%d", resp.StatusCode, resp.Header.Get("Accept-Ranges"), len(fullBody))
	}

	// Byte range request (video seeking)
	req, _ := http.NewRequest(http.MethodGet, fileURL, nil)
	req.Header.Set("Range", "bytes=1024-66559")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	partBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range download status = %d, want 206", resp.StatusCode)
	}
	if want := mp4Data[1024:66560]; !bytes.Equal(partBody, want) {
		t.Fatalf("range body mismatch: got %d bytes, want %d", len(partBody), len(want))
	}

	// Unsatisfiable range returns 416
	req, _ = http.NewRequest(http.MethodGet, fileURL, nil)
	req.Header.Set("Range", "bytes=99999999-")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("unsatisfiable range status = %d, want 416", resp.StatusCode)
	}
}

// TestBulkChannelMultipartAttachmentUpload verifies that multipart uploads to
// POST /api/attachments stream raw binary bytes to syred over the bulk channel (zero
// base64 on the wire) and persist intact in syred's scratch directory.
func TestBulkChannelMultipartAttachmentUpload(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	root := t.TempDir()
	const machineID = "w-bulk-upload"
	startRealWorker(t, cs, machineID, root, nil)

	// Upload a 600 KiB JPEG (incompressible, multi-chunk).
	jpegData := make([]byte, 600<<10)
	copy(jpegData, []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00})
	if _, err := rand.Read(jpegData[11:]); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("worker_id", machineID)
	_ = mw.WriteField("session_id", "sess-bulk")
	part, err := mw.CreateFormFile("file", "screenshot.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(jpegData); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodPost, cs.ts.URL+"/api/attachments", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		OK         bool   `json:"ok"`
		RemotePath string `json:"remote_path"`
		Size       int64  `json:"size"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || !out.OK || out.Size != int64(len(jpegData)) {
		t.Fatalf("upload response: %s (%v)", raw, err)
	}
	saved, err := os.ReadFile(out.RemotePath)
	if err != nil {
		t.Fatalf("read saved attachment %s: %v", out.RemotePath, err)
	}
	if !bytes.Equal(saved, jpegData) {
		t.Fatalf("saved attachment mismatch: got %d bytes, want %d", len(saved), len(jpegData))
	}
}

// TestBulkChannelIdleCloseAndReopen verifies that the on-demand bulk WebSocket closes
// cleanly after BulkIdleTimeout without tearing down the control link, and transparently
// reopens on the next bulk stream.
func TestBulkChannelIdleCloseAndReopen(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.BulkIdleTimeout = time.Second
	root := t.TempDir()
	const machineID = "w-bulk-idle"
	startRealWorker(t, cs, machineID, root, func(d *worker.Daemon) {
		d.BulkIdleTimeout = time.Second
	})

	filePath := filepath.Join(root, "data.bin")
	want := bytes.Repeat([]byte("idle-reopen-test\n"), 2000)
	if err := os.WriteFile(filePath, want, 0o600); err != nil {
		t.Fatal(err)
	}

	pullOnce := func() {
		t.Helper()
		_, body, err := cs.h.PullStream(context.Background(), machineID, protocol.StreamOpen{
			Kind: protocol.StreamKindFSRead,
			Path: filePath,
		}, int64(len(want)))
		if err != nil {
			t.Fatalf("pull: %v", err)
		}
		got, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("pull body: len=%d err=%v", len(got), err)
		}
	}

	// 1. First pull opens the bulk socket. (The idle time is long enough that a slow run
	// does not close it before the check below.)
	pullOnce()
	wc := cs.h.workerConnFor(machineID)
	if wc == nil || wc.bulk.current() == nil {
		t.Fatal("expected bulk socket to be open immediately after pull")
	}

	// 2. Idle timeout closes the bulk socket while keeping the control link alive.
	waitFor(t, 5*time.Second, "bulk socket idle close", func() bool {
		return wc.bulk.current() == nil
	})
	if !cs.h.IsWorkerConnected(machineID) {
		t.Fatal("control link dropped when bulk socket went idle")
	}

	// 3. Second pull transparently reopens the bulk socket.
	pullOnce()
}

// TestBulkChannelSecurity verifies that /ws/worker/bulk negotiates NO permessage-deflate,
// rejects browser Origin headers, and rejects missing or wrong link tokens.
func TestBulkChannelSecurity(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	root := t.TempDir()
	const machineID = "w-bulk-sec"
	startRealWorker(t, cs, machineID, root, nil)
	bulkURL := cs.wsURL(protocol.BulkWorkerPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Browser Origin must be rejected with 403.
	if _, resp, err := websocket.Dial(ctx, bulkURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}},
	}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("browser origin on bulk ws: err=%v resp=%v", err, resp)
	}

	// Missing or invalid token must be rejected with 401.
	if _, resp, err := websocket.Dial(ctx, bulkURL, &websocket.DialOptions{
		HTTPHeader: http.Header{protocol.LinkTokenHeader: []string{"wrong-token"}},
	}); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token on bulk ws: err=%v resp=%v", err, resp)
	}

	// Valid token succeeds and negotiates NO permessage-deflate even if client requests it.
	wc := cs.h.workerConnFor(machineID)
	ws, resp, err := websocket.Dial(ctx, bulkURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			protocol.WorkerIDHeader:  []string{machineID},
			protocol.LinkTokenHeader: []string{wc.bulk.token},
		},
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		t.Fatalf("valid bulk dial failed: %v", err)
	}
	defer ws.CloseNow()
	if ext := resp.Header.Get("Sec-WebSocket-Extensions"); strings.Contains(ext, "permessage-deflate") {
		t.Fatalf("bulk ws negotiated compression (%q); must be CompressionDisabled", ext)
	}
}

// TestTransferPayloadIncompressibleDetection verifies that payload.Files marks
// already-compressed media tarballs as Incompressible and compressible text tarballs as
// compressible.
func TestTransferPayloadIncompressibleDetection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, make([]byte, 32<<10)...)
	if _, err := rand.Read(jpeg[4:]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "shot.jpg"), jpeg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.log"), bytes.Repeat([]byte("repeated log line\n"), 2000), 0o600); err != nil {
		t.Fatal(err)
	}

	mediaPrep, err := payload.Files(context.Background(), dir, []string{"shot.jpg"}, filepath.Join(t.TempDir(), "media.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if !mediaPrep.Incompressible {
		t.Fatal("expected JPEG-only transfer payload to be marked Incompressible")
	}

	logPrep, err := payload.Files(context.Background(), dir, []string{"notes.log"}, filepath.Join(t.TempDir(), "logs.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if logPrep.Incompressible {
		t.Fatal("expected compressible log transfer payload not to be marked Incompressible")
	}
}

// pullFromFake starts a hub pull of size bytes from fw, answers its stream.open with
// stream.ready, and returns the stream's id and where the pull's outcome arrives.
func pullFromFake(t *testing.T, th *testHub, fw *fakeWorker, machineID string, size int64) (string, <-chan pullResult) {
	t.Helper()
	out := make(chan pullResult, 1)
	go func() {
		_, body, err := th.h.PullStream(context.Background(), machineID, protocol.StreamOpen{Kind: protocol.StreamKindFSRead, Path: "f"}, size)
		if err != nil {
			out <- pullResult{err: err}
			return
		}
		defer body.Close()
		b, err := io.ReadAll(body)
		out <- pullResult{data: b, err: err}
	}()
	open, err := protocol.DecodePayload[protocol.StreamOpen](fw.expect(protocol.MsgStreamOpen, 5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	fw.send(protocol.MsgStreamReady, protocol.StreamReady{ID: open.ID, OK: true, Size: size})
	return open.ID, out
}

type pullResult struct {
	data []byte
	err  error
}

// A bulk frame a machine sends on its control link is dropped: bulk data is taken on the
// bulk socket only, so it can never hold up the control link's reader.
func TestBulkFramesOnTheControlLinkAreDropped(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	const machineID = "w-bulk-ctl"
	fw := th.connectWorker(t, testWorkerInfo(machineID, machineID), nil, machineID)
	id, out := pullFromFake(t, th, fw, machineID, 8)

	onControl, err := protocol.EncodeStreamData(id, 1, protocol.StreamFlagEOF, []byte("via-ctrl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fw.conn.Write(fw.ctx, websocket.MessageBinary, onControl); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-out:
		t.Fatalf("the stream ended on a frame of the control link: %q %v", r.data, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	onBulk, err := protocol.EncodeStreamData(id, 1, protocol.StreamFlagEOF, []byte("via-bulk"))
	if err != nil {
		t.Fatal(err)
	}
	fw.sendBulk(onBulk)
	select {
	case r := <-out:
		if r.err != nil || string(r.data) != "via-bulk" {
			t.Fatalf("pull = %q %v, want the bulk socket's frame", r.data, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end on the bulk socket's frame")
	}
}

// A stream in flight fails as soon as its machine's link ends (not at the stall timer),
// and the link's bulk token stops working.
func TestLinkEndFailsStreamsAndEndsTheBulkToken(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	const machineID = "w-bulk-drop"
	fw := th.connectWorker(t, testWorkerInfo(machineID, machineID), nil, machineID)
	token := th.h.workerConnFor(machineID).bulk.token
	if th.h.lookupBulkWorker(machineID, token) == nil {
		t.Fatal("the live link's token is unknown")
	}
	_, out := pullFromFake(t, th, fw, machineID, 1<<20)

	fw.close()
	select {
	case r := <-out:
		if r.err == nil {
			t.Fatalf("the pull of a machine that disconnected succeeded with %d bytes", len(r.data))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pull outlived its machine's link")
	}
	waitFor(t, 5*time.Second, "the ended link's bulk token to stop working", func() bool {
		return th.h.lookupBulkWorker(machineID, token) == nil
	})
}

// The bulk socket of a machine's link opens only for that machine's credential: another
// machine's credential is refused even with the right link token.
func TestBulkUpgradeIsBoundToTheCredentialsMachine(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	const machineID = "w-bulk-own"
	th.connectWorker(t, testWorkerInfo(machineID, machineID), nil, machineID)
	token := th.h.workerConnFor(machineID).bulk.token

	for name, tc := range map[string]struct {
		header string
		bound  string
		want   int
	}{
		"another machine's credential, this machine named": {machineID, "w-other", http.StatusForbidden},
		"another machine's credential, no machine named":   {"", "w-other", http.StatusUnauthorized},
		"this machine's credential, a wrong token":         {machineID, machineID, http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodGet, protocol.BulkWorkerPath, nil)
		tok := token
		if tc.bound == machineID {
			tok = "not-the-token"
		}
		req.Header.Set(protocol.LinkTokenHeader, tok)
		if tc.header != "" {
			req.Header.Set(protocol.WorkerIDHeader, tc.header)
		}
		rec := httptest.NewRecorder()
		th.h.HandleWorkerBulkUpgrade(rec, req, machineauth.Bound{WorkerID: tc.bound}, true)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", name, rec.Code, tc.want)
		}
	}
}
