// Package agentupdatehttp is the REST surface of the fleet's coding-agent CLI updates
// and installs (internal/agentupdate):
//
//	GET  /api/agent-updates                         the fleet's update status
//	PUT  /api/agent-updates/settings                {enabled, interval_hours, pin}
//	POST /api/workers/{id}/agents/{agent}/install   install an agent on a machine
//
// {id} is a machine's id or sid. Every route is a person's.
package agentupdatehttp

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/agentupdate"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Pins sends machines the pins in force on them.
type Pins interface {
	// PushAll sends every machine its policy, with the pins now in force there (its
	// sessions' self-updaters).
	PushAll(ctx context.Context)
}

// Handler serves the agent update routes.
type Handler struct {
	svc    *agentupdate.Service
	refs   ids.Resolver
	pins   Pins
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's routes; refs resolves a machine {id} to its id, and
// pins pushes new settings' pins to the machines.
func New(svc *agentupdate.Service, refs ids.Resolver, pins Pins) *Handler {
	h := &Handler{svc: svc, refs: refs, pins: pins, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		kind    ids.Kind // the kind {id} names ("": no {id})
		fn      http.HandlerFunc
	}{
		{"GET /api/agent-updates", "", h.status},
		{"PUT /api/agent-updates/settings", "", h.putSettings},
		{"POST /api/workers/{id}/agents/{agent}/install", ids.Machine, h.install},
	} {
		fn := rt.fn
		if rt.kind != "" {
			fn = h.byRef(rt.kind, fn)
		}
		h.mux.HandleFunc(rt.pattern, fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: hubapi.Person})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

// ServeHTTP serves one of the routes.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// byRef resolves the {id} path value (an id or sid) of kind to its id before next: an
// ambiguous ref is a 409, and a ref that matches nothing is left for next's own lookup
// to report.
func (h *Handler) byRef(kind ids.Kind, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ref := strings.TrimSpace(r.PathValue("id")); ref != "" {
			id, err := h.refs.ResolveID(r.Context(), kind, ref)
			switch {
			case err == nil:
				r.SetPathValue("id", id)
			case errors.Is(err, store.ErrAmbiguousRef):
				hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			default:
				r.SetPathValue("id", ref) // the handler's own lookup reports it
			}
		}
		next(w, r)
	}
}

// status serves GET /api/agent-updates.
func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, h.svc.Status(r.Context()))
}

// putSettings serves PUT /api/agent-updates/settings: every machine learns the pins now
// in force there, and agents whose pin changed are upgraded or held.
func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	var body agentupdate.AgentUpdateSettings
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := h.svc.SetSettings(r.Context(), body); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	h.pins.PushAll(r.Context())
	h.svc.PinsChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, h.svc.Status(r.Context()))
}

// install serves POST /api/workers/{id}/agents/{agent}/install: a machine that does not
// exist is a 404, one that cannot take the install now a 409.
func (h *Handler) install(w http.ResponseWriter, r *http.Request) {
	agent, ok := protocol.ParseAgentCLI(r.PathValue("agent"))
	if !ok {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "Syre does not install " + r.PathValue("agent")})
		return
	}
	if err := h.svc.InstallAgent(r.Context(), r.PathValue("id"), agent); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, map[string]string{"state": string(protocol.AgentInstallInstalling)})
}
