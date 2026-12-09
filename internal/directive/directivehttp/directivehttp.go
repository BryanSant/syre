// Package directivehttp is the REST surface of policy directives and proposals
// (internal/directive):
//
//	GET  /api/directives                       directives {kind?, target?, active? (default true), limit?}
//	POST /api/directives                       create one {kind, target, until?, reason?, params?}
//	POST /api/directives/{id}/end              end one
//	POST /api/policy                           set_policy as the Orchestrator would call it
//	GET  /api/policy-proposals                 proposals {status?}
//	POST /api/policy-proposals/{id}/approve    apply a pending proposal
//	POST /api/policy-proposals/{id}/deny       drop a pending proposal
//
// {id} is an id or sid. Every route is a person's.
package directivehttp

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// Handler serves the directive and policy proposal routes.
type Handler struct {
	svc    *directive.Service
	refs   ids.Resolver
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's routes; refs resolves the {id} of each to an id.
func New(svc *directive.Service, refs ids.Resolver) *Handler {
	h := &Handler{svc: svc, refs: refs, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		kind    ids.Kind // the kind {id} names ("": no {id})
		fn      http.HandlerFunc
	}{
		{"GET /api/directives", "", h.list},
		{"POST /api/directives", "", h.create},
		{"POST /api/directives/{id}/end", ids.Directive, h.end},
		{"POST /api/policy", "", h.setPolicy},
		{"GET /api/policy-proposals", "", h.listProposals},
		{"POST /api/policy-proposals/{id}/approve", ids.Policy, h.approveProposal},
		{"POST /api/policy-proposals/{id}/deny", ids.Policy, h.denyProposal},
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

// list serves GET /api/directives.
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.DirectiveFilter{Kind: strings.TrimSpace(q.Get("kind"))}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		f.Limit = n
	}
	if target := strings.TrimSpace(q.Get("target")); target != "" {
		f.Target = h.svc.ResolveTarget(r.Context(), target)
	}
	active := strings.TrimSpace(q.Get("active"))
	if active == "" || active == "1" || strings.EqualFold(active, "true") {
		f.ActiveOnly = true
		f.Now = h.svc.Clock()
	}
	list, err := h.svc.List(r.Context(), f)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if list == nil {
		list = []store.Directive{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"directives": list})
}

// create serves POST /api/directives.
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind   string                `json:"kind"`
		Target string                `json:"target"`
		Until  string                `json:"until"`
		Reason string                `json:"reason"`
		Params store.DirectiveParams `json:"params"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	var until *time.Time
	if strings.TrimSpace(body.Until) != "" {
		t, err := directive.ParseUntil(body.Until)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "until must be RFC3339"})
			return
		}
		until = &t
	}
	d, err := h.svc.Create(r.Context(), directive.Input{
		Kind: body.Kind, Target: body.Target, Until: until, Reason: body.Reason, Params: body.Params,
	})
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, d)
}

// end serves POST /api/directives/{id}/end.
func (h *Handler) end(w http.ResponseWriter, r *http.Request) {
	d, err := h.svc.End(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "directive not found"})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusOK, d)
	}
}

// setPolicy serves POST /api/policy.
func (h *Handler) setPolicy(w http.ResponseWriter, r *http.Request) {
	var body fleetapi.SetPolicyInput
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := h.svc.SetPolicy(r.Context(), body)
	if err != nil {
		code := http.StatusBadRequest
		switch {
		case errors.Is(err, store.ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, directive.ErrPolicyReadOnly):
			code = http.StatusForbidden
		}
		hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// listProposals serves GET /api/policy-proposals.
func (h *Handler) listProposals(w http.ResponseWriter, r *http.Request) {
	f := store.PolicyProposalFilter{Status: strings.TrimSpace(r.URL.Query().Get("status"))}
	list, err := h.svc.Proposals(r.Context(), f)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if list == nil {
		list = []store.PolicyProposal{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"proposals": list})
}

// approveProposal serves POST /api/policy-proposals/{id}/approve.
func (h *Handler) approveProposal(w http.ResponseWriter, r *http.Request) {
	d, err := h.svc.ApprovePolicyProposal(r.Context(), r.PathValue("id"))
	if err != nil {
		writePolicyErr(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, d)
}

// denyProposal serves POST /api/policy-proposals/{id}/deny.
func (h *Handler) denyProposal(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.DenyPolicyProposal(r.Context(), r.PathValue("id"))
	if err != nil {
		writePolicyErr(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, p)
}

// writePolicyErr answers a proposal decision's error: 404 for an unknown proposal, 400
// otherwise.
func writePolicyErr(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, store.ErrNotFound) {
		code = http.StatusNotFound
	}
	hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
}
