package controller

import (
	"bytes"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
)

// fakeDeployer is a deploy target's syred side as internal/worker/deploy implements it
// (protocol/deploy.go; docs/design/factory.md, "Deploys"), over a fake machine's link:
//
//   - deploy.apply: report deploy.status applying, fetch each service's artifact from the
//     hub's blob store over the link (blob.get, the data frames acked one by one,
//     blob.get.done, the bytes checked against the digest), report deploy.status
//     health_check, then answer deploy.result: succeeded, or, for a release whose health
//     it is told to fail, rolled_back with the failing service's log tail.
//   - deploy.rollback: answer deploy.result rolled_back.
//
// It never runs anything: it is the contract part b's applier must keep, as the hub
// sees it.
type fakeDeployer struct {
	t *testing.T
	w *fakeWorker

	mu      sync.Mutex
	applies []protocol.DeployApply
	// fetched are the artifacts the machine downloaded, by digest.
	fetched map[string][]byte
	// failHealth names releases (by sid) whose health gate fails here; logLine is what the
	// failing service printed (the hub redacts secret values in it).
	failHealth map[string]bool
	// healthyOnly, when set, is the one release (sid) whose health gate passes here.
	healthyOnly string
	logLine     string
	rollbacks   []protocol.DeployRollback
	gets        map[string]chan protocol.Envelope
}

func newFakeDeployer(t *testing.T, w *fakeWorker) *fakeDeployer {
	d := &fakeDeployer{t: t, w: w, fetched: map[string][]byte{}, failHealth: map[string]bool{}, gets: map[string]chan protocol.Envelope{}}
	go d.read()
	return d
}

// read routes the hub's messages: applies and rollbacks start work, download answers go
// to their download.
func (d *fakeDeployer) read() {
	for {
		select {
		case <-d.w.ctx.Done():
			return
		case env, ok := <-d.w.frames:
			if !ok {
				return
			}
			switch env.Type {
			case protocol.MsgDeployApply:
				p, err := protocol.DecodePayload[protocol.DeployApply](env)
				if err == nil {
					d.mu.Lock()
					d.applies = append(d.applies, p)
					d.mu.Unlock()
					go d.apply(p)
				}
			case protocol.MsgDeployRollback:
				p, err := protocol.DecodePayload[protocol.DeployRollback](env)
				if err == nil {
					d.mu.Lock()
					d.rollbacks = append(d.rollbacks, p)
					d.mu.Unlock()
					d.w.send(protocol.MsgDeployResult, protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeployRolledBack,
						RolledBack: true, FinishedAt: time.Now().UTC()})
				}
			case protocol.MsgBlobGetReady, protocol.MsgBlobGetDone:
				// Every download answer names its download's id.
				p, _ := protocol.DecodePayload[protocol.BlobGetAbort](env)
				d.mu.Lock()
				ch := d.gets[p.ID]
				d.mu.Unlock()
				if ch != nil {
					ch <- env
				}
			}
		}
	}
}

