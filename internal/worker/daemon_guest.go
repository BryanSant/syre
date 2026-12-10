package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
)

const (
	guestChunkSize    = 1 << 20
	guestChunkTimeout = 60 * time.Second
)

type guestBinaryStreams struct {
	mu      sync.Mutex
	streams map[string]chan protocol.GuestBinaryChunk
}

func (g *guestBinaryStreams) open(bootstrapID string) chan protocol.GuestBinaryChunk {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.streams == nil {
		g.streams = map[string]chan protocol.GuestBinaryChunk{}
	}
	ch := make(chan protocol.GuestBinaryChunk, 4)
	g.streams[bootstrapID] = ch
	return ch
}

func (g *guestBinaryStreams) close(bootstrapID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.streams, bootstrapID)
}

func (g *guestBinaryStreams) deliver(c protocol.GuestBinaryChunk) {
	g.mu.Lock()
	ch := g.streams[c.BootstrapID]
	g.mu.Unlock()
	if ch != nil {
		select {
		case ch <- c:
		default:
		}
	}
}

func (d *Daemon) handleGuestMessage(daemonCtx context.Context, env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgGuestList:
		req, err := protocol.DecodePayload[protocol.GuestListRequest](env)
		if err != nil {
			d.sendJSONWithID(protocol.MsgGuestListResult, env.ID, protocol.GuestListResult{Error: err.Error()})
			return true
		}
		go d.handleGuestList(daemonCtx, env.ID, req)
		return true

	case protocol.MsgGuestBootstrap:
		req, err := protocol.DecodePayload[protocol.GuestBootstrapRequest](env)
		if err != nil {
			d.sendJSONWithID(protocol.MsgGuestBootstrapResult, env.ID, protocol.GuestBootstrapResult{Error: err.Error()})
			return true
		}
		go d.handleGuestBootstrap(daemonCtx, env.ID, req)
		return true

	case protocol.MsgGuestBinaryChunk:
		if c, err := protocol.DecodePayload[protocol.GuestBinaryChunk](env); err == nil {
			d.guestStreams.deliver(c)
		}
		return true

	case protocol.MsgGuestStart:
		req, err := protocol.DecodePayload[protocol.GuestActionRequest](env)
		if err != nil {
			d.sendJSONWithID(protocol.MsgGuestStartResult, env.ID, protocol.GuestActionResult{Error: err.Error()})
			return true
		}
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 45*time.Second)
			defer cancel()
			if err := guest.StartGuest(ctx, d.stateDir(), req.WorkerID); err != nil {
				d.sendJSONWithID(protocol.MsgGuestStartResult, env.ID, protocol.GuestActionResult{Error: err.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgGuestStartResult, env.ID, protocol.GuestActionResult{OK: true})
		}()
		return true

	case protocol.MsgGuestStop:
		req, err := protocol.DecodePayload[protocol.GuestActionRequest](env)
		if err != nil {
			d.sendJSONWithID(protocol.MsgGuestStopResult, env.ID, protocol.GuestActionResult{Error: err.Error()})
			return true
		}
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 30*time.Second)
			defer cancel()
			if err := guest.StopGuest(ctx, d.stateDir(), req.WorkerID); err != nil {
				d.sendJSONWithID(protocol.MsgGuestStopResult, env.ID, protocol.GuestActionResult{Error: err.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgGuestStopResult, env.ID, protocol.GuestActionResult{OK: true})
		}()
		return true

	case protocol.MsgGuestStatus:
		req, err := protocol.DecodePayload[protocol.GuestActionRequest](env)
		if err != nil {
			d.sendJSONWithID(protocol.MsgGuestStatusResult, env.ID, protocol.GuestActionResult{Error: err.Error()})
			return true
		}
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 30*time.Second)
			defer cancel()
			out, err := guest.StatusGuest(ctx, d.stateDir(), req.WorkerID)
			if err != nil {
				d.sendJSONWithID(protocol.MsgGuestStatusResult, env.ID, protocol.GuestActionResult{Error: err.Error(), Output: out})
				return
			}
			d.sendJSONWithID(protocol.MsgGuestStatusResult, env.ID, protocol.GuestActionResult{OK: true, Output: out})
		}()
		return true

	case protocol.MsgGuestRemove:
		req, err := protocol.DecodePayload[protocol.GuestActionRequest](env)
		if err != nil {
			d.sendJSONWithID(protocol.MsgGuestRemoveResult, env.ID, protocol.GuestActionResult{Error: err.Error()})
			return true
		}
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 30*time.Second)
			defer cancel()
			if err := guest.RemoveGuest(ctx, d.stateDir(), req.WorkerID); err != nil {
				d.sendJSONWithID(protocol.MsgGuestRemoveResult, env.ID, protocol.GuestActionResult{Error: err.Error()})
				return
			}
			if hubkey.ValidHubID(req.HubID) && hubkey.ValidWorkerID(req.WorkerID) {
				// The guest is gone either way; a hub key left authorized is worth a warning.
				if _, _, err := hubkey.Uninstall(req.HubID, req.WorkerID); err != nil {
					d.logger.Warn("guest removed, but its hub key could not be uninstalled", "worker_id", req.WorkerID, "err", err)
				}
			}
			d.sendJSONWithID(protocol.MsgGuestRemoveResult, env.ID, protocol.GuestActionResult{OK: true})
		}()
		return true
	}
	return false
}

