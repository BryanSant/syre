// Package machineauthhttp is the REST surface of machine credentials and join codes
// (internal/machineauth):
//
//	POST /api/machines/join                     trade a join code for a credential (syred join)
//	POST /api/machines/join-codes               mint a join code
//	GET  /api/machines/join-codes/{id}          a join code's status
//	POST /api/machines/credentials/rotate       rotate manual machines' credentials {machine?}
//	GET  /api/workers/{id}/credential           a machine's credentials
//	POST /api/workers/{id}/credential/revoke    revoke a machine's credentials and disconnect it
//
// The join is authenticated by its code (hubapi.Public) and rate-limited; every other
// route is a person's. A machine {id} or machine is an id or sid.
package machineauthhttp

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/store"
)

// Hub is the hub's addresses a join code names.
type Hub interface {
	// PublicURL is the configured public URL ("" when unset).
	PublicURL() string
	// ListenAddr is the address the hub listens on.
	ListenAddr() string
}

// Handler serves the machine credential and join code routes.
type Handler struct {
	svc    *machineauth.Service
	refs   ids.Resolver
	hub    Hub
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's routes; refs resolves a machine ref to its id, and
// hub is the addresses a join code names.
func New(svc *machineauth.Service, refs ids.Resolver, hub Hub) *Handler {
	h := &Handler{svc: svc, refs: refs, hub: hub, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		access  hubapi.Access
		kind    ids.Kind // the kind {id} names ("": no {id}, or not a ref)
		fn      http.HandlerFunc
	}{
		{"POST /api/machines/join", hubapi.Public, "", h.join},
		{"POST /api/machines/join-codes", hubapi.Person, "", h.createJoinCode},
		{"GET /api/machines/join-codes/{id}", hubapi.Person, "", h.getJoinCode},
		{"POST /api/machines/credentials/rotate", hubapi.Person, "", h.rotate},
		{"GET /api/workers/{id}/credential", hubapi.Person, ids.Machine, h.getCredential},
		{"POST /api/workers/{id}/credential/revoke", hubapi.Person, ids.Machine, h.revokeCredential},
	} {
		fn := rt.fn
		if rt.kind != "" {
			fn = h.byRef(rt.kind, fn)
		}
		h.mux.HandleFunc(rt.pattern, fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: rt.access})
	}
	return h
}

// Routes lists the handler's routes and who may call them.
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

// join serves POST /api/machines/join: a throttled client is told when to try again
// before its body is read.
func (h *Handler) join(w http.ResponseWriter, r *http.Request) {
	a, err := h.svc.BeginJoin(auth.ClientIP(r))
	if err != nil {
		writeError(w, err)
		return
	}
	defer a.End()
	var req machineauth.JoinRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := a.Join(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// writeError answers err: a refused code is 401, too many codes or failed joins 429
// (with Retry-After for the joins), the rest by their kind.
func writeError(w http.ResponseWriter, err error) {
	if te, ok := errors.AsType[*machineauth.JoinThrottledError](err); ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(te.Wait.Seconds())+1))
		hubapi.WriteError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	switch {
	case errors.Is(err, machineauth.ErrBadJoinCode):
		hubapi.WriteError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, machineauth.ErrTooManyJoinCodes):
		hubapi.WriteError(w, http.StatusTooManyRequests, err.Error())
	default:
		hubapi.WriteDomainError(w, err)
	}
}

// createJoinCode serves POST /api/machines/join-codes.
func (h *Handler) createJoinCode(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.CreateJoinCode(r.Context(), h.joinHubURL(r))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, res)
}

// getJoinCode serves GET /api/machines/join-codes/{id}.
func (h *Handler) getJoinCode(w http.ResponseWriter, r *http.Request) {
	st, err := h.svc.JoinCode(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, st)
}

// joinHubURL is the hub URL a manual machine should join: the configured public URL,
// else the URL the browser used unless that is loopback, else this host's name and
// port.
func (h *Handler) joinHubURL(r *http.Request) string {
	public := strings.TrimSpace(h.hub.PublicURL())
	if public != "" {
		if u, err := url.Parse(public); err == nil && u.Host != "" {
			return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/")
		}
	}
	scheme := auth.RequestScheme(r)
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, ""
	}
	if host == "" || auth.IsLoopbackHost(host) {
		if name, _ := os.Hostname(); name != "" {
			host = name
		}
		if _, p, err := net.SplitHostPort(h.hub.ListenAddr()); err == nil && p != "" && p != "0" {
			port = p
		}
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	return scheme + "://" + host
}

// rotate serves POST /api/machines/credentials/rotate.
func (h *Handler) rotate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		// Machine limits the rotation to one machine (its id or m- sid).
		Machine string `json:"machine"`
	}
	if !hubapi.DecodeOptionalJSON(w, r, &body) {
		return
	}
	workerID := ""
	if ref := strings.TrimSpace(body.Machine); ref != "" {
		id, err := h.refs.ResolveID(r.Context(), ids.Machine, ref)
		if err != nil {
			hubapi.WriteError(w, http.StatusNotFound, "machine "+ref+" not found")
			return
		}
		workerID = id
	}
	res, err := h.svc.Rotate(r.Context(), workerID)
	if err != nil {
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// getCredential serves GET /api/workers/{id}/credential.
func (h *Handler) getCredential(w http.ResponseWriter, r *http.Request) {
	info, err := h.svc.Credentials(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, info)
}

// revokeCredential serves POST /api/workers/{id}/credential/revoke.
func (h *Handler) revokeCredential(w http.ResponseWriter, r *http.Request) {
	n, err := h.svc.RevokeMachine(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
}
