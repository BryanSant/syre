// Package brokerhttp is the REST surface of the fleet transfer channel
// (internal/transfer/broker, SYR-M32P9):
//
//	POST /api/transfers         move repo state between machines (broker.MoveRequest)
//	POST /api/transfers/probe   probe a pair {from, to, direct_target?, fresh?}
//
// Every route is a person's.
package brokerhttp

import (
	"net/http"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/transfer/broker"
)

// Handler serves the transfer routes.
type Handler struct {
	svc *broker.Service
	mux *http.ServeMux
}

var routes = []hubapi.Route{
	{Pattern: "POST /api/transfers", Access: hubapi.Person},
	{Pattern: "POST /api/transfers/probe", Access: hubapi.Person},
}

// New returns the handler of svc's routes.
func New(svc *broker.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for i, fn := range []http.HandlerFunc{h.move, h.probe} {
		h.mux.HandleFunc(routes[i].Pattern, fn)
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return routes }

// ServeHTTP serves one of the routes.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// move serves POST /api/transfers: one move for an operator or tooling. The audit log
// records it.
func (h *Handler) move(w http.ResponseWriter, r *http.Request) {
	var req broker.MoveRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := h.svc.Move(r.Context(), req)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "result": res})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// probe serves POST /api/transfers/probe.
func (h *Handler) probe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		From         string `json:"from"`
		To           string `json:"to"`
		DirectTarget string `json:"direct_target,omitempty"`
		Fresh        bool   `json:"fresh,omitzero"`
	}
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	p, err := h.svc.Probe(r.Context(), req.From, req.To, req.DirectTarget, req.Fresh)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, p)
}
