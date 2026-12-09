package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/syrehome"
)

// guestPart is the Hub state of launching daemons: guest discovery and bootstrap, and
// the restarts of hub-started daemons.
type guestPart struct {
	// guests holds guest discovery cache and active guest bootstrap streams.
	guests *guestMgr
	// restarts is the automatic restart state of hub-started daemons the hub cannot
	// attach to (restart.go); the Server sets it, machine views show it.
	restarts *restartTracker
}

// init creates the guest state and registers its machine messages.
func (p *guestPart) init(h *Hub) {
	p.guests = newGuestMgr(h)
	h.dispatch.Handle(protocol.MsgGuestBootstrapStage, h.onConn(func(_ context.Context, _ *workerConn, env protocol.Envelope) {
		h.guests.onBootstrapStage(env)
	}))
	h.dispatch.Handle(protocol.MsgGuestBinaryRequest, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
		h.goBackground(func(context.Context) { h.guests.onBinaryRequest(ctx, wc, env) })
	}))
}

const (
	guestDiscoverTimeout  = 3 * time.Second
	guestDiscoverCacheTTL = 30 * time.Second
)

// guestMgr holds in-memory discovery caching and active remote guest bootstrap state.
type guestMgr struct {
	h          *Hub
	mu         sync.Mutex
	cache      map[string]cachedHostGuests
	bootstraps map[string]*activeGuestBootstrap
}

type cachedHostGuests struct {
	fetchedAt time.Time
	guests    []protocol.GuestInfo
	err       string
}

type activeGuestBootstrap struct {
	onStage func(protocol.GuestBootstrapStage)

	mu        sync.Mutex
	acquired  bool
	binPath   string
	binSHA    string
	binSize   int64
	cleanup   func()
	acquireFn func(ctx context.Context, goos, goarch string) (string, func(), error)
}

func (b *activeGuestBootstrap) close() {
	b.mu.Lock()
	c := b.cleanup
	b.cleanup = nil
	b.mu.Unlock()
	if c != nil {
		c()
	}
}

func newGuestMgr(h *Hub) *guestMgr {
	return &guestMgr{
		h:          h,
		cache:      map[string]cachedHostGuests{},
		bootstraps: map[string]*activeGuestBootstrap{},
	}
}

func (m *guestMgr) invalidateCache() {
	m.mu.Lock()
	clear(m.cache)
	m.mu.Unlock()
}

func (m *guestMgr) registerBootstrap(id string, b *activeGuestBootstrap) {
	m.mu.Lock()
	m.bootstraps[id] = b
	m.mu.Unlock()
}

func (m *guestMgr) unregisterBootstrap(id string) {
	m.mu.Lock()
	b := m.bootstraps[id]
	delete(m.bootstraps, id)
	m.mu.Unlock()
	if b != nil {
		b.close()
	}
}

func (m *guestMgr) onBootstrapStage(env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.GuestBootstrapStage](env)
	if err != nil {
		return
	}
	m.mu.Lock()
	b := m.bootstraps[st.BootstrapID]
	m.mu.Unlock()
	if b != nil && b.onStage != nil {
		b.onStage(st)
	}
}

