package githost

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// Mirrors (docs/design/githost.md, "Mirrors"): a hosted repo may be mirrored to one
// machine, whose syred keeps a bare copy at <state dir>/mirrors/<project sid>/<repo
// sid>.git, ref for ref equal to the hub's. After each RefsUpdated the hub writes a git
// bundle of what the mirror lacks (incremental against the refs it last confirmed) into
// its blob store and sends githost.mirror; syred downloads the bundle over its link
// (blob.get), unbundles it, moves its refs in one transaction and answers
// githost.mirror.synced. Everything travels on the link, so a machine that cannot reach
// the hub's HTTP port (one the hub attaches to over SSH) mirrors too. A machine offline
// gets the pending sync when it links.

// MirrorState is where a repo's mirror is.
type MirrorState string

const (
	// MirrorPending: a sync was asked for and not answered (the machine may be offline).
	MirrorPending MirrorState = "pending"
	// MirrorSynced: the mirror confirmed the refs it was sent.
	MirrorSynced MirrorState = "synced"
	// MirrorFailed: the last sync failed; the next push or link tries again.
	MirrorFailed MirrorState = "failed"
)

// Mirror is a hosted repo's mirror as the domain records it.
type Mirror struct {
	RepoID    string
	MachineID string
	State     MirrorState
	// SyncID is the sync last asked for, Bundle its bundle's digest ("" for none), Wanted
	// the refs it asked for and Head the HEAD branch.
	SyncID string
	Bundle string
	Wanted Refs
	Head   string
	// Synced are the refs the mirror last confirmed.
	Synced Refs
	// Path is the mirror on the machine, as it last said.
	Path  string
	Error string
	// RequestedAt is when the sync in Wanted was asked for; SyncedAt when the mirror last
	// confirmed a sync.
	RequestedAt time.Time
	SyncedAt    time.Time
}

// MirrorRequest is a sync the hub asks a mirror for.
type MirrorRequest struct {
	SyncID string
	Bundle string
	Wanted Refs
	Head   string
	At     time.Time
}

// MirrorResult is how a sync ended. Synced nil keeps the refs recorded before.
type MirrorResult struct {
	State  MirrorState
	Synced Refs
	Path   string
	Error  string
	At     time.Time
}

// MirrorView is a repo's mirror as people see it (the repo views, the mirror REST).
type MirrorView struct {
	MachineID string `json:"machine_id"`
	// Machine is the machine's name ("" when the fleet no longer has it).
	Machine string      `json:"machine,omitempty"`
	State   MirrorState `json:"state"`
	Path    string      `json:"path,omitempty"`
	Error   string      `json:"error,omitempty"`
	// RequestedAt is when the hub last asked the mirror to catch up; SyncedAt when it
	// last confirmed. A pending or failed mirror lags the hub since RequestedAt.
	RequestedAt time.Time `json:"requested_at,omitzero"`
	SyncedAt    time.Time `json:"synced_at,omitzero"`
}

// mirrors reports whether the hub keeps mirrors (it hosts repos, has machines and a blob
// store for the bundles).
func (s *Service) mirrors() bool {
	return s.fleet != nil && s.machines != nil && s.blobs != nil && s.dir != ""
}

func (s *Service) mirrorView(ctx context.Context, m Mirror) MirrorView {
	v := MirrorView{MachineID: m.MachineID, State: m.State, Path: m.Path, Error: m.Error, RequestedAt: m.RequestedAt, SyncedAt: m.SyncedAt}
	if mm, ok := s.fleet.Machine(ctx, m.MachineID); ok {
		v.Machine = mm.Name
	}
	return v
}

// Mirror is the hosted repo's mirror (ok false: it has none).
func (s *Service) Mirror(ctx context.Context, repoID string) (MirrorView, bool, error) {
	if !s.mirrors() {
		return MirrorView{}, false, nil
	}
	m, err := s.store.GetMirror(ctx, repoID)
	if errors.Is(err, ErrNotFound) {
		return MirrorView{}, false, nil
	}
	if err != nil {
		return MirrorView{}, false, err
	}
	return s.mirrorView(ctx, m), true, nil
}

// SetMirror mirrors the hosted repo to the machine machineRef (an id, sid or name) and
// asks it to catch up at once; "" stops mirroring (the copy on the machine stays).
func (s *Service) SetMirror(ctx context.Context, repoID, machineRef string) (MirrorView, bool, error) {
	if _, err := s.Get(ctx, repoID); err != nil {
		return MirrorView{}, false, err
	}
	if machineRef == "" {
		if err := s.store.DeleteMirror(ctx, repoID); err != nil {
			return MirrorView{}, false, err
		}
		return MirrorView{}, false, nil
	}
	if !s.mirrors() {
		return MirrorView{}, false, fmt.Errorf("%w: this hub keeps no mirrors (it has no blob store)", ErrInvalid)
	}
	m, err := s.machines.Machine(ctx, machineRef)
	if err != nil {
		return MirrorView{}, false, err
	}
	if err := s.store.SetMirror(ctx, repoID, m.ID); err != nil {
		return MirrorView{}, false, err
	}
	s.logger.Info("hosted repo mirrored", "repo_id", repoID, "machine", m.Name)
	if err := s.requestMirror(ctx, repoID, false); err != nil {
		s.logger.Warn("ask a new mirror to catch up failed", "repo_id", repoID, "err", err)
	}
	return s.Mirror(ctx, repoID)
}

