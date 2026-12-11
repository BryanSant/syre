package worker

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/gitutil"

	"github.com/BryanSant/syre/internal/protocol"
	wblob "github.com/BryanSant/syre/internal/worker/blob"
	wcheck "github.com/BryanSant/syre/internal/worker/check"
	"github.com/BryanSant/syre/internal/worker/container"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	wgithost "github.com/BryanSant/syre/internal/worker/githost"
	"github.com/BryanSant/syre/internal/worker/hublink"
	wmaintenance "github.com/BryanSant/syre/internal/worker/maintenance"
	wpipeline "github.com/BryanSant/syre/internal/worker/pipeline"
	wrunbook "github.com/BryanSant/syre/internal/worker/runbook"
	wsnapshot "github.com/BryanSant/syre/internal/worker/snapshot"
)

// The factory domains' syred sides (docs/design/modules.md, "The syred handler
// registry"). Each registers its hub messages, its spooled messages and the work it
// still runs with d.handlers; the daemon adapts itself to the small Host each declares.
// A new domain's syred side is attached here and nowhere else in the daemon.

// attachModules builds the domains' syred sides and registers them.
func (d *Daemon) attachModules() {
	d.blobs = wblob.New(&d.handlers, d.logger)
	d.downloads = wblob.NewDownloader(&d.handlers, d.logger)
	d.pipelines = wpipeline.NewModule(&d.handlers, pipelineHost{d}, d.logger)
	wgithost.NewModule(&d.handlers, gitHost{d}, d.logger)
	// The checks look again at once when an apply or a rollback ended.
	changed := func() {
		if d.checks != nil {
			d.checks.Kick()
		}
	}
	d.deploys = wdeploy.NewModule(&d.handlers, deployHost{d}, wdeploy.Config{Root: filepath.Join(d.stateDir(), "deploys"), Changed: changed}, d.logger)
	d.checks = wcheck.NewModule(&d.handlers, checkHost{d}, wcheck.Config{Deployed: d.deploys.Deployed}, d.logger)
	wrunbook.NewModule(&d.handlers, runbookHost{d}, wrunbook.Config{Root: filepath.Join(d.stateDir(), "runbooks"),
		GuestCache: filepath.Join(d.stateDir(), "guests")}, d.logger)
	wmaintenance.NewModule(&d.handlers, maintenanceHost{d}, wmaintenance.Config{}, d.logger)
	d.snapshots = wsnapshot.NewModule(&d.handlers, snapshotHost{d}, d.logger)
	d.attachSessionMoves()
	d.attachChatHistory()
}

// snapshotHost is the daemon as the snapshot module needs it.
type snapshotHost struct{ d *Daemon }

func (h snapshotHost) Send(msgType string, payload any) { h.d.sendJSON(msgType, payload) }

func (h snapshotHost) Upload(ctx context.Context, scope, name, file, digest string, size int64) error {
	return h.d.blobs.Upload(ctx, scope, wblob.File{Name: name, Path: name, File: file, Digest: digest, Size: size})
}

func (h snapshotHost) Download(ctx context.Context, scope, digest, dst string) (int64, error) {
	return h.d.downloads.Download(ctx, scope, digest, dst)
}

func (h snapshotHost) StateDir() string { return h.d.stateDir() }

func (h snapshotHost) WorkdirRoot() (string, error) {
	return resolveWorkdirRoot("", h.d.cfg.AllowedRoots)
}

func (h snapshotHost) ValidateDir(dir string) (string, error) {
	return gitutil.ValidateWorkdir(dir, h.d.cfg.AllowedRoots)
}

func (h snapshotHost) Clone(ctx context.Context, remoteURL, dir string, hosted bool) error {
	return h.d.cloner().clone(ctx, remoteURL, dir, hosted)
}

// maintenanceHost is the daemon as the maintenance checks need it.
type maintenanceHost struct{ d *Daemon }

func (h maintenanceHost) Send(msgType string, payload any) { h.d.sendJSON(msgType, payload) }

// runbookHost is the daemon as the runbook module needs it.
type runbookHost struct{ d *Daemon }

func (h runbookHost) Send(msgType string, payload any) { h.d.sendJSON(msgType, payload) }

func (h runbookHost) Refusal(work string) string { return h.d.admissionRefusal(work, "") }