func (m *guestMgr) onBinaryRequest(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.GuestBinaryRequest](env)
	if err != nil {
		return
	}
	sendErr := func(msg string) {
		m.h.sendWorkerJSON(wc, protocol.MsgGuestBinaryChunk, protocol.GuestBinaryChunk{
			BootstrapID: req.BootstrapID,
			OS:          req.OS,
			Arch:        req.Arch,
			Offset:      req.Offset,
			Error:       msg,
		})
	}
	m.mu.Lock()
	b := m.bootstraps[req.BootstrapID]
	m.mu.Unlock()
	if b == nil {
		sendErr("bootstrap session not found")
		return
	}

	b.mu.Lock()
	if !b.acquired {
		path, cleanup, aerr := b.acquireFn(ctx, req.OS, req.Arch)
		if aerr != nil {
			b.mu.Unlock()
			sendErr(aerr.Error())
			return
		}
		sha, herr := release.FileSHA256(path)
		var st os.FileInfo
		if herr == nil {
			st, herr = os.Stat(path)
		}
		if herr != nil {
			cleanup()
			b.mu.Unlock()
			sendErr(herr.Error())
			return
		}
		b.acquired, b.binPath, b.binSHA, b.binSize, b.cleanup = true, path, sha, st.Size(), cleanup
	}
	binPath, binSHA, binSize := b.binPath, b.binSHA, b.binSize
	b.mu.Unlock()

	length := req.Length
	if length <= 0 || length > fleetupdate.ChunkMax {
		length = fleetupdate.ChunkMax
	}
	f, err := os.Open(binPath)
	if err != nil {
		sendErr(err.Error())
		return
	}
	defer f.Close()
	if req.Offset > 0 {
		if _, err := f.Seek(req.Offset, io.SeekStart); err != nil {
			sendErr(err.Error())
			return
		}
	}
	buf := make([]byte, length)
	n, rerr := io.ReadFull(f, buf)
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		sendErr(rerr.Error())
		return
	}
	eof := errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) || req.Offset+int64(n) >= binSize
	m.h.sendWorkerJSON(wc, protocol.MsgGuestBinaryChunk, protocol.GuestBinaryChunk{
		BootstrapID: req.BootstrapID,
		OS:          req.OS,
		Arch:        req.Arch,
		Offset:      req.Offset,
		TotalSize:   binSize,
		SHA256:      binSHA,
		Data:        buf[:n],
		EOF:         eof,
	})
}

// detectLocalWSL returns the local Windows user's default WSL distro (Tier 0, < 1 ms).
func (s *Server) detectLocalWSL(_ context.Context, workers []store.Worker) *LocalWSLInfo {
	distro, ok := guest.DefaultWSLDistro()
	if !ok || distro == "" {
		return nil
	}
	info := &LocalWSLInfo{Distro: distro}
	for _, w := range workers {
		if w.Launch == store.LaunchGuest && w.GuestKind == string(guest.KindWSL) &&
			strings.EqualFold(w.GuestTarget, distro) && w.SSHTarget == "" {
			info.Added = true
			info.WorkerID = w.ID
			info.WorkerSID = w.SID
			info.Connected = s.hub.IsWorkerConnected(w.ID)
			break
		}
	}
	return info
}

// DiscoveredGuestView is one guest returned by GET /api/guests/discover.
type DiscoveredGuestView struct {
	Kind           string              `json:"kind"`
	Target         string              `json:"target"`
	Label          string              `json:"label"`
	OS             string              `json:"os"`
	Arch           string              `json:"arch,omitempty"`
	State          protocol.GuestState `json:"state"`
	IsDefault      bool                `json:"is_default,omitzero"`
	IsContainer    bool                `json:"is_container,omitzero"`
	IsDevContainer bool                `json:"is_dev_container,omitzero"`
	Added          bool                `json:"added,omitzero"`
	Connected      bool                `json:"connected,omitzero"`
	WorkerID       string              `json:"worker_id,omitempty"`
	WorkerSID      string              `json:"worker_sid,omitempty"`
}

// HostGuestDiscovery groups discovered guests under one host (or the local hub).
type HostGuestDiscovery struct {
	HostWorkerID     string                `json:"host_worker_id,omitempty"`
	HostSID          string                `json:"host_sid,omitempty"`
	HostName         string                `json:"host_name"`
	IsLocal          bool                  `json:"is_local,omitzero"`
	DefaultWSLDistro string                `json:"default_wsl_distro,omitempty"`
	Runtimes         []string              `json:"runtimes,omitempty"`
	Guests           []DiscoveredGuestView `json:"guests"`
	Error            string                `json:"error,omitempty"`
}

