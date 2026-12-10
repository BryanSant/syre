// Package subscriptionhttp is the REST surface of subscriptions, agent profiles and
// setup bindings (internal/subscription):
//
//	GET    /api/subscriptions[?provider=&status=]       the subscriptions (metadata only)
//	POST   /api/subscriptions                           a new one (subscription.CreateSubscriptionRequest)
//	POST   /api/subscriptions/import-from-machine       keep a machine's sign-in (subscription.ImportSubscriptionRequest)
//	GET    /api/subscriptions/{id}                      one
//	PATCH  /api/subscriptions/{id}                      change one (subscription.UpdateSubscriptionRequest)
//	DELETE /api/subscriptions/{id}                      delete one
//	PUT    /api/subscriptions/order                     {ids}: the person's order, every subscription once
//	PUT    /api/subscriptions/orchestrator              {id}: the one the Orchestrator runs on ("" for none)
//	GET    /api/agents/roster                           the agents set aside, their ranking, whose order it is
//	PUT    /api/agents/{agent}/active                   {active}: set an agent aside or offer it again
//	PUT    /api/agents/accounts/xai-management-key      {account_id, team_id, management_key} (write-only)
//	DELETE /api/agents/accounts/xai-management-key?account_id=
//	GET    /api/agent-profiles                          the agent profiles
//	POST   /api/agent-profiles                          a new one (subscription.UpsertAgentProfileRequest)
//	GET    /api/agent-profiles/{id}                     one
//	PATCH  /api/agent-profiles/{id}                     change one (subscription.PatchAgentProfileRequest)
//	DELETE /api/agent-profiles/{id}                     delete one
//	GET    /api/agent-setup                             the setup bindings
//	PUT    /api/agent-setup                             bind a scope (subscription.UpsertAgentSetupRequest)
//	DELETE /api/agent-setup/{scope}/{id}                unbind one
//
// Every route is a person's.
package subscriptionhttp

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

const (
	subscriptionNotFound = "subscription not found"
	profileNotFound      = "agent profile not found"
)

// Handler serves the subscription, agent profile and setup binding routes.
type Handler struct {
	svc    *subscription.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's routes.
func New(svc *subscription.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/subscriptions", h.list},
		{"POST /api/subscriptions", h.create},
		{"POST /api/subscriptions/import-from-machine", h.importFromMachine},
		{"PUT /api/subscriptions/order", h.reorder},
		{"PUT /api/subscriptions/orchestrator", h.setOrchestrator},
		{"GET /api/agents/roster", h.roster},
		{"PUT /api/agents/{agent}/active", h.setAgentActive},
		{"GET /api/subscriptions/{id}", h.get},
		{"PATCH /api/subscriptions/{id}", h.update},
		{"DELETE /api/subscriptions/{id}", h.delete},
		{"PUT /api/agents/accounts/xai-management-key", h.putXAIManagementKey},
		{"DELETE /api/agents/accounts/xai-management-key", h.deleteXAIManagementKey},
		{"GET /api/agent-profiles", h.listProfiles},
		{"POST /api/agent-profiles", h.createProfile},
		{"GET /api/agent-profiles/{id}", h.getProfile},
		{"PATCH /api/agent-profiles/{id}", h.updateProfile},
		{"DELETE /api/agent-profiles/{id}", h.deleteProfile},
		{"GET /api/agent-setup", h.listSetupBindings},
		{"PUT /api/agent-setup", h.upsertSetupBinding},
		{"DELETE /api/agent-setup/{scope}/{id}", h.deleteSetupBinding},
	} {
		h.mux.HandleFunc(rt.pattern, rt.fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: hubapi.Person})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

// ServeHTTP serves one of the routes.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// writeError answers err: a missing record is a 404 saying notFound, a clash a 409, a
// refused request a 400, the rest by their kind (500 for none).
func writeError(w http.ResponseWriter, err error, notFound string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, notFound)
	case errors.Is(err, store.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteDomainError(w, err)
	}
}

// decode reads the request body into v; false (a 400 answered) when it is not JSON.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.UnmarshalRead(r.Body, v); err != nil {
		hubapi.WriteError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return false
	}
	return true
}

// list serves GET /api/subscriptions[?provider=&status=].
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	metas, err := h.svc.Subscriptions(r.Context(), store.SubscriptionFilter{
		Provider: strings.TrimSpace(r.URL.Query().Get("provider")),
		Status:   protocol.SubscriptionStatus(strings.TrimSpace(r.URL.Query().Get("status"))),
	})
	if err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"subscriptions": metas})
}

// reorder serves PUT /api/subscriptions/order {ids}: every subscription once, in the
// order work uses them; a list from a view that is out of date is a 409.
func (h *Handler) reorder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := h.svc.Reorder(r.Context(), body.IDs); err != nil {
		writeError(w, err, subscriptionNotFound)
		return
	}
	h.list(w, r)
}

// setOrchestrator serves PUT /api/subscriptions/orchestrator {id}: the subscription the
// Orchestrator runs on ("" for none).
func (h *Handler) setOrchestrator(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := h.svc.SetOrchestrator(r.Context(), body.ID); err != nil {
		writeError(w, err, subscriptionNotFound)
		return
	}
	h.list(w, r)
}

// roster serves GET /api/agents/roster: the agents set aside, the agents' order and
// whether a person arranged the subscriptions (subscription.Roster).
func (h *Handler) roster(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, h.svc.Roster(r.Context()))
}