// OnRefsUpdated asks the repo's mirror to catch up with the push (subscriber
// githost.mirror-pushed-refs). Idempotent: a mirror already asked for these refs, or
// holding them, is left alone.
func (s *Service) OnRefsUpdated(ctx context.Context, _ events.Meta, ev RefsUpdated) error {
	if !s.mirrors() || ev.Polled {
		return nil
	}
	if _, err := s.store.GetMirror(ctx, ev.RepoID); errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return s.requestMirror(ctx, ev.RepoID, false)
}

// requestMirror asks the repo's mirror for the refs the repo has now: a bundle of what it
// lacks goes into the blob store, the request is recorded, and githost.mirror goes to the
// machine when it is linked (else when it links). resend asks again even when the same
// refs were asked for already (the machine just linked).
func (s *Service) requestMirror(ctx context.Context, repoID string, resend bool) error {
	defer s.lock("mirror:" + repoID)()
	m, err := s.store.GetMirror(ctx, repoID)
	if err != nil {
		return err
	}
	r, err := s.store.Get(ctx, repoID)
	if err != nil {
		return err
	}
	dir := s.Path(r)
	refs, err := snapshot(ctx, dir)
	if err != nil {
		return err
	}
	head, _ := Head(ctx, dir) //nolint:errcheck // a repo without a HEAD branch leaves the mirror's HEAD as it is
	switch m.State {
	case MirrorSynced:
		if maps.Equal(refs, m.Synced) {
			return nil
		}
	case MirrorPending:
		if !resend && maps.Equal(refs, m.Wanted) {
			return nil
		}
	case MirrorFailed:
	}
	digest, size, err := s.mirrorBundle(ctx, dir, m.Synced)
	if err != nil {
		if ferr := s.store.FinishMirror(ctx, repoID, m.SyncID, MirrorResult{State: MirrorFailed, Error: "the hub could not bundle the repo: " + err.Error(), At: time.Now().UTC()}); ferr != nil {
			s.logger.Warn("record a mirror's failure failed", "repo_id", repoID, "err", ferr)
		}
		return err
	}
	req := MirrorRequest{SyncID: ids.UUID(), Bundle: digest, Wanted: refs, Head: head, At: time.Now().UTC()}
	if err := s.store.RequestMirror(ctx, repoID, req); err != nil {
		return err
	}
	msg := protocol.GitMirror{SyncID: req.SyncID, RepoID: repoID, Dir: r.Dir, Refs: refs, Head: head}
	if digest != "" {
		msg.Bundle = &protocol.GitMirrorBundle{Digest: digest, Size: size}
	}
	switch err := s.fleet.Send(m.MachineID, protocol.MsgGitMirror, msg); {
	case err == nil:
	case errors.Is(err, fleet.ErrNoLink), errors.Is(err, fleet.ErrBusy):
		s.logger.Info("a mirror's machine is not linked; it syncs when it links", "repo_id", repoID, "machine", m.MachineID)
	default:
		return err
	}
	return nil
}

// mirrorBundle bundles what a mirror holding have lacks into the blob store: its digest
// and size ("" when it lacks nothing).
func (s *Service) mirrorBundle(ctx context.Context, dir string, have Refs) (string, int64, error) {
	tmpDir := filepath.Join(s.dir, TempDir)
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(tmpDir, "mirror-*.bundle")
	if err != nil {
		return "", 0, err
	}
	file := f.Name()
	_ = f.Close()                          // git writes the file; the handle only reserved its name
	defer func() { _ = os.Remove(file) }() // the bundle is in the blob store (or not wanted) by then
	shas := make([]string, 0, len(have))
	for _, sha := range have {
		shas = append(shas, sha)
	}
	ok, err := WriteBundle(ctx, dir, file, shas)
	if err != nil || !ok {
		return "", 0, err
	}
	rf, err := os.Open(file)
	if err != nil {
		return "", 0, err
	}
	d, size, err := blob.DigestReader(rf)
	_ = rf.Close() // read-only
	if err != nil {
		return "", 0, err
	}
	rf, err = os.Open(file)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = rf.Close() }() // read-only
	if _, err := s.blobs.Put(ctx, d, size, rf); err != nil {
		return "", 0, fmt.Errorf("keep the bundle: %w", err)
	}
	return string(d), size, nil
}

