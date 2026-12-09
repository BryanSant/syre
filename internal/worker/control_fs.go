package worker

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// attachFSHandlers registers the filesystem messages: list, roots, read, image, upload
// and artifact fetch. Each answers from its own goroutine.
func (d *Daemon) attachFSHandlers() {
	d.handlers.Handle(protocol.MsgFSList, d.recvFSList)
	d.handlers.Handle(protocol.MsgFSRoots, d.recvFSRoots)
	d.handlers.Handle(protocol.MsgFSRead, d.recvFSRead)
	d.handlers.Handle(protocol.MsgFSImage, d.recvFSImage)
	d.handlers.Handle(protocol.MsgFileUpload, d.recvFileUpload)
	d.handlers.Handle(protocol.MsgArtifactFetch, d.recvArtifactFetch)
}

// recvFSList answers with a directory's entries.
func (d *Daemon) recvFSList(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.FSListRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.FSListRequest) {
		d.sendJSONWithID(protocol.MsgFSListResult, reqID, d.handleFSList(req))
	}(env.ID, p)
}

// recvFSRoots answers with the machine's filesystem roots.
func (d *Daemon) recvFSRoots(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.FSRootsRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.FSRootsRequest) {
		d.sendJSONWithID(protocol.MsgFSRoots, reqID, fsRoots(req))
	}(env.ID, p)
}

// recvFSRead answers with a file's text, within allowed_roots.
func (d *Daemon) recvFSRead(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.FSReadRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.FSReadRequest) {
		d.sendJSONWithID(protocol.MsgFSRead, reqID, fsRead(req, d.cfg.AllowedRoots))
	}(env.ID, p)
}

// recvFSImage answers with an image file, within allowed_roots.
func (d *Daemon) recvFSImage(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.FSImageRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.FSImageRequest) {
		d.sendJSONWithID(protocol.MsgFSImage, reqID, fsImage(req, d.cfg.AllowedRoots))
	}(env.ID, p)
}

// recvFileUpload saves an uploaded attachment to the session's scratch folder.
func (d *Daemon) recvFileUpload(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.FileUploadRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.FileUploadRequest) {
		d.sendJSONWithID(protocol.MsgFileUploadResult, reqID, d.handleFileUpload(req))
	}(env.ID, p)
}

// recvArtifactFetch answers with an artifact (a file, a chat's stderr tail or a task's
// terminal log).
func (d *Daemon) recvArtifactFetch(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ArtifactFetchRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.ArtifactFetchRequest) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		host := ArtifactHost{AllowedRoots: d.cfg.AllowedRoots}
		if d.chat != nil {
			host.Stderr = d.chat.StderrTail
		}
		if d.runner != nil {
			host.Log = d.runner.TerminalLog
		}
		d.sendJSONWithID(protocol.MsgArtifactFetchResult, reqID, FetchArtifact(ctx, host, req))
	}(env.ID, p)
}