// setAgentActive serves PUT /api/agents/{agent}/active {active}; it answers with the
// roster.
func (h *Handler) setAgentActive(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Active bool `json:"active"`
	}
	if !decode(w, r, &body) {
		return
	}
	if _, err := h.svc.SetAgentActive(r.Context(), r.PathValue("agent"), body.Active); err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.Roster(r.Context()))
}

// get serves GET /api/subscriptions/{id}.
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	meta, err := h.svc.Subscription(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		writeError(w, err, subscriptionNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, meta)
}

// create serves POST /api/subscriptions.
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var req subscription.CreateSubscriptionRequest
	if !decode(w, r, &req) {
		return
	}
	meta, err := h.svc.CreateSubscription(r.Context(), req)
	if err != nil {
		writeError(w, err, subscriptionNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, meta)
}

// update serves PATCH /api/subscriptions/{id}: a missing subscription is a 404 before
// the body is read.
func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if _, err := h.svc.Subscription(r.Context(), id); err != nil {
		writeError(w, err, subscriptionNotFound)
		return
	}
	var req subscription.UpdateSubscriptionRequest
	if !decode(w, r, &req) {
		return
	}
	meta, err := h.svc.UpdateSubscription(r.Context(), id, req)
	if err != nil {
		writeError(w, err, subscriptionNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, meta)
}

// delete serves DELETE /api/subscriptions/{id}.
func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteSubscription(r.Context(), strings.TrimSpace(r.PathValue("id"))); err != nil {
		writeError(w, err, subscriptionNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// importFromMachine serves POST /api/subscriptions/import-from-machine: a machine that
// answers with nothing to keep is a 422, one that does not answer in time a 504.
func (h *Handler) importFromMachine(w http.ResponseWriter, r *http.Request) {
	var req subscription.ImportSubscriptionRequest
	if !decode(w, r, &req) {
		return
	}
	meta, err := h.svc.ImportFromMachine(r.Context(), req)
	switch {
	case errors.Is(err, subscription.ErrHarvest):
		hubapi.WriteError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, subscription.ErrHarvestTimeout):
		hubapi.WriteError(w, http.StatusGatewayTimeout, err.Error())
	case errors.Is(err, subscription.ErrHarvestCanceled):
		hubapi.WriteError(w, http.StatusRequestTimeout, err.Error())
	case err != nil:
		hubapi.WriteDomainError(w, err)
	default:
		hubapi.WriteJSON(w, http.StatusCreated, meta)
	}
}

// putXAIManagementKey serves PUT /api/agents/accounts/xai-management-key.
func (h *Handler) putXAIManagementKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID     string `json:"account_id"`
		TeamID        string `json:"team_id"`
		ManagementKey string `json:"management_key"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := h.svc.PutXAIManagementKey(r.Context(), body.AccountID, body.TeamID, body.ManagementKey); err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": true})
}

// deleteXAIManagementKey serves DELETE /api/agents/accounts/xai-management-key
// ?account_id=.
func (h *Handler) deleteXAIManagementKey(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteXAIManagementKey(r.Context(), r.URL.Query().Get("account_id")); err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": false})
}

// listProfiles serves GET /api/agent-profiles.
func (h *Handler) listProfiles(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Profiles(r.Context())
	if err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"profiles": out})
}

// getProfile serves GET /api/agent-profiles/{id}.
func (h *Handler) getProfile(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.Profile(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		writeError(w, err, profileNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, p)
}

// createProfile serves POST /api/agent-profiles.
func (h *Handler) createProfile(w http.ResponseWriter, r *http.Request) {
	var req subscription.UpsertAgentProfileRequest
	if !decode(w, r, &req) {
		return
	}
	p, err := h.svc.CreateProfile(r.Context(), req)
	if err != nil {
		writeError(w, err, profileNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, p)
}

// updateProfile serves PATCH /api/agent-profiles/{id}: a missing profile is a 404
// before the body is read.
func (h *Handler) updateProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if _, err := h.svc.Profile(r.Context(), id); err != nil {
		writeError(w, err, profileNotFound)
		return
	}
	var req subscription.PatchAgentProfileRequest
	if !decode(w, r, &req) {
		return
	}
	p, err := h.svc.UpdateProfile(r.Context(), id, req)
	if err != nil {
		writeError(w, err, profileNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, p)
}

// deleteProfile serves DELETE /api/agent-profiles/{id}.
func (h *Handler) deleteProfile(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteProfile(r.Context(), strings.TrimSpace(r.PathValue("id"))); err != nil {
		writeError(w, err, profileNotFound)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// listSetupBindings serves GET /api/agent-setup.
func (h *Handler) listSetupBindings(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.SetupBindings(r.Context())
	if err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"bindings": list})
}

// upsertSetupBinding serves PUT /api/agent-setup.
func (h *Handler) upsertSetupBinding(w http.ResponseWriter, r *http.Request) {
	var req subscription.UpsertAgentSetupRequest
	if !decode(w, r, &req) {
		return
	}
	b, err := h.svc.UpsertSetupBinding(r.Context(), req)
	if err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, b)
}

// deleteSetupBinding serves DELETE /api/agent-setup/{scope}/{id}.
func (h *Handler) deleteSetupBinding(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteSetupBinding(r.Context(), r.PathValue("scope"), r.PathValue("id")); err != nil {
		hubapi.WriteDomainError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
