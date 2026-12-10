// Package fleetupdatehttp is the self-update REST API (SYR-6CE34): the Update dialog
// reads and drives it.
//
//	GET  /api/update           the status (also pushed as update.status)
//	POST /api/update/check     check syre.dev now
//	POST /api/update/apply     update now: the hub when it is behind, then every machine
//	                           without waiting for it to be idle
//	PUT  /api/update/settings  {deadline_minutes, auto_resume}
//
// The hub mounts every route behind a person's authentication.
package fleetupdatehttp

import (
	"context"
	"net/http"
	"time"

	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/hubapi"
)

// Handler serves the self-update routes.
type Handler struct {
	svc *fleetupdate.Service
	mux *http.ServeMux
}

var routes = []hubapi.Route{
	{Pattern: "GET /api/update", Access: hubapi.Person},
	{Pattern: "POST /api/update/check", Access: hubapi.Person},
	{Pattern: "POST /api/update/apply", Access: hubapi.Person},
	{Pattern: "PUT /api/update/settings", Access: hubapi.Person},
}

// New returns the handler of svc's update.
func New(svc *fleetupdate.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for i, fn := range []http.HandlerFunc{h.get, h.check, h.apply, h.putSettings} {
		h.mux.HandleFunc(routes[i].Pattern, fn)
	}
	return h
}

// Routes lists the handler's routes and who may call them.
func (h *Handler) Routes() []hubapi.Route { return routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// get answers the update status.
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, h.svc.Status(r.Context()))
}

// check asks for a release check now and answers the status.
func (h *Handler) check(w http.ResponseWriter, r *http.Request) {
	h.svc.CheckNow()
	hubapi.WriteJSON(w, http.StatusAccepted, h.svc.Status(r.Context()))
}

// apply is Update now: it outlives the request by up to 30 seconds.
func (h *Handler) apply(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	h.svc.UpdateNow(ctx)
	hubapi.WriteJSON(w, http.StatusAccepted, h.svc.Status(r.Context()))
}

// putSettings stores the update settings and broadcasts the new status.
func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	var body fleetupdate.UpdateSettings
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := h.svc.SetSettings(r.Context(), body); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	h.svc.Broadcast()
	hubapi.WriteJSON(w, http.StatusOK, h.svc.Status(r.Context()))
}