// hubLink is one hub connection as a domain streaming frames sees it.
type hubLink struct {
	d  *Daemon
	hc *connSession
}

func (l hubLink) Push(msgType websocket.MessageType, data []byte) bool {
	select {
	case <-l.hc.connCtx.Done():
		return false
	default:
	}
	return l.hc.queues.push(outboundMsg{msgType: msgType, data: data})
}

func (l hubLink) PushBulk(ctx context.Context, frame []byte) error {
	return l.d.sendBulkFrame(ctx, l.hc, frame)
}

func (l hubLink) Compresses() bool {
	return protocol.LinkCompresses(l.hc.peer.transport)
}

func (l hubLink) Done() <-chan struct{} { return l.hc.connCtx.Done() }

var _ hublink.Link = hubLink{}

// gitHost is the daemon as the git host's side needs it.
type gitHost struct{ d *Daemon }

// SaveCredential keeps the credential the hub minted for this machine's git with its
// identity, where `syred git-credential` reads it. The local socket and SSH transports
// never use it to link.
func (h gitHost) SaveCredential(cred string) error {
	return SaveCredential(h.d.stateDir(), h.d.cfg.WorkerID, cred)
}

func (h gitHost) Send(msgType string, payload any) { h.d.sendJSON(msgType, payload) }

func (h gitHost) Download(ctx context.Context, scope, digest, dst string) (int64, error) {
	return h.d.downloads.Download(ctx, scope, digest, dst)
}

func (h gitHost) StateDir() string { return h.d.stateDir() }

// cloner clones the repos work names that this machine has no checkout of.
func (d *Daemon) cloner() repoCloner {
	c := repoCloner{gitHelper: d.cfg.GitCredentialHelper}
	if d.downloads != nil {
		c.download = d.downloads.Download
	}
	return c
}

// pipelineHost is the daemon as the pipeline module needs it.
type pipelineHost struct{ d *Daemon }

func (h pipelineHost) Send(msgType string, payload any) { h.d.sendJSON(msgType, payload) }

func (h pipelineHost) Clone(ctx context.Context, remoteURL, dir string, hosted bool) error {
	return h.d.cloner().clone(ctx, remoteURL, dir, hosted)
}

func (h pipelineHost) Refusal(work string) string { return h.d.admissionRefusal(work, "") }

func (h pipelineHost) WorkdirRoot() (string, []string, error) {
	root, err := resolveWorkdirRoot("", h.d.cfg.AllowedRoots)
	return root, h.d.cfg.AllowedRoots, err
}

// Machine is this machine as a pipeline's requires see it.
func (h pipelineHost) Machine() wpipeline.Machine {
	d := h.d
	m := wpipeline.Machine{ID: d.cfg.WorkerID, Name: d.cfg.Name, HostGroup: d.cfg.HostGroup, OS: runtime.GOOS, Arch: runtime.GOARCH}
	if f, ok := d.cachedFacts(); ok {
		m.RAMMB, m.Tools = f.RAMTotalMB, f.Tools
		for _, g := range f.GPUs {
			if !g.Integrated {
				m.GPU = true
			}
		}
		if rt, ok := container.Preferred(f.ContainerRuntimes); ok {
			m.Container = &rt
		}
	}
	return m
}

// Upload puts a passed run's artifacts into the hub's blob store.
func (h pipelineHost) Upload(ctx context.Context, runID string, arts []wpipeline.Artifact) error {
	for _, a := range arts {
		if err := h.d.blobs.Upload(ctx, runID, wblob.File{Name: a.Name, Path: a.Path, File: a.File, Digest: string(a.Digest), Size: a.Size}); err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
	}
	return nil
}

// deployHost is the daemon as the deploy applier needs it.
type deployHost struct{ d *Daemon }

func (h deployHost) Send(msgType string, payload any) { h.d.sendJSON(msgType, payload) }

func (h deployHost) Refusal(work string) string { return h.d.admissionRefusal(work, "") }

func (h deployHost) Download(ctx context.Context, scope, digest, dst string) (int64, error) {
	return h.d.downloads.Download(ctx, scope, digest, dst)
}

// checkHost is the daemon as the checks need it.
type checkHost struct{ d *Daemon }

func (h checkHost) Send(msgType string, payload any) { h.d.sendJSON(msgType, payload) }