// TempDir is where the git host writes temporary files, under the git directory.
const TempDir = ".tmp"

// mirrorLinked sends a machine that linked the syncs it missed: every mirror on it that
// is pending or failed.
func (s *Service) mirrorLinked(ctx context.Context, link fleet.Link, _ []string) {
	list, err := s.store.ListMirrors(ctx)
	if err != nil {
		s.logger.Warn("list mirrors failed", "err", err)
		return
	}
	var todo []string
	for _, m := range list {
		if m.MachineID != link.Machine {
			continue
		}
		switch m.State {
		case MirrorPending, MirrorFailed:
			todo = append(todo, m.RepoID)
		case MirrorSynced:
		}
	}
	if len(todo) == 0 {
		return
	}
	// Bundling can take a while: not on the link's own goroutine.
	s.bg.Go(func(ctx context.Context) {
		for _, id := range todo {
			if err := s.requestMirror(ctx, id, true); err != nil {
				s.logger.Warn("resend a mirror's sync failed", "repo_id", id, "err", err)
			}
		}
	})
}

// onMirrorSynced records a mirror's answer. An answer to a sync that a newer one
// replaced is ignored (the newer one carries everything). A mirror that lacks objects
// an incremental bundle assumed is sent everything.
func (s *Service) onMirrorSynced(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.GitMirrorSynced](env)
	if err != nil {
		s.logger.Warn("ignoring an invalid githost.mirror.synced", "machine", from.Machine, "err", err)
		return
	}
	again, err := s.recordMirrorSynced(ctx, from.Machine, p)
	if err != nil {
		s.logger.Warn("record a mirror's sync failed", "repo_id", p.RepoID, "err", err)
		return
	}
	if again {
		if err := s.requestMirror(ctx, p.RepoID, true); err != nil {
			s.logger.Warn("send a mirror everything failed", "repo_id", p.RepoID, "err", err)
		}
	}
}

// recordMirrorSynced records p; again reports that the mirror must be sent everything.
func (s *Service) recordMirrorSynced(ctx context.Context, machine string, p protocol.GitMirrorSynced) (again bool, err error) {
	defer s.lock("mirror:" + p.RepoID)()
	m, err := s.store.GetMirror(ctx, p.RepoID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if m.MachineID != machine || m.SyncID != p.SyncID {
		s.logger.Debug("ignoring the answer to an older mirror sync", "repo_id", p.RepoID, "sync", p.SyncID)
		return false, nil
	}
	at := p.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	res := MirrorResult{Path: p.Path, At: at}
	switch {
	case p.Missing && len(m.Synced) > 0:
		// Its copy is not what it confirmed: forget that and send everything.
		res.State, res.Synced, res.Error = MirrorFailed, Refs{}, "the mirror lacked objects it had confirmed; sending it everything"
		again = true
	case p.Missing, p.Error != "":
		res.State, res.Error = MirrorFailed, p.Error
		if res.Error == "" {
			res.Error = "the mirror lacks objects of a full bundle"
		}
	default:
		res.State, res.Synced = MirrorSynced, Refs(p.Refs)
		if res.Synced == nil {
			res.Synced = Refs{}
		}
		if !maps.Equal(res.Synced, m.Wanted) {
			res.State, res.Error = MirrorFailed, "the mirror's refs differ from the ones it was sent"
		}
	}
	if err := s.store.FinishMirror(ctx, p.RepoID, p.SyncID, res); err != nil {
		return false, err
	}
	s.logger.Info("mirror sync ended", "repo_id", p.RepoID, "state", res.State, "error", res.Error)
	return again, nil
}

// AcceptsDownload admits a mirror's download of its pending sync's bundle (scope: the
// sync id) on the mirror's machine (blob.DownloadScope).
func (s *Service) AcceptsDownload(ctx context.Context, machine, scope string, d blob.Digest) bool {
	if !s.mirrors() || scope == "" {
		return false
	}
	list, err := s.store.ListMirrors(ctx)
	if err != nil {
		return false
	}
	for _, m := range list {
		if m.SyncID == scope {
			return m.MachineID == machine && m.State == MirrorPending && m.Bundle == string(d)
		}
	}
	return false
}

// ReferencedDigests are the bundles of pending syncs: the blob sweep keeps them
// (blob.Referrer).
func (s *Service) ReferencedDigests(ctx context.Context) ([]blob.Digest, error) {
	if !s.mirrors() {
		return nil, nil
	}
	list, err := s.store.ListMirrors(ctx)
	if err != nil {
		return nil, err
	}
	var out []blob.Digest
	for _, m := range list {
		if m.State == MirrorPending && m.Bundle != "" {
			out = append(out, blob.Digest(m.Bundle))
		}
	}
	return out, nil
}
