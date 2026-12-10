package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	wblob "github.com/BryanSant/syre/internal/worker/blob"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// An agent's session file follows its chat to another machine (a machine switch; the
// message flow is in internal/protocol/agentsession.go): this machine exports the file of
// a chat that ran here, or puts one in place for a chat about to open here.

// sessionMoveTimeout bounds one export or import (an upload or download of one file).
const sessionMoveTimeout = 5 * time.Minute

// attachSessionMoves registers the session move messages.
func (d *Daemon) attachSessionMoves() {
	d.handlers.Handle(protocol.MsgAgentSessionExport, func(ctx context.Context, env protocol.Envelope) {
		p, err := protocol.DecodePayload[protocol.AgentSessionExport](env)
		go func() {
			res := protocol.AgentSessionExportResult{}
			if err != nil {
				res.Error = err.Error()
			} else {
				res = d.exportAgentSession(ctx, p)
			}
			d.sendJSONWithID(protocol.MsgAgentSessionExportResult, env.ID, res)
		}()
	})
	d.handlers.Handle(protocol.MsgAgentSessionImport, func(ctx context.Context, env protocol.Envelope) {
		p, err := protocol.DecodePayload[protocol.AgentSessionImport](env)
		go func() {
			res := protocol.AgentSessionImportResult{}
			if err != nil {
				res.Error = err.Error()
			} else {
				res = d.importAgentSession(ctx, p)
			}
			d.sendJSONWithID(protocol.MsgAgentSessionImportResult, env.ID, res)
		}()
	})
}

func (d *Daemon) exportAgentSession(ctx context.Context, p protocol.AgentSessionExport) protocol.AgentSessionExportResult {
	ctx, cancel := context.WithTimeout(ctx, sessionMoveTimeout)
	defer cancel()
	dir, err := chat.SessionConfigDir(p.Agent, d.stateDir(), p.ChatID, p.HostSpecific)
	if errors.Is(err, chat.ErrSessionFileUnsupported) {
		return protocol.AgentSessionExportResult{Unsupported: true, Error: err.Error()}
	}
	if err != nil {
		return protocol.AgentSessionExportResult{Error: err.Error()}
	}
	path, rel, err := chat.FindSessionFile(p.Agent, dir, p.SessionID)
	switch {
	case errors.Is(err, chat.ErrSessionFileUnsupported):
		return protocol.AgentSessionExportResult{Unsupported: true, Error: err.Error()}
	case errors.Is(err, chat.ErrNoSessionFile):
		return protocol.AgentSessionExportResult{Missing: true, Error: err.Error()}
	case err != nil:
		return protocol.AgentSessionExportResult{Error: err.Error()}
	}
	digest, size, err := fileDigest(path)
	if err != nil {
		return protocol.AgentSessionExportResult{Error: err.Error()}
	}
	if err := d.blobs.Upload(ctx, p.OpID, wblob.File{Name: "agent session", Path: rel, File: path, Digest: digest, Size: size}); err != nil {
		return protocol.AgentSessionExportResult{Error: err.Error()}
	}
	return protocol.AgentSessionExportResult{OK: true, File: &protocol.AgentSessionFile{Digest: digest, Size: size, Rel: rel}}
}

func (d *Daemon) importAgentSession(ctx context.Context, p protocol.AgentSessionImport) protocol.AgentSessionImportResult {
	ctx, cancel := context.WithTimeout(ctx, sessionMoveTimeout)
	defer cancel()
	fail := func(err error) protocol.AgentSessionImportResult {
		return protocol.AgentSessionImportResult{Error: err.Error()}
	}
	dir, err := chat.SessionConfigDir(p.Agent, d.stateDir(), p.ChatID, p.HostSpecific)
	if err != nil {
		return fail(err)
	}
	cwd, err := chat.ResolveCwd(p.Cwd)
	if err != nil {
		return fail(err)
	}
	tmp, err := scratch.MkdirTemp("syre-session-import-")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }() // in place (or useless) by then
	file := filepath.Join(tmp, "session")
	if _, err := d.downloads.Download(ctx, p.OpID, p.File.Digest, file); err != nil {
		return fail(err)
	}
	f, err := os.Open(file)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = f.Close() }() // read-only
	dst, err := chat.PlaceSessionFile(p.Agent, dir, cwd, p.SessionID, p.File.Rel, f)
	if err != nil {
		return fail(err)
	}
	return protocol.AgentSessionImportResult{OK: true, Path: dst}
}

// fileDigest is a file's blob digest and size.
func fileDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }() // read-only
	d, size, err := blob.DigestReader(f)
	return string(d), size, err
}