// handleDiscoverGuests serves GET /api/guests/discover (Tier 2 on-demand enumeration).
func (s *Server) handleDiscoverGuests(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	filterHost := strings.TrimSpace(r.URL.Query().Get("host"))
	refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"

	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	idx := newAddedGuests(workers, s.hub.IsWorkerConnected)
	targets := s.guestDiscoveryHosts(ctx, workers, idx.localWorker, filterHost)

	results := make([]HostGuestDiscovery, len(targets))
	var wg sync.WaitGroup
	for i, tgt := range targets {
		wg.Add(1)
		go func(i int, t guestHost) {
			defer wg.Done()
			rawGuests, listErr := s.hostGuests(ctx, t, refresh)
			results[i] = HostGuestDiscovery{
				HostWorkerID:     t.workerID,
				HostSID:          t.sid,
				HostName:         t.name,
				IsLocal:          t.isLocal,
				DefaultWSLDistro: t.defaultWSL,
				Runtimes:         t.runtimes,
				Guests:           idx.annotate(t.workerID, rawGuests),
				Error:            listErr,
			}
		}(i, tgt)
	}
	wg.Wait()

	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"hosts": results})
}

// addedGuestKey names a guest machine by its host, kind and target (lower-cased).
type addedGuestKey struct {
	parent string
	kind   string
	target string
}

// addedGuests looks up the guests already added as machines, by id and by
// (host, kind, target), so a discovery can mark them added.
type addedGuests struct {
	byKey       map[addedGuestKey]store.Worker
	byID        map[string]store.Worker
	localWorker *store.Worker
	connected   func(workerID string) bool
}

// newAddedGuests indexes workers' guest machines and finds the hub's local machine.
func newAddedGuests(workers []store.Worker, connected func(workerID string) bool) *addedGuests {
	a := &addedGuests{byKey: map[addedGuestKey]store.Worker{}, byID: map[string]store.Worker{}, connected: connected}
	for i := range workers {
		wk := workers[i]
		a.byID[wk.ID] = wk
		if wk.Launch == store.LaunchLocal {
			a.localWorker = &workers[i]
		}
		if wk.Launch == store.LaunchGuest {
			a.byKey[addedGuestKey{
				parent: wk.ParentWorkerID,
				kind:   strings.ToLower(wk.GuestKind),
				target: strings.ToLower(wk.GuestTarget),
			}] = wk
		}
	}
	return a
}

// annotate turns the guests host hostID ("" for the hub) listed into views,
// marking those already added as machines with their id and connection.
func (a *addedGuests) annotate(hostID string, list []protocol.GuestInfo) []DiscoveredGuestView {
	out := make([]DiscoveredGuestView, 0, len(list))
	for _, g := range list {
		v := DiscoveredGuestView{
			Kind:           g.Kind,
			Target:         g.Target,
			Label:          g.Label,
			OS:             g.OS,
			Arch:           g.Arch,
			State:          g.State,
			IsDefault:      g.IsDefault,
			IsContainer:    guest.IsContainerKind(guest.Kind(g.Kind)),
			IsDevContainer: g.IsDevContainer,
			WorkerID:       g.WorkerID,
		}
		if match, found := a.match(hostID, g); found {
			v.Added = true
			v.WorkerID = match.ID
			v.WorkerSID = match.SID
			v.Connected = a.connected(match.ID)
		}
		out = append(out, v)
	}
	return out
}

// match finds guest g's machine: by the worker id it reports, else by host, kind
// and target (for the hub, under its local machine too).
func (a *addedGuests) match(hostID string, g protocol.GuestInfo) (store.Worker, bool) {
	if g.WorkerID != "" {
		if wk, ok := a.byID[g.WorkerID]; ok {
			return wk, true
		}
	}
	if wk, ok := a.byKey[addedGuestKey{parent: hostID, kind: strings.ToLower(g.Kind), target: strings.ToLower(g.Target)}]; ok {
		return wk, true
	} else if hostID == "" && a.localWorker != nil {
		if wk, ok := a.byKey[addedGuestKey{parent: a.localWorker.ID, kind: strings.ToLower(g.Kind), target: strings.ToLower(g.Target)}]; ok {
			return wk, true
		}
	}
	return store.Worker{}, false
}

// guestHost is one host a guest discovery lists: a connected machine, or the hub
// itself (workerID "").
type guestHost struct {
	workerID   string
	sid        string
	name       string
	isLocal    bool
	defaultWSL string
	runtimes   []string
}