func (d *Daemon) handleGuestList(daemonCtx context.Context, reqID string, req protocol.GuestListRequest) {
	ctx, cancel := context.WithTimeout(daemonCtx, 5*time.Second)
	defer cancel()
	discovered := guest.ListAll(ctx, d.stateDir())
	out := make([]protocol.GuestInfo, 0, len(discovered))
	for _, g := range discovered {
		if len(req.Kinds) > 0 && !slices.Contains(req.Kinds, string(g.Kind)) {
			continue
		}
		out = append(out, protocol.GuestInfo{
			Kind:           string(g.Kind),
			Target:         g.Target,
			Label:          g.Label,
			OS:             g.OS,
			Arch:           g.Arch,
			State:          g.State,
			IsDefault:      g.IsDefault,
			IsDevContainer: g.IsDevContainer,
			WorkerID:       g.WorkerID,
		})
	}
	d.sendJSONWithID(protocol.MsgGuestListResult, reqID, protocol.GuestListResult{Guests: out})
}

func (d *Daemon) handleGuestBootstrap(daemonCtx context.Context, reqID string, req protocol.GuestBootstrapRequest) {
	ctx, cancel := context.WithTimeout(daemonCtx, 3*time.Minute)
	defer cancel()

	drv := guest.DriverFor(guest.Kind(req.Kind))
	if drv == nil {
		d.sendJSONWithID(protocol.MsgGuestBootstrapResult, reqID, protocol.GuestBootstrapResult{
			BootstrapID: req.BootstrapID,
			Error:       fmt.Sprintf("unsupported guest runtime %q on %s", req.Kind, runtime.GOOS),
		})
		return
	}

	res, err := guest.Bootstrap(ctx, guest.BootstrapOptions{
		Driver:     drv,
		Target:     req.Target,
		User:       req.User,
		Name:       req.Name,
		HostGroup:  req.HostGroup,
		StateDir:   d.stateDir(),
		Sandbox:    req.Sandbox,
		EnableMock: req.EnableMock,
		AcquireBinary: func(bctx context.Context, goos, goarch string) (io.ReadCloser, error) {
			return d.pullGuestBinaryFromHub(bctx, req.BootstrapID, goos, goarch)
		},
		OnStage: func(stage, label string, status protocol.StageStatus, detail string) {
			d.sendJSON(protocol.MsgGuestBootstrapStage, protocol.GuestBootstrapStage{
				BootstrapID: req.BootstrapID,
				Stage:       stage,
				Label:       label,
				Status:      status,
				Detail:      detail,
			})
		},
	})
	if err != nil {
		d.sendJSONWithID(protocol.MsgGuestBootstrapResult, reqID, protocol.GuestBootstrapResult{
			BootstrapID: req.BootstrapID,
			Error:       err.Error(),
		})
		return
	}

	// If the hub provided its SSH key, allow the guest worker ID in authorized_keys so
	// `ssh <host> "syred attach <guest-id>"` is permitted by the forced command.
	if hubkey.ValidHubID(req.HubID) && strings.TrimSpace(req.HubPublicKey) != "" {
		if exe, eerr := os.Executable(); eerr == nil {
			if _, kerr := hubkey.Install(hubkey.Entry{
				HubID:     req.HubID,
				PublicKey: req.HubPublicKey,
				Exe:       exe,
				GOOS:      runtime.GOOS,
				WorkerID:  res.Entry.WorkerID,
			}); kerr != nil {
				d.logger.Warn("allow guest worker in authorized_keys failed", "worker_id", res.Entry.WorkerID, "err", kerr)
			}
		}
	}

	d.sendJSONWithID(protocol.MsgGuestBootstrapResult, reqID, protocol.GuestBootstrapResult{
		BootstrapID:    req.BootstrapID,
		OK:             true,
		WorkerID:       res.Entry.WorkerID,
		Name:           res.Entry.Name,
		OS:             res.OS,
		Arch:           res.Arch,
		Exe:            res.Entry.Exe,
		ServiceMode:    res.ServiceMode,
		HooksInstalled: res.HooksInstalled,
	})
}

