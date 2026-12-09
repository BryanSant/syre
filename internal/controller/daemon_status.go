package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/syrehome"
)

// Why a machine's syred is not running. A syred that cannot run until the user acts
// (its hub requires a credential it has none of, its config is invalid) or that ended
// with an error records why in its own home (running.LastFailure); the hub only sees the
// machine offline. For a machine whose syred the hub starts, it can ask: on its own
// machine it runs `syred status --json` itself, on an SSH machine over the user's SSH
// (the way it bootstraps it), and in a guest through the guest's driver, on the hub's
// machine or by the guest's host syred. It asks on demand (the machine's detail in the
// web app, `syre status`), never by polling the fleet, and keeps an answer for
// daemonStatusTTL. A machine the hub does not start (joined with a code, or started by
// hand), or cannot reach, gets a statement that it cannot ask, never silence.

// daemonStatusTTL is how long an answer is reused.
const daemonStatusTTL = 30 * time.Second

// MachineDaemonStatus is GET /api/workers/{id}/daemon.
type MachineDaemonStatus struct {
	WorkerID string `json:"worker_id"`
	// Via is how the hub asked: "local" (its own machine), "ssh" or "guest"; "" when it
	// did not ask (the machine is connected, or it cannot ask).
	Via string `json:"via,omitempty"`
	// Report is what `syred status --json` said there.
	Report *running.Report `json:"report,omitempty"`
	// CannotAsk says why the hub cannot ask this machine.
	CannotAsk string `json:"cannot_ask,omitempty"`
	// Summary is the answer in one line, for the machine's detail and `syre status`.
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
}

type daemonStatusCache struct {
	mu sync.Mutex
	m  map[string]MachineDaemonStatus
}

func (c *daemonStatusCache) get(id string, now time.Time) (MachineDaemonStatus, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[id]
	return v, ok && now.Sub(v.At) < daemonStatusTTL
}

func (c *daemonStatusCache) put(v MachineDaemonStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]MachineDaemonStatus{}
	}
	c.m[v.WorkerID] = v
}

// handleGetWorkerDaemon is GET /api/workers/{id}/daemon[?fresh=1].
func (s *Server) handleGetWorkerDaemon(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	row, err := s.store.GetWorker(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
		return
	} else if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if r.URL.Query().Get("fresh") == "" {
		if v, ok := s.daemonStatus.get(row.ID, time.Now()); ok {
			hubapi.WriteJSON(w, http.StatusOK, v)
			return
		}
	}
	v := s.askDaemonStatus(ctx, row)
	s.daemonStatus.put(v)
	hubapi.WriteJSON(w, http.StatusOK, v)
}

// askDaemonStatus asks w's machine why its syred is not running (see above).
func (s *Server) askDaemonStatus(ctx context.Context, w store.Worker) MachineDaemonStatus {
	v := MachineDaemonStatus{WorkerID: w.ID, At: time.Now().UTC()}
	if s.hub.IsWorkerConnected(w.ID) {
		v.Summary = "syred is running and connected to the hub"
		return v
	}
	cannot := func(why string) MachineDaemonStatus {
		v.CannotAsk = why
		v.Summary = "The hub cannot ask this machine why syred is not running: " + why
		return v
	}
	var out string
	var err error
	switch w.Launch {
	case store.LaunchLocal:
		v.Via = "local"
		exe := s.launch.findSyred()
		if exe == "" {
			return cannot("syred is not found on the hub's machine. " + syredNotFoundFix())
		}
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err = s.launch.runner.Run(rctx, "", exe, "status", "--json", "--name", s.localName(w))
		cancel()
	case store.LaunchSSH:
		if w.SSHTarget == "" {
			return cannot("no SSH target is recorded for it; add it again from Add machine")
		}
		v.Via = "ssh"
		out, err = s.launch.statusRemote(ctx, w.SSHTarget, w.Name)
		if errors.Is(err, sshutil.ErrUnreachable) {
			v.Via = ""
			return cannot(fmt.Sprintf("SSH cannot reach %s (%v)", w.SSHTarget, err))
		}
	case store.LaunchGuest:
		v.Via = "guest"
		out, err = s.guestStatus(ctx, w)
		if errors.Is(err, errGuestHostOffline) {
			v.Via = ""
			return cannot(err.Error())
		}
	default:
		return cannot("the hub does not start this machine's syred (it was joined with a code or started by hand); run `syred status` on that machine")
	}
	rep, perr := parseReport(out)
	if perr != nil {
		msg := strings.TrimSpace(out)
		if err != nil {
			msg = err.Error()
		}
		v.Summary = "The hub asked, and could not read the answer: " + msg
		return v
	}
	v.Report = &rep
	v.Summary = reportSummary(rep)
	return v
}

// parseReport reads `syred status --json` output (anything before the JSON object, such
// as a shell's banner, is skipped).
func parseReport(out string) (running.Report, error) {
	i := strings.Index(out, "{")
	if i < 0 {
		return running.Report{}, errors.New("no JSON in the output")
	}
	var rep running.Report
	if err := json.Unmarshal([]byte(strings.TrimSpace(out[i:])), &rep); err != nil {
		return running.Report{}, err
	}
	return rep, nil
}

// reportSummary says in one line what a machine's `syred status --json` reported.
func reportSummary(rep running.Report) string {
	switch {
	case rep.Running:
		return "syred is running there, but the hub is not attached to it"
	case rep.Failure != nil:
		return rep.Failure.Message("syred")
	case !rep.Installed:
		return "syred is not installed to start there"
	case rep.State != "":
		return "syred is installed but not running (" + rep.State + "), and recorded no reason"
	}
	return "syred is installed but not running, and recorded no reason"
}

var errGuestHostOffline = errors.New("the guest's host is offline, so the hub cannot reach the guest")

// guestStatus runs `syred status --json` in guest w: through its driver on the hub's
// machine, or through its host's syred.
func (s *Server) guestStatus(ctx context.Context, w store.Worker) (string, error) {
	if w.SSHTarget == "" {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return guest.StatusGuest(rctx, syrehome.SyredStateDir(s.launch.syredHome), w.ID)
	}
	if w.ParentWorkerID == "" || !s.hub.IsWorkerConnected(w.ParentWorkerID) {
		return "", errGuestHostOffline
	}
	rctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rctx, w.ParentWorkerID, protocol.MsgGuestStatus, protocol.GuestActionRequest{WorkerID: w.ID})
	if err != nil {
		return "", err
	}
	res, err := protocol.DecodePayload[protocol.GuestActionResult](env)
	if err != nil {
		return "", err
	}
	if !res.OK {
		return res.Output, errors.New(res.Error)
	}
	return res.Output, nil
}
