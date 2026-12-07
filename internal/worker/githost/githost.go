// Package githost is the git host's syred side (docs/design/githost.md): it keeps the
// machine credential the hub sends a machine it attaches to itself (githost.credential),
// which `syred git-credential` hands git for the clones of the hub's hosted repos (a
// machine that joined with a code already has its credential and gets none), and it
// keeps this machine's mirrors of hosted repos (githost.mirror, mirror.go).
package githost

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// Host is what the module needs of the daemon.
type Host interface {
	// SaveCredential keeps cred as this machine's credential, with its identity.
	SaveCredential(cred string) error
	// Send sends a message to the hub (spooled for the types the module spools).
	Send(msgType string, payload any)
	// Download fetches the hub's blob digest into the file dst, for scope.
	Download(ctx context.Context, scope, digest, dst string) (int64, error)
	// StateDir is syred's state directory (the mirrors are under it).
	StateDir() string
}

// Module keeps the credentials the hub sends and this machine's mirrors.
type Module struct {
	host   Host
	logger *slog.Logger

	// mu serializes the syncs of each mirror (by repo id).
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewModule returns the module, registered with r.
func NewModule(r *hublink.Registry, host Host, logger *slog.Logger) *Module {
	if logger == nil {
		logger = slog.Default()
	}
	m := &Module{host: host, logger: logger, locks: map[string]*sync.Mutex{}}
	r.Handle(protocol.MsgGitCredential, m.onCredential)
	r.Handle(protocol.MsgGitMirror, m.onMirror)
	r.Spool(protocol.MsgGitMirrorSynced, spool.ClassFinalStatus)
	return m
}

func (m *Module) onCredential(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.GitCredential](env)
	if err != nil || p.Credential == "" {
		m.logger.Warn("ignoring an invalid githost.credential", "err", err)
		return
	}
	if err := m.host.SaveCredential(string(p.Credential)); err != nil {
		m.logger.Warn("keep the git credential the hub sent failed", "err", err)
		return
	}
	m.logger.Info("kept the hub's git credential for its hosted repos")
}

// onMirror syncs a mirror in the background (a handler must not block) and answers.
func (m *Module) onMirror(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.GitMirror](env)
	if err != nil || p.SyncID == "" || p.RepoID == "" {
		m.logger.Warn("ignoring an invalid githost.mirror", "err", err)
		return
	}
	go func() {
		unlock := m.lock(p.RepoID)
		res := Mirror(ctx, filepath.Join(m.host.StateDir(), MirrorsDir), p, m.host.Download)
		unlock()
		if res.Error != "" {
			m.logger.Warn("mirror sync failed", "repo_id", p.RepoID, "dir", res.Path, "missing", res.Missing, "err", res.Error)
		} else {
			m.logger.Info("mirror synced", "repo_id", p.RepoID, "dir", res.Path, "refs", len(res.Refs))
		}
		m.host.Send(protocol.MsgGitMirrorSynced, res)
	}()
}

func (m *Module) lock(repoID string) func() {
	m.mu.Lock()
	l := m.locks[repoID]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[repoID] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}
