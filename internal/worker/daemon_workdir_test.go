package worker

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// workdirReply sends one workdir request through handleControlMessage and returns the
// reply's payload.
func workdirReply[Res any](t *testing.T, d *Daemon, msgType string, req any) Res {
	t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "req-1", req)
	if err != nil {
		t.Fatal(err)
	}
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	d.handleControlMessage(context.Background(), env)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		msg, ok := d.queues.popControl()
		if !ok {
			continue
		}
		var got protocol.Envelope
		if err := json.Unmarshal(msg.data, &got); err != nil {
			t.Fatal(err)
		}
		if got.ID != "req-1" {
			t.Fatalf("reply id %q", got.ID)
		}
		res, err := protocol.DecodePayload[Res](got)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	t.Fatal("no reply")
	var zero Res
	return zero
}

// Git and checkpoint requests are refused outside allowed_roots, answered inside them,
// and an operation's own error is the reply's error.
func TestWorkdirRequestsAreConfinedAndAnswered(t *testing.T) {
	repo := initGitRepo(t)
	d := &Daemon{logger: discardLogger()}
	d.cfg.AllowedRoots = []string{filepath.Dir(repo)}
	d.queues = newConnQueues()
	d.attachControlHandlers()

	outside := t.TempDir()
	if res := workdirReply[protocol.GitInfoResult](t, d, protocol.MsgGitInfo, protocol.GitInfoRequest{Workdir: outside}); res.Error == "" {
		t.Fatalf("outside allowed_roots answered: %+v", res)
	}
	if res := workdirReply[protocol.GitInspectResult](t, d, protocol.MsgGitInspect, protocol.GitInspectRequest{Workdir: repo}); res.Error != "" || res.Files == nil {
		t.Fatalf("inspect = %+v", res)
	}
	if res := workdirReply[protocol.CheckpointRevertResult](t, d, protocol.MsgCheckpointRevert, protocol.CheckpointRevertRequest{Workdir: repo, Ref: "refs/syre/nope"}); res.OK || res.Error == "" {
		t.Fatalf("revert to a missing checkpoint = %+v", res)
	}
	res := workdirReply[protocol.GitCheckoutCleanupResult](t, d, protocol.MsgGitCheckoutCleanup, protocol.GitCheckoutCleanupRequest{Workdir: repo})
	if res.OK || res.Error == "" {
		t.Fatalf("cleanup of a folder that is not a checkout = %+v", res)
	}
}