func (d *fakeDeployer) apply(p protocol.DeployApply) {
	started := time.Now().UTC()
	d.w.send(protocol.MsgDeployStatus, protocol.DeployStatus{DeployID: p.DeployID, State: protocol.DeployApplying, Note: "fetching artifacts", At: started})
	for _, sv := range p.Services {
		// A binary service's artifact; a compose service's images, each pulled by digest
		// like syred does: the manifest, then what it names.
		want := []string{sv.Artifact.Digest}
		if sv.Kind == protocol.ServiceCompose {
			want = nil
			for _, im := range sv.Images {
				want = append(want, im.Digest)
			}
		}
		for len(want) > 0 {
			dg := want[0]
			want = want[1:]
			data, err := d.fetch(p.DeployID, dg)
			if err != "" {
				d.w.send(protocol.MsgDeployResult, protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeployFailed,
					Error: "fetching " + dg + ": " + err, StartedAt: started, FinishedAt: time.Now().UTC()})
				return
			}
			d.mu.Lock()
			d.fetched[dg] = data
			d.mu.Unlock()
			for _, im := range sv.Images {
				if im.Digest != dg {
					continue
				}
				m, perr := oci.ParseManifest(im.MediaType, data)
				if perr != nil {
					d.t.Errorf("image %s: %v", im.Name, perr)
					continue
				}
				for _, b := range m.Blobs {
					want = append(want, string(b.Digest))
				}
			}
		}
	}
	d.w.send(protocol.MsgDeployStatus, protocol.DeployStatus{DeployID: p.DeployID, State: protocol.DeployHealthCheck, Note: "waiting for health", At: time.Now().UTC()})
	d.mu.Lock()
	fail, line := d.failHealth[p.ReleaseSID] || (d.healthyOnly != "" && d.healthyOnly != p.ReleaseSID), d.logLine
	d.mu.Unlock()
	res := protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeploySucceeded, Health: protocol.HealthPassed, StartedAt: started, FinishedAt: time.Now().UTC()}
	if fail {
		res.State, res.Health, res.RolledBack = protocol.DeployRolledBack, protocol.HealthFailed, true
		res.Error = p.Services[0].Name + " failed its health check: GET /healthz answered 500"
		res.Services = []protocol.DeployServiceResult{{Name: p.Services[0].Name, Health: protocol.HealthFailed, Error: "500"}}
		res.LogTail = "starting\n" + line + "\n"
	}
	d.w.send(protocol.MsgDeployResult, res)
}

// fetch downloads a blob over the link; the error is "" on success.
func (d *fakeDeployer) fetch(scope, digest string) ([]byte, string) {
	id := ids.UUID()
	answers := make(chan protocol.Envelope, 2)
	d.mu.Lock()
	d.gets[id] = answers
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.gets, id)
		d.mu.Unlock()
	}()
	d.w.send(protocol.MsgBlobGet, protocol.BlobGet{ID: id, Scope: scope, Digest: digest})
	var ready protocol.BlobGetReady
	select {
	case env := <-answers:
		ready, _ = protocol.DecodePayload[protocol.BlobGetReady](env)
	case <-time.After(5 * time.Second):
		return nil, "the hub did not answer"
	}
	if ready.Error != "" {
		return nil, ready.Error
	}
	var buf bytes.Buffer
	var seq uint64
	take := func(frame []byte) string {
		fid, s, data, err := protocol.DecodeBlobData(frame)
		if err != nil || fid != id {
			return ""
		}
		if s != seq+1 {
			return "a data frame out of order"
		}
		seq = s
		buf.Write(data)
		d.w.send(protocol.MsgBlobGetAck, protocol.BlobGetAck{ID: id, Seq: s})
		return ""
	}
	for {
		select {
		case frame := <-d.w.binary:
			if msg := take(frame); msg != "" {
				return nil, msg
			}
		case env := <-answers:
			// The frames were read before done: take what is queued first.
			for drained := false; !drained; {
				select {
				case frame := <-d.w.binary:
					if msg := take(frame); msg != "" {
						return nil, msg
					}
				default:
					drained = true
				}
			}
			done, _ := protocol.DecodePayload[protocol.BlobGetDone](env)
			switch {
			case done.Error != "":
				return nil, done.Error
			case done.Chunks != seq || done.Bytes != int64(buf.Len()):
				return nil, "the download is incomplete"
			}
			enc := ready.Encoding
			if enc == "" {
				enc = protocol.TransferEncodingNone
			}
			dec, derr := encoding.NewReader(bytes.NewReader(buf.Bytes()), enc, max(ready.Size, 1))
			if derr != nil {
				return nil, derr.Error()
			}
			decoded, rerr := io.ReadAll(dec)
			_ = dec.Close()
			if rerr != nil || int64(len(decoded)) != ready.Size {
				return nil, "the download is incomplete"
			}
			if string(blob.DigestOf(decoded)) != digest {
				return nil, "the bytes do not match the digest"
			}
			return decoded, ""
		case <-time.After(5 * time.Second):
			return nil, "the hub stopped sending"
		}
	}
}

func (d *fakeDeployer) applied() []protocol.DeployApply {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]protocol.DeployApply(nil), d.applies...)
}

func (d *fakeDeployer) bytesOf(digest string) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fetched[digest]
}