// guestDiscoveryHosts returns the hosts filterHost selects that can run guests: the
// hub's own drivers when no connected local machine handles them, and connected
// local and SSH machines that advertise guest runtimes or a default WSL distro.
func (s *Server) guestDiscoveryHosts(ctx context.Context, workers []store.Worker, localWorker *store.Worker, filterHost string) []guestHost {
	var targets []guestHost

	// Include local hub drivers if no connected LaunchLocal worker is handling them,
	// or if the caller explicitly asked for "local".
	localConnected := localWorker != nil && s.hub.IsWorkerConnected(localWorker.ID)
	if !localConnected && (filterHost == "" || filterHost == "local") {
		rts := guest.AvailableRuntimes(ctx)
		defWSL, _ := guest.DefaultWSLDistro()
		if len(rts) > 0 || defWSL != "" {
			rtStrs := make([]string, len(rts))
			for i, k := range rts {
				rtStrs[i] = string(k)
			}
			targets = append(targets, guestHost{
				name:       s.launch.hostname(),
				isLocal:    true,
				defaultWSL: defWSL,
				runtimes:   rtStrs,
			})
		}
	}

	// Include connected local/SSH hosts that advertise guest_runtimes or default_wsl_distro.
	for _, wk := range workers {
		if wk.Launch != store.LaunchLocal && wk.Launch != store.LaunchSSH {
			continue
		}
		if !s.hub.IsWorkerConnected(wk.ID) {
			continue
		}
		if filterHost != "" && filterHost != wk.ID && filterHost != wk.SID && !(filterHost == "local" && wk.Launch == store.LaunchLocal) {
			continue
		}
		var facts protocol.MachineFacts
		if wk.FactsJSON != "" {
			_ = json.Unmarshal([]byte(wk.FactsJSON), &facts)
		}
		if len(facts.GuestRuntimes) == 0 && facts.DefaultWSLDistro == "" {
			continue
		}
		targets = append(targets, guestHost{
			workerID:   wk.ID,
			sid:        wk.SID,
			name:       wk.Name,
			isLocal:    wk.Launch == store.LaunchLocal,
			defaultWSL: facts.DefaultWSLDistro,
			runtimes:   facts.GuestRuntimes,
		})
	}
	return targets
}

// hostGuests returns the guests host t lists and its listing error, from the cache
// while it is fresh (unless refresh), else listed now and cached.
func (s *Server) hostGuests(ctx context.Context, t guestHost, refresh bool) ([]protocol.GuestInfo, string) {
	cacheKey := t.workerID
	if cacheKey == "" {
		cacheKey = "local"
	}
	if !refresh {
		s.hub.guests.mu.Lock()
		cached, ok := s.hub.guests.cache[cacheKey]
		s.hub.guests.mu.Unlock()
		if ok && time.Since(cached.fetchedAt) < guestDiscoverCacheTTL {
			return cached.guests, cached.err
		}
	}
	rawGuests, listErr := s.listHostGuests(ctx, t)
	s.hub.guests.mu.Lock()
	s.hub.guests.cache[cacheKey] = cachedHostGuests{
		fetchedAt: time.Now(),
		guests:    rawGuests,
		err:       listErr,
	}
	s.hub.guests.mu.Unlock()
	return rawGuests, listErr
}

