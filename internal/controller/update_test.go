package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
)

// machineUpdateState is machine id's state in the update status ("" when it is not
// listed).
func machineUpdateState(u *fleetupdate.Service, id string) fleetupdate.MachineUpdateState {
	for _, m := range u.Status(context.Background()).Machines {
		if m.WorkerID == id {
			return m.State
		}
	}
	return ""
}

// TestUpdateMachine walks one outdated syred through the update over its link: closed to
// new work, worker.update, the archive pulled in chunks, the restart, and back on the new
// version.
func TestUpdateMachine(t *testing.T) {
	site, err := release.NewTestSite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release.SetKeyForTest(site.SPKI))
	linux := release.Platform{OS: "linux", Arch: "amd64"}
	if err := site.Publish("0.6.0", []release.Platform{linux}, map[string][]byte{"syre": []byte("h"), "syred": bytes.Repeat([]byte("d"), 3<<20)}, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYRE_UPDATE_ANY_BUILD", "")
	t.Setenv("SYRE_DOWNLOAD_URL", site.URL())
	th := newTestHub(t)
	th.h.version = "0.6.0"
	u := th.h.updates
	u.Configure(fleetupdate.UpdateHost{DataDir: t.TempDir()})
	ctx := context.Background()

	info := testWorkerInfo("w-upd", "box")
	info.Version = "0.5.0"
	fw := th.connectWorker(t, info, nil, "w-upd")
	waitFor(t, 3*time.Second, "machine closed for the update", func() bool { return u.Closed("w-upd") })
	if u.AcceptsNewWork("w-upd") {
		t.Fatal("an outdated machine accepts new work")
	}

	u.UpdateNow(ctx) // idle: starts at once
	env := fw.expect(protocol.MsgWorkerUpdate, 10*time.Second)
	req, err := protocol.DecodePayload[protocol.WorkerUpdate](env)
	if err != nil {
		t.Fatal(err)
	}
	if req.Version != "0.6.0" || req.Archive != release.SyredArchiveName("0.6.0", linux) || req.Size == 0 {
		t.Fatalf("worker.update %+v", req)
	}
	sums, err := release.ParseSums([]byte(req.Sums), req.SumsSig)
	if err != nil {
		t.Fatal(err)
	}
	// Pull the archive the way syred does: stream.open over control, binary frames over bulk.
	streamID := ids.UUID()
	fw.send(protocol.MsgStreamOpen, protocol.StreamOpen{
		ID: streamID, Kind: protocol.StreamKindWorkerUpdate, Version: req.Version, Archive: req.Archive,
	})
	ready, err := protocol.DecodePayload[protocol.StreamReady](fw.expect(protocol.MsgStreamReady, 5*time.Second))
	if err != nil || !ready.OK {
		t.Fatalf("stream.ready: %v %+v", err, ready)
	}
	if ready.Encoding != protocol.TransferEncodingNone {
		t.Fatalf("compressed archive encoding = %q, want %q", ready.Encoding, protocol.TransferEncodingNone)
	}
	var got bytes.Buffer
	for {
		select {
		case raw := <-fw.binary:
			id, seq, flags, data, derr := protocol.DecodeStreamData(raw)
			if derr != nil || id != streamID {
				t.Fatalf("stream frame: %v id=%q", derr, id)
			}
			got.Write(data)
			fw.send(protocol.MsgStreamAck, protocol.StreamAck{ID: streamID, Seq: seq})
			if flags&protocol.StreamFlagEOF != 0 {
				goto done
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for update stream frames")
		}
	}
done:
	sum := sha256.Sum256(got.Bytes())
	if hex.EncodeToString(sum[:]) != sums[req.Archive] {
		t.Fatal("the archive pulled over the link does not match SHA256SUMS")
	}

	fw.send(protocol.MsgWorkerUpdateStatus, protocol.WorkerUpdateStatus{Version: "0.6.0", State: protocol.UpdateStateRestarting})
	waitFor(t, 3*time.Second, "restarting state", func() bool {
		return machineUpdateState(u, "w-upd") == fleetupdate.MachineUpdateRestarting
	})
	fw.close()

	info.Version = "0.6.0"
	th.connectWorker(t, info, nil, "w-upd")
	waitFor(t, 3*time.Second, "machine current again", func() bool { return !u.Closed("w-upd") })
	if !u.AcceptsNewWork("w-upd") {
		t.Fatal("an updated machine takes no new work")
	}
}
