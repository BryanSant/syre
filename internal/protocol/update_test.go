package protocol

import (
	"encoding/json/v2"
	"testing"
)

// TestUpdateProtocolFrozen pins the wire form of the self-update messages: a hub must be
// able to update a syred built from any earlier release (update.go). If this fails, you
// changed the frozen surface; add optional fields instead.
func TestUpdateProtocolFrozen(t *testing.T) {
	names := map[string]string{
		MsgWorkerUpdate:             "worker.update",
		MsgWorkerUpdateChunkRequest: "worker.update.chunk.request",
		MsgWorkerUpdateChunk:        "worker.update.chunk",
		MsgWorkerUpdateStatus:       "worker.update.status",
	}
	for got, want := range names {
		if got != want {
			t.Errorf("message %q renamed from %q", got, want)
		}
	}
	cases := []struct {
		v    any
		want string
	}{
		{WorkerUpdate{Version: "0.6.0", Archive: "a.tar.gz", Size: 3, Sums: "s", SumsSig: "g", GraceSeconds: 5},
			`{"version":"0.6.0","archive":"a.tar.gz","size":3,"sums":"s","sums_sig":"g","grace_seconds":5}`},
		{WorkerUpdateChunkRequest{Version: "0.6.0", Archive: "a", Offset: 7, Length: 9},
			`{"version":"0.6.0","archive":"a","offset":7,"length":9}`},
		{WorkerUpdateChunk{Version: "0.6.0", Archive: "a", Offset: 1, Data: []byte("hi"), EOF: true},
			`{"version":"0.6.0","archive":"a","offset":1,"data":"aGk=","eof":true}`},
		{WorkerUpdateStatus{Version: "0.6.0", State: UpdateStateFailed, Error: "x"},
			`{"version":"0.6.0","state":"failed","error":"x"}`},
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.v, JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != c.want {
			t.Errorf("%T wire form changed:\n got  %s\n want %s", c.v, raw, c.want)
		}
	}
	for s, want := range map[string]string{
		UpdateStateDownloading: "downloading", UpdateStateVerifying: "verifying",
		UpdateStateStopping: "stopping", UpdateStateRestarting: "restarting",
		UpdateStateFailed: "failed", UpdateStateUnsupported: "unsupported",
	} {
		if s != want {
			t.Errorf("state %q renamed from %q", s, want)
		}
	}
}
