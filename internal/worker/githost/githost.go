// Package githost is the git host's syred side (docs/design/githost.md): it keeps the
// machine credential the hub sends a machine it attaches to itself (githost.credential),
// which `syred git-credential` hands git for the clones of the hub's hosted repos. A
// machine that joined with a code already has its credential and gets none.
package githost

import (
	"context"
	"log/slog"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/hublink"
)

// Host is what the module needs of the daemon.
type Host interface {
	// SaveCredential keeps cred as this machine's credential, with its identity.
	SaveCredential(cred string) error
}

// Module keeps the credentials the hub sends.
type Module struct {
	host   Host
	logger *slog.Logger
}

// NewModule returns the module, registered with r.
func NewModule(r *hublink.Registry, host Host, logger *slog.Logger) *Module {
	if logger == nil {
		logger = slog.Default()
	}
	m := &Module{host: host, logger: logger}
	r.Handle(protocol.MsgGitCredential, m.onCredential)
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