func (d *Daemon) pullGuestBinaryFromHub(ctx context.Context, bootstrapID, goos, goarch string) (io.ReadCloser, error) {
	tmp, err := scratch.CreateTemp("syre-guest-bin-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	// The transfer's own error is returned; the temp file is thrown away.
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	ch := d.guestStreams.open(bootstrapID)
	defer d.guestStreams.close(bootstrapID)

	h := sha256.New()
	var offset int64
	var expectedSHA string
	for {
		d.sendJSON(protocol.MsgGuestBinaryRequest, protocol.GuestBinaryRequest{
			BootstrapID: bootstrapID,
			OS:          goos,
			Arch:        goarch,
			Offset:      offset,
			Length:      guestChunkSize,
		})
		timer := time.NewTimer(guestChunkTimeout)
		var chunk protocol.GuestBinaryChunk
		select {
		case <-ctx.Done():
			timer.Stop()
			cleanup()
			return nil, ctx.Err()
		case <-timer.C:
			cleanup()
			return nil, fmt.Errorf("timed out waiting for guest binary chunk at offset %d", offset)
		case chunk = <-ch:
			timer.Stop()
		}
		if chunk.Error != "" {
			cleanup()
			return nil, fmt.Errorf("hub binary transfer failed: %s", chunk.Error)
		}
		if chunk.Offset != offset {
			cleanup()
			return nil, fmt.Errorf("unexpected chunk offset %d (want %d)", chunk.Offset, offset)
		}
		if chunk.SHA256 != "" {
			expectedSHA = strings.ToLower(strings.TrimSpace(chunk.SHA256))
		}
		if len(chunk.Data) > 0 {
			if _, err := tmp.Write(chunk.Data); err != nil {
				cleanup()
				return nil, err
			}
			_, _ = h.Write(chunk.Data) // a hash.Hash's Write never returns an error
			offset += int64(len(chunk.Data))
		}
		if chunk.EOF {
			break
		}
	}
	if expectedSHA != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if got != expectedSHA {
			cleanup()
			return nil, fmt.Errorf("guest binary checksum mismatch: got %s, want %s", got, expectedSHA)
		}
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, err
	}
	return &tempFileReadCloser{f: tmp, path: tmpPath}, nil
}

type tempFileReadCloser struct {
	f    *os.File
	path string
}

func (t *tempFileReadCloser) Read(p []byte) (int, error) { return t.f.Read(p) }
func (t *tempFileReadCloser) Close() error {
	err := t.f.Close()
	_ = os.Remove(t.path) // one left behind, the next syred's scratch.Own removes
	return err
}
