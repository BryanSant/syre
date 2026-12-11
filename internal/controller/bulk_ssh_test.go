package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// startSSHWorker runs a real syred on a socket and attaches the hub to it over the SSH
// transport: every connection of the link, the control link's and each bulk socket's, is
// a child process started with the context of its dial, as the real ssh is.
func startSSHWorker(t *testing.T, cs *chatServer, machineID, root string) *fakeSSHDialer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sockDir, err := os.MkdirTemp("", "ks")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(sockDir, "run", "d.sock")

	wCfg := config.DefaultWorkerConfig()
	wCfg.WorkerID, wCfg.Name, wCfg.HostGroup = machineID, machineID, machineID
	wCfg.StateDir, wCfg.AllowedRoots = t.TempDir(), []string{root}
	d := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	d.SocketPath = sock
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Run(ctx)
	}()

	cs.srv.hubKeyFile = filepath.Join(t.TempDir(), HubKeyFileName)
	ssh := &fakeSSHDialer{sock: sock}
	cs.srv.attach.dialSSH = ssh.dial
	cs.srv.attach.minBackoff, cs.srv.attach.maxBackoff = 20*time.Millisecond, 200*time.Millisecond
	w, err := cs.st.EnsureWorker(ctx, store.Worker{ID: machineID, Name: machineID, Launch: store.LaunchSSH, SSHTarget: "me@" + machineID})
	if err != nil {
		t.Fatal(err)
	}
	cs.srv.attach.ensure(w)
	t.Cleanup(func() {
		cs.srv.attach.stop(machineID)
		cancel()
		<-done
		_ = os.RemoveAll(sockDir)
	})
	waitFor(t, 10*time.Second, "ssh machine online", func() bool { return cs.h.IsWorkerConnected(machineID) })
	return ssh
}

// compressibleText is n bytes of text that zstd shrinks well and that differs along its
// length, so a wrong offset shows.
func compressibleText(n int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "## Section %d\n\nRun `ka ticket show %d` to see the ticket, its comments and its state.\n\n", i, i*7)
	}
	return b.Bytes()[:n]
}

