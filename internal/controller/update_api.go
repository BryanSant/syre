package controller

import (
	"context"
	"net/http"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
)

// Self-update REST API (SYR-6CE34): the Update dialog reads and drives it.
//
//	GET  /api/update           the status (also pushed as update.status)
//	POST /api/update/check     check syre.dev now
//	POST /api/update/apply     update now: the hub when it is behind, then every machine
//	                           without waiting for it to be idle
//	PUT  /api/update/settings  {deadline_minutes, auto_resume}
func (s *Server) registerUpdateRoutes() {
	s.mux.Handle("GET /api/update", s.requireBrowserAuth(s.handleGetUpdate))
	s.mux.Handle("POST /api/update/check", s.requireBrowserAuth(s.handleCheckUpdate))
	s.mux.Handle("POST /api/update/apply", s.requireBrowserAuth(s.handleApplyUpdate))
	s.mux.Handle("PUT /api/update/settings", s.requireBrowserAuth(s.handlePutUpdateSettings))
}

func (s *Server) handleGetUpdate(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, s.hub.updates.Status(r.Context()))
}

func (s *Server) handleCheckUpdate(w http.ResponseWriter, r *http.Request) {
	s.hub.updates.CheckNow()
	hubapi.WriteJSON(w, http.StatusAccepted, s.hub.updates.Status(r.Context()))
}

func (s *Server) handleApplyUpdate(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	s.hub.updates.UpdateNow(ctx)
	hubapi.WriteJSON(w, http.StatusAccepted, s.hub.updates.Status(r.Context()))
}

func (s *Server) handlePutUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body UpdateSettings
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := s.hub.updates.setSettings(r.Context(), body); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.hub.updates.broadcast()
	hubapi.WriteJSON(w, http.StatusOK, s.hub.updates.Status(r.Context()))
}