// listHostGuests lists host t's guests: the hub's own drivers, or the machine's
// answer to a guest list request.
func (s *Server) listHostGuests(ctx context.Context, t guestHost) (rawGuests []protocol.GuestInfo, listErr string) {
	if t.workerID == "" {
		discovered := guest.ListAll(ctx, syrehome.SyredStateDir(s.launch.syredHome))
		for _, g := range discovered {
			rawGuests = append(rawGuests, protocol.GuestInfo{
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
		return rawGuests, ""
	}
	rctx, cancel := context.WithTimeout(ctx, guestDiscoverTimeout)
	env, rerr := s.hub.RequestWorker(rctx, t.workerID, protocol.MsgGuestList, protocol.GuestListRequest{})
	cancel()
	if rerr != nil {
		return nil, rerr.Error()
	}
	res, derr := protocol.DecodePayload[protocol.GuestListResult](env)
	if derr != nil {
		return nil, derr.Error()
	}
	if res.Error != "" {
		return nil, res.Error
	}
	return res.Guests, ""
}

// GuestBootstrapAPIResult is the result carried by the terminal `done` event of POST /api/guests/bootstrap.
type GuestBootstrapAPIResult struct {
	OK             bool   `json:"ok"`
	WorkerID       string `json:"worker_id,omitempty"`
	WorkerSID      string `json:"worker_sid,omitempty"`
	Name           string `json:"name,omitempty"`
	Kind           string `json:"kind,omitempty"`
	Target         string `json:"target,omitempty"`
	OS             string `json:"os,omitempty"`
	Arch           string `json:"arch,omitempty"`
	ServiceMode    string `json:"service_mode,omitempty"`
	HooksInstalled bool   `json:"hooks_installed,omitzero"`
	Error          string `json:"error,omitempty"`
}

// handleGuestBootstrap serves POST /api/guests/bootstrap (server-sent events).
func (s *Server) handleGuestBootstrap(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HostWorkerID string `json:"host_worker_id"`
		Kind         string `json:"kind"`
		Target       string `json:"target"`
		User         string `json:"user"`
		Name         string `json:"name"`
		Sandbox      bool   `json:"sandbox"`
		EnableMock   bool   `json:"enable_mock"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	kind := guest.Kind(strings.TrimSpace(body.Kind))
	target := strings.TrimSpace(body.Target)
	if !guest.ValidKind(kind) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("unsupported guest kind %q", body.Kind)})
		return
	}
	if target == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "target is required"})
		return
	}

	ctx := r.Context()
	var parent *store.Worker
	if hid := strings.TrimSpace(body.HostWorkerID); hid != "" && hid != "local" {
		wk, err := s.store.GetWorker(ctx, hid)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "host machine not found"})
			return
		}
		if wk.Launch != store.LaunchLocal && wk.Launch != store.LaunchSSH {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "guest proxying requires a local or SSH host"})
			return
		}
		if wk.Launch == store.LaunchSSH && !s.hub.IsWorkerConnected(wk.ID) {
			hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "host machine is offline"})
			return
		}
		parent = &wk
	}

	// Progress is always streamed as server-sent events: `stage` frames, then one
	// terminal `done` frame carrying the result.
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.logger.Error("guest bootstrap: response writer cannot stream")
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	var sseMu sync.Mutex
	emitStage := func(stage, label string, status protocol.StageStatus, detail string) {
		sseMu.Lock()
		defer sseMu.Unlock()
		b, _ := json.Marshal(map[string]any{
			"type":   "stage",
			"stage":  stage,
			"label":  label,
			"status": status,
			"detail": detail,
		}, protocol.JSONOptions)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
		flusher.Flush()
	}

	res := s.runGuestBootstrap(ctx, guestBootstrap{
		parent: parent, kind: kind, target: target, user: body.User, name: body.Name,
		sandbox: body.Sandbox, enableMock: body.EnableMock, emitStage: emitStage,
	})
	sseMu.Lock()
	b, _ := json.Marshal(map[string]any{"type": "done", "result": res}, protocol.JSONOptions)
	_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
	flusher.Flush()
	sseMu.Unlock()
}

// guestBootstrap is one guest the user asked to bootstrap: on the hub's own
// machine (parent nil or local) or through an SSH host, reporting its stages to
// emitStage (nil: none).
type guestBootstrap struct {
	parent     *store.Worker
	kind       guest.Kind
	target     string
	user       string
	name       string
	sandbox    bool
	enableMock bool
	emitStage  func(stage, label string, status protocol.StageStatus, detail string)
}

// bootedGuest is what a bootstrap reports about the guest's daemon, and the host
// the guest machine is recorded under.
type bootedGuest struct {
	workerID        string
	name            string
	os, arch        string
	serviceMode     string
	hooksInstalled  bool
	parentID        string
	parentSSHTarget string
	hostGroup       string
}

// runGuestBootstrap bootstraps the guest's daemon on the hub or its host, then
// records the guest machine and attaches to it.
func (s *Server) runGuestBootstrap(ctx context.Context, b guestBootstrap) GuestBootstrapAPIResult {
	out := GuestBootstrapAPIResult{Kind: string(b.kind), Target: b.target}
	var booted bootedGuest
	var err error
	if b.parent == nil || b.parent.Launch == store.LaunchLocal {
		booted, err = s.bootstrapGuestOnHub(ctx, b)
	} else {
		booted, err = s.bootstrapGuestOnHost(ctx, b)
	}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	row, err := s.recordGuestMachine(ctx, b, booted)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.OK = true
	out.WorkerID = row.ID
	out.WorkerSID = row.SID
	out.Name = row.Name
	out.OS = booted.os
	out.Arch = booted.arch
	out.ServiceMode = booted.serviceMode
	out.HooksInstalled = booted.hooksInstalled
	return out
}

// acquireGuestBinary fetches the daemon binary for goos/goarch, reporting the
// download as a running stage.
func (s *Server) acquireGuestBinary(b guestBootstrap) func(bctx context.Context, goos, goarch string) (string, func(), error) {
	return func(bctx context.Context, goos, goarch string) (string, func(), error) {
		opts := sshutil.BootstrapOptions{
			HubVersion: s.version,
			CacheDir:   s.releaseCacheDir(),
			Logger:     s.logger,
		}
		return sshutil.AcquireDaemonBinary(bctx, b.target, goos, goarch, opts, func(stage, label, detail string) {
			if b.emitStage != nil {
				b.emitStage(stage, label, protocol.StageRunning, detail)
			}
		})
	}
}

// bootstrapGuestOnHub bootstraps the guest with the hub's own driver for its kind.
func (s *Server) bootstrapGuestOnHub(ctx context.Context, b guestBootstrap) (bootedGuest, error) {
	var booted bootedGuest
	drv := guest.DriverFor(b.kind)
	if drv == nil {
		return booted, fmt.Errorf("unsupported guest runtime %q on %s", b.kind, runtime.GOOS)
	}
	booted.hostGroup = s.launch.hostname()
	if b.parent != nil {
		booted.parentID = b.parent.ID
		if b.parent.HostGroup != "" {
			booted.hostGroup = b.parent.HostGroup
		}
	}
	acquireBin := s.acquireGuestBinary(b)
	res, err := guest.Bootstrap(ctx, guest.BootstrapOptions{
		Driver:     drv,
		Target:     b.target,
		User:       b.user,
		Name:       b.name,
		HostGroup:  booted.hostGroup,
		StateDir:   syrehome.SyredStateDir(s.launch.syredHome),
		Sandbox:    b.sandbox,
		EnableMock: b.enableMock,
		AcquireBinary: func(bctx context.Context, goos, goarch string) (io.ReadCloser, error) {
			p, cleanup, aerr := acquireBin(bctx, goos, goarch)
			if aerr != nil {
				return nil, aerr
			}
			f, ferr := os.Open(p)
			if ferr != nil {
				cleanup()
				return nil, ferr
			}
			return &cleanupReadCloser{ReadCloser: f, cleanup: cleanup}, nil
		},
		OnStage: b.emitStage,
	})
	if err != nil {
		return booted, err
	}
	booted.workerID = res.Entry.WorkerID
	booted.name = res.Entry.Name
	booted.os, booted.arch = res.OS, res.Arch
	booted.serviceMode = res.ServiceMode
	booted.hooksInstalled = res.HooksInstalled
	return booted, nil
}

// bootstrapGuestOnHost asks the guest's SSH host to bootstrap it, relaying the
// host's stages and binary requests while it runs.
func (s *Server) bootstrapGuestOnHost(ctx context.Context, b guestBootstrap) (bootedGuest, error) {
	parent := b.parent
	booted := bootedGuest{parentID: parent.ID, parentSSHTarget: parent.SSHTarget, hostGroup: parent.HostGroup}
	if booted.hostGroup == "" {
		booted.hostGroup = parent.Name
	}
	grant, err := s.hubKeyGrant(ctx)
	if err != nil {
		return booted, err
	}
	bootstrapID := ids.UUID()
	s.hub.guests.registerBootstrap(bootstrapID, &activeGuestBootstrap{
		onStage: func(st protocol.GuestBootstrapStage) {
			if b.emitStage != nil {
				b.emitStage(st.Stage, st.Label, st.Status, st.Detail)
			}
		},
		acquireFn: s.acquireGuestBinary(b),
	})
	defer s.hub.guests.unregisterBootstrap(bootstrapID)

	rctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	env, rerr := s.hub.RequestWorker(rctx, parent.ID, protocol.MsgGuestBootstrap, protocol.GuestBootstrapRequest{
		BootstrapID:  bootstrapID,
		Kind:         string(b.kind),
		Target:       b.target,
		User:         b.user,
		Name:         b.name,
		HostGroup:    booted.hostGroup,
		HubID:        grant.HubID,
		HubPublicKey: grant.PublicKey,
		Sandbox:      b.sandbox,
		EnableMock:   b.enableMock,
	})
	cancel()
	if rerr != nil {
		return booted, rerr
	}
	res, derr := protocol.DecodePayload[protocol.GuestBootstrapResult](env)
	if derr != nil {
		return booted, derr
	}
	if !res.OK {
		return booted, errors.New(res.Error)
	}
	booted.workerID = res.WorkerID
	booted.name = res.Name
	booted.os, booted.arch = res.OS, res.Arch
	booted.serviceMode = res.ServiceMode
	booted.hooksInstalled = res.HooksInstalled
	return booted, nil
}

// recordGuestMachine stores the guest machine's row, forgets any credential the
// id had, and attaches to it.
func (s *Server) recordGuestMachine(ctx context.Context, b guestBootstrap, booted bootedGuest) (store.Worker, error) {
	isolation := "vm"
	if guest.IsContainerKind(b.kind) {
		isolation = "container"
	}
	row, err := s.store.EnsureWorker(ctx, store.Worker{
		ID:             booted.workerID,
		Name:           booted.name,
		HostGroup:      booted.hostGroup,
		OS:             booted.os,
		Arch:           booted.arch,
		Isolation:      isolation,
		Launch:         store.LaunchGuest,
		SSHTarget:      booted.parentSSHTarget,
		ParentWorkerID: booted.parentID,
		GuestKind:      string(b.kind),
		GuestTarget:    b.target,
	})
	if err != nil {
		return row, err
	}
	s.machineAuth.Forget(ctx, row.ID)
	s.markSetupCompleted(ctx)
	s.hub.guests.invalidateCache()
	s.attach.ensure(row)
	s.attach.poke(row.ID)
	s.hub.broadcastWorkerView(ctx, row.ID)
	return row, nil
}

type cleanupReadCloser struct {
	io.ReadCloser
	cleanup func()
}

func (c *cleanupReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.cleanup != nil {
		c.cleanup()
	}
	return err
}

// startGuest restarts a guest's syred daemon via its parent host (or local driver).
func (s *Server) startGuest(ctx context.Context, w store.Worker) error {
	if w.SSHTarget == "" {
		return guest.StartGuest(ctx, syrehome.SyredStateDir(s.launch.syredHome), w.ID)
	}
	if w.ParentWorkerID == "" {
		return errors.New("guest has no parent host worker id")
	}
	if !s.hub.IsWorkerConnected(w.ParentWorkerID) {
		return fmt.Errorf("parent host %s is offline", w.ParentWorkerID)
	}
	rctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rctx, w.ParentWorkerID, protocol.MsgGuestStart, protocol.GuestActionRequest{
		WorkerID: w.ID,
	})
	if err != nil {
		return err
	}
	res, err := protocol.DecodePayload[protocol.GuestActionResult](env)
	if err != nil {
		return err
	}
	if !res.OK {
		return errors.New(res.Error)
	}
	return nil
}

// removeGuestProxy cleans up the host-side guests.json and authorized_keys --allow entry
// for a removed guest worker.
func (s *Server) removeGuestProxy(ctx context.Context, w store.Worker) {
	if w.Launch != store.LaunchGuest {
		return
	}
	s.hub.guests.invalidateCache()
	if w.SSHTarget == "" {
		_ = guest.RemoveGuest(ctx, syrehome.SyredStateDir(s.launch.syredHome), w.ID)
		return
	}
	if w.ParentWorkerID == "" || !s.hub.IsWorkerConnected(w.ParentWorkerID) {
		return
	}
	hubID, _ := s.hubID(ctx)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, _ = s.hub.RequestWorker(rctx, w.ParentWorkerID, protocol.MsgGuestRemove, protocol.GuestActionRequest{
		WorkerID: w.ID,
		HubID:    hubID,
	})
}