// TestBulkStreamsOverSSHTransport moves files both ways over a machine's bulk socket on
// the SSH transport, where each bulk socket is its own ssh process. A dial that killed
// that process once the socket was up lost every frame that was not already read with
// the handshake, so a file of a few KB stalled for the stream's 60 s and came back empty
// while a smaller one worked.
func TestBulkStreamsOverSSHTransport(t *testing.T) {
	const machineID = "01890a5d-ac96-774b-bcce-b302099a8090"
	t.Setenv("HOME", t.TempDir())
	cs := newChatServer(t)
	ctx := context.Background()
	root := t.TempDir()
	ssh := startSSHWorker(t, cs, machineID, root)

	random := func(n int) []byte {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	files := []struct {
		name string
		data []byte
		enc  protocol.TransferEncoding
	}{
		{"go.mod", compressibleText(663), protocol.TransferEncodingZstd},
		{"README.md", compressibleText(7199), protocol.TransferEncodingZstd},
		{"notes.txt", compressibleText(1 << 20), protocol.TransferEncodingZstd},
		{"trace.log", compressibleText(5<<20 + 123), protocol.TransferEncodingZstd},
		{"small.bin", random(7199), protocol.TransferEncodingNone},
		{"big.bin", random(3<<20 + 17), protocol.TransferEncodingNone},
	}
	chat := store.ChatSession{
		ID: "c-bulk-ssh", Title: "bulk", Backend: store.ChatBackendAgent,
		WorkerID: machineID, Agent: "claude", Status: protocol.ChatStatusIdle, Cwd: root,
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	// A stream that fails does so at its 60 s stall timer; the test does not wait for it.
	client := &http.Client{Timeout: 20 * time.Second}
	get := func(t *testing.T, fileURL, rangeHdr string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, fileURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rangeHdr != "" {
			req.Header.Set("Range", rangeHdr)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", rangeHdr, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("GET %s: read body after %d bytes: %v", rangeHdr, len(body), err)
		}
		return resp, body
	}

	for _, f := range files {
		t.Run("download/"+f.name, func(t *testing.T) {
			p := filepath.Join(root, f.name)
			if err := os.WriteFile(p, f.data, 0o600); err != nil {
				t.Fatal(err)
			}
			size := int64(len(f.data))

			pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			ready, body, err := cs.h.PullStream(pctx, machineID, protocol.StreamOpen{Kind: protocol.StreamKindFSRead, Path: p}, size)
			if err != nil {
				t.Fatalf("pull: %v", err)
			}
			got, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil || !bytes.Equal(got, f.data) {
				t.Fatalf("pull: %d of %d bytes, err %v", len(got), size, err)
			}
			if ready.Encoding != f.enc || ready.Size != size {
				t.Fatalf("pull ready: encoding %q size %d, want %q %d", ready.Encoding, ready.Size, f.enc, size)
			}

			fileURL := cs.ts.URL + "/api/chats/" + chat.ID + "/file?view=download&path=" + url.QueryEscape(p)
			resp, full := get(t, fileURL, "")
			if resp.StatusCode != http.StatusOK || resp.ContentLength != size || !bytes.Equal(full, f.data) {
				t.Fatalf("download: status %d, Content-Length %d, %d of %d bytes", resp.StatusCode, resp.ContentLength, len(full), size)
			}
			// An offset and a length inside the file, the tail from an offset, and a suffix.
			for _, rg := range []struct {
				hdr      string
				from, to int64 // [from, to)
			}{
				{fmt.Sprintf("bytes=%d-%d", size/3, size/3+size/2-1), size / 3, size/3 + size/2},
				{fmt.Sprintf("bytes=%d-", size/2), size / 2, size},
				{"bytes=-300", size - 300, size},
			} {
				resp, part := get(t, fileURL, rg.hdr)
				wantRange := fmt.Sprintf("bytes %d-%d/%d", rg.from, rg.to-1, size)
				if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != wantRange ||
					resp.ContentLength != rg.to-rg.from || !bytes.Equal(part, f.data[rg.from:rg.to]) {
					t.Fatalf("range %s: status %d, Content-Range %q (want %q), Content-Length %d, %d of %d bytes",
						rg.hdr, resp.StatusCode, resp.Header.Get("Content-Range"), wantRange, resp.ContentLength, len(part), rg.to-rg.from)
				}
			}
		})
	}

	for _, f := range files {
		t.Run("upload/"+f.name, func(t *testing.T) {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("worker_id", machineID)
			_ = mw.WriteField("session_id", "sess-bulk-ssh")
			part, err := mw.CreateFormFile("file", f.name)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = part.Write(f.data)
			if err := mw.Close(); err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, cs.ts.URL+"/api/attachments", &buf)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", mw.FormDataContentType())
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			var out struct {
				OK         bool   `json:"ok"`
				RemotePath string `json:"remote_path"`
				Size       int64  `json:"size"`
			}
			if err := json.Unmarshal(raw, &out); resp.StatusCode != http.StatusCreated || err != nil || !out.OK || out.Size != int64(len(f.data)) {
				t.Fatalf("upload: status %d: %s (%v)", resp.StatusCode, raw, err)
			}
			saved, err := os.ReadFile(out.RemotePath)
			if err != nil || !bytes.Equal(saved, f.data) {
				t.Fatalf("saved attachment: %d of %d bytes, err %v", len(saved), len(f.data), err)
			}
		})
	}
	// Every transfer above rode one bulk socket: the control link's ssh and the bulk
	// socket's, which outlives its dial and is not dialed again per frame.
	if n := ssh.count(); n != 2 {
		t.Fatalf("the hub started %d ssh processes, want 2 (the control link and one bulk socket)", n)
	}
}
