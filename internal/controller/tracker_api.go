package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/apiclient"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/ratelimit"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tracker"
	"github.com/BryanSant/syre/internal/tracker/ghissues"
	"github.com/BryanSant/syre/internal/tracker/jira"
	"github.com/BryanSant/syre/internal/tracker/katracker"
	"github.com/BryanSant/syre/internal/tracker/linear"
)

// trackerPart syncs external trackers (ka, GitHub Issues, Linear, Jira) into the work
// model: pull then push on an interval and after issue changes (docs/design/trackers.md).
type trackerPart struct {
	trackers *tracker.Syncer
}

// init creates the syncer.
func (p *trackerPart) init(h *Hub) {
	p.trackers = &tracker.Syncer{
		Store:     h.store,
		Factories: trackerFactories(trackerCreds{h}),
		Logger:    h.logger,
		OnIssue:   func(tk store.Issue) { h.broadcastFleetUpdate(protocol.FleetKindIssue, tk) },
	}
}

// start runs the syncer.
func (p *trackerPart) start(h *Hub) { h.goBackground(p.trackers.Run) }

// trackerFactories returns the adapters Syre ships, by tracker kind. Their tokens come
// from the hub's forge credentials (trackerCreds); their requests share one rate-limited
// client.
func trackerFactories(creds tracker.Credentials) map[string]tracker.Factory {
	hc := ratelimit.Client(apiclient.Timeout)
	return map[string]tracker.Factory{
		katracker.Kind: katracker.Factory,
		ghissues.Kind:  ghissues.NewFactory(creds, hc),
		linear.Kind:    linear.NewFactory(creds, hc),
		jira.Kind:      jira.NewFactory(creds, hc),
	}
}

// trackerCreds finds a tracker's token as the hub finds a forge's: the encrypted token
// store (PUT /api/forges/{host}/token, whatever the host), then git's credential helper
// and CLI logins. Read at each cycle, so a token pasted later is used at once.
type trackerCreds struct{ h *Hub }

func (c trackerCreds) Token(ctx context.Context, host string) (string, error) {
	r, ok := c.h.forgeResolver().(interface {
		Token(ctx context.Context, host string) (string, error)
	})
	if !ok {
		return "", fmt.Errorf("%w: %s", forge.ErrNoCredential, host)
	}
	return r.Token(ctx, host)
}

func (s *Server) handleListTrackers(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListTrackers(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"trackers": list})
}

func (s *Server) handleCreateTracker(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind   string         `json:"kind"`
		Config map[string]any `json:"config"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	kind := strings.TrimSpace(body.Kind)
	if _, ok := s.hub.trackers.Factories[kind]; !ok {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown tracker kind: " + kind})
		return
	}
	cfg, _ := json.Marshal(body.Config)
	if body.Config == nil {
		cfg = []byte("{}")
	}
	t := store.Tracker{ID: kind + "-" + ids.UUID(), ProjectID: r.PathValue("id"), Kind: kind, ConfigJSON: string(cfg), Enabled: true}
	if err := s.store.CreateTracker(r.Context(), t); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.trackers.Kick()
	created, _ := s.store.GetTracker(r.Context(), t.ID)
	hubapi.WriteJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateTracker(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTracker(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	var body struct {
		Enabled *bool          `json:"enabled"`
		Config  map[string]any `json:"config"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if body.Enabled != nil {
		t.Enabled = *body.Enabled
	}
	if body.Config != nil {
		cfg, _ := json.Marshal(body.Config)
		t.ConfigJSON, t.Cursor = string(cfg), "" // a new config starts a full pull
	}
	if err := s.store.UpdateTracker(r.Context(), t); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.trackers.Forget(t.ID)
	s.hub.trackers.Kick()
	hubapi.WriteJSON(w, http.StatusOK, t)
}

func (s *Server) handleDeleteTracker(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.DeleteTracker(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.trackers.Forget(id)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSyncTracker runs one pull-then-push cycle now and returns the tracker row.
func (s *Server) handleSyncTracker(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTracker(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	syncErr := s.hub.trackers.SyncOne(r.Context(), t)
	t, _ = s.store.GetTracker(r.Context(), t.ID)
	if syncErr != nil && !errors.Is(syncErr, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": syncErr.Error(), "tracker": t})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, t)
}

// registerTrackerRoutes registers the external tracker routes.
func (s *Server) registerTrackerRoutes() {
	s.mux.Handle("GET /api/projects/{id}/trackers", s.requireBrowserAuth(s.byRef(ids.Project, s.handleListTrackers)))
	s.mux.Handle("POST /api/projects/{id}/trackers", s.requireBrowserAuth(s.byRef(ids.Project, s.handleCreateTracker)))
	s.mux.Handle("PATCH /api/trackers/{id}", s.requireBrowserAuth(s.handleUpdateTracker))
	s.mux.Handle("DELETE /api/trackers/{id}", s.requireBrowserAuth(s.handleDeleteTracker))
	s.mux.Handle("POST /api/trackers/{id}/sync", s.requireBrowserAuth(s.handleSyncTracker))
}
