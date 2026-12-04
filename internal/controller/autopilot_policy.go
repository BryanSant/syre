package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// AutopilotPolicyBundle is the unified declarative two-track Autopilot policy
// returned by GET /api/autopilot/policy and accepted by PUT /api/autopilot/policy
// (SYR-8D5WZ). Exported JSON can be imported directly without transformation.
type AutopilotPolicyBundle struct {
	Scope       string `json:"scope"` // "fleet" | "project"
	ProjectID   string `json:"project_id,omitempty"`
	ProjectName string `json:"project_name,omitempty"`

	// Track 1 · Pipeline & Routing
	DispatchUnit   string                `json:"dispatch_unit"`
	EpicAffinity   bool                  `json:"epic_affinity"`
	RoutingPolicy  *store.RoutingPolicy  `json:"routing_policy,omitzero"`
	RecoveryPolicy *store.RecoveryPolicy `json:"recovery_policy"`

	// Track 2 · Decisions
	QuestionSettings QuestionSettings `json:"question_settings"`

	// ProjectQuestionAutonomy is the project-scoped override when Scope == "project"
	// ("" inherits the fleet autonomy_level).
	ProjectQuestionAutonomy string `json:"project_question_autonomy,omitempty"`
}

// AutopilotPolicyUpdate is the declarative PUT /api/autopilot/policy payload.
// Nil pointer fields are left unchanged; Clear* booleans explicitly clear overrides.
type AutopilotPolicyUpdate struct {
	DispatchUnit            *string               `json:"dispatch_unit"`
	EpicAffinity            *bool                 `json:"epic_affinity"`
	RoutingPolicy           *store.RoutingPolicy  `json:"routing_policy"`
	ClearRoutingPolicy      bool                  `json:"clear_routing_policy,omitzero"`
	RecoveryPolicy          *store.RecoveryPolicy `json:"recovery_policy"`
	ClearRecoveryPolicy     bool                  `json:"clear_recovery_policy,omitzero"`
	QuestionSettings        *QuestionSettings     `json:"question_settings"`
	ProjectQuestionAutonomy *string               `json:"project_question_autonomy"`
}

func (s *Server) buildAutopilotPolicyBundle(ctx context.Context, proj *store.Project) AutopilotPolicyBundle {
	fleetUnit := s.hub.fleetDispatchUnit(ctx)
	fleetAffinity := s.hub.fleetEpicAffinity(ctx)
	fleetRouting := s.hub.fleetRoutingPolicy(ctx)
	fleetRecovery := s.hub.fleetRecoveryPolicy(ctx)
	qs := s.hub.questionSettings(ctx)

	if proj == nil {
		return AutopilotPolicyBundle{
			Scope:            "fleet",
			DispatchUnit:     fleetUnit,
			EpicAffinity:     fleetAffinity,
			RoutingPolicy:    fleetRouting,
			RecoveryPolicy:   mergeRecoveryPolicies(fleetRecovery, nil),
			QuestionSettings: qs,
		}
	}

	effQS := qs
	if lvl := store.NormalizeQuestionAutonomy(proj.Autonomy.QuestionAutonomy); lvl != "" && store.ValidQuestionAutonomy(lvl) {
		effQS.AutonomyLevel = lvl
	}
	return AutopilotPolicyBundle{
		Scope:                   "project",
		ProjectID:               proj.ID,
		ProjectName:             proj.Name,
		DispatchUnit:            effectiveDispatchUnitForProject(fleetUnit, *proj),
		EpicAffinity:            effectiveEpicAffinityForProject(fleetAffinity, *proj),
		RoutingPolicy:           mergeRoutingPolicies(fleetRouting, proj.RoutingPolicy),
		RecoveryPolicy:          mergeRecoveryPolicies(fleetRecovery, proj.RecoveryPolicy),
		QuestionSettings:        effQS,
		ProjectQuestionAutonomy: proj.Autonomy.QuestionAutonomy,
	}
}

func validateQuestionSettingsInput(s QuestionSettings) error {
	if lvl := store.NormalizeQuestionAutonomy(s.AutonomyLevel); lvl != "" && !store.ValidQuestionAutonomy(lvl) {
		return errors.New("question_settings.autonomy_level must be manual, auto_override, or full_autopilot")
	}
	if src := strings.ToLower(strings.TrimSpace(s.AnswerSource)); src != "" &&
		src != QuestionAnswerSourceRecommendation && src != QuestionAnswerSourceOrchestrator {
		return errors.New("question_settings.answer_source must be recommendation or orchestrator")
	}
	if s.CategoryRoutes != nil {
		for k, v := range s.CategoryRoutes {
			cat := strings.ToLower(strings.TrimSpace(k))
			if cat == "" {
				return errors.New("question_settings.category_routes keys must be non-empty category names")
			}
			route := strings.ToLower(strings.TrimSpace(v))
			if !validDecisionRoute(route) {
				return fmt.Errorf("question_settings.category_routes[%q] must be local_recommendation, orchestrator, or human_only", cat)
			}
		}
	}
	if s.DelegationGraceSeconds < 0 || s.DelegationGraceSeconds > 3600 {
		return errors.New("question_settings.delegation_grace_seconds must be between 0 and 3600")
	}
	if !validAutoPermissionTimeout(s.AutoPermissionTimeoutSeconds) {
		return errors.New("question_settings.auto_permission_timeout_seconds must be one of 0, 10, 30, 60, 90, 120, 300")
	}
	return nil
}

func validateAutopilotPolicyUpdate(u AutopilotPolicyUpdate, projectScoped bool) error {
	if u.DispatchUnit != nil {
		unit := store.NormalizeDispatchUnit(*u.DispatchUnit)
		if projectScoped {
			if unit != "" && !store.ValidDispatchUnit(unit) {
				return fmt.Errorf("invalid dispatch_unit %q: must be initiative, epic, ticket, or empty to inherit", *u.DispatchUnit)
			}
		} else {
			if !store.ValidDispatchUnit(unit) {
				return fmt.Errorf("invalid dispatch_unit %q: must be initiative, epic, or ticket", *u.DispatchUnit)
			}
		}
	}
	if u.RoutingPolicy != nil {
		if err := store.ValidateRoutingPolicy(u.RoutingPolicy); err != nil {
			return fmt.Errorf("invalid routing_policy: %w", err)
		}
	}
	if u.RecoveryPolicy != nil {
		if err := store.ValidateRecoveryPolicy(u.RecoveryPolicy); err != nil {
			return fmt.Errorf("invalid recovery_policy: %w", err)
		}
	}
	if u.QuestionSettings != nil {
		if err := validateQuestionSettingsInput(*u.QuestionSettings); err != nil {
			return err
		}
	}
	if u.ProjectQuestionAutonomy != nil {
		lvl := store.NormalizeQuestionAutonomy(*u.ProjectQuestionAutonomy)
		if !store.ValidQuestionAutonomy(lvl) {
			return fmt.Errorf("invalid project_question_autonomy %q: must be manual, auto_override, full_autopilot, or empty", *u.ProjectQuestionAutonomy)
		}
	}
	return nil
}

func (s *Server) handleGetAutopilotPolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectRef := strings.TrimSpace(r.URL.Query().Get("project_id"))
	if projectRef == "" {
		writeJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, nil))
		return
	}
	if id, err := s.store.ResolveID(ctx, ids.Project, projectRef); err == nil {
		projectRef = id
	}
	proj, err := s.store.GetProject(ctx, projectRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
			return
		}
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, &proj))
}

func (s *Server) handlePutAutopilotPolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body AutopilotPolicyUpdate
	if !decodeJSON(w, r, &body) {
		return
	}
	projectRef := strings.TrimSpace(r.URL.Query().Get("project_id"))
	projectScoped := projectRef != ""

	if err := validateAutopilotPolicyUpdate(body, projectScoped); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if !projectScoped {
		updates := map[string]string{}
		if body.DispatchUnit != nil {
			updates[dispatchUnitSetting] = store.NormalizeDispatchUnit(*body.DispatchUnit)
		}
		if body.EpicAffinity != nil {
			updates[epicAffinitySetting] = strconv.FormatBool(*body.EpicAffinity)
		}
		if body.ClearRoutingPolicy {
			updates[routingPolicySetting] = ""
		} else if body.RoutingPolicy != nil {
			norm := store.NormalizeRoutingPolicy(body.RoutingPolicy)
			if norm == nil {
				updates[routingPolicySetting] = ""
			} else {
				b, err := json.Marshal(norm)
				if err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
				updates[routingPolicySetting] = string(b)
			}
		}
		if body.ClearRecoveryPolicy {
			updates[recoveryPolicySetting] = ""
		} else if body.RecoveryPolicy != nil {
			norm := store.NormalizeRecoveryPolicy(body.RecoveryPolicy)
			if norm == nil {
				updates[recoveryPolicySetting] = ""
			} else {
				b, err := json.Marshal(norm)
				if err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
				updates[recoveryPolicySetting] = string(b)
			}
		}
		if len(updates) > 0 {
			if err := s.store.SetSettings(ctx, updates); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			recordSettingsAudit(ctx, s.hub, updates)
		}
		if body.QuestionSettings != nil {
			if _, err := s.hub.saveQuestionSettings(ctx, *body.QuestionSettings); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if !s.hub.fleetPaused(ctx) {
			s.hub.kickScheduler()
		}
		writeJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, nil))
		return
	}

	if id, err := s.store.ResolveID(ctx, ids.Project, projectRef); err == nil {
		projectRef = id
	}
	proj, err := s.store.GetProject(ctx, projectRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
			return
		}
		writeWorkError(w, err)
		return
	}

	if body.DispatchUnit != nil {
		proj.DispatchUnit = store.NormalizeDispatchUnit(*body.DispatchUnit)
	}
	if body.EpicAffinity != nil {
		v := *body.EpicAffinity
		proj.EpicAffinity = &v
	}
	if body.ClearRoutingPolicy {
		proj.RoutingPolicy = nil
	} else if body.RoutingPolicy != nil {
		proj.RoutingPolicy = store.NormalizeRoutingPolicy(body.RoutingPolicy)
	}
	if body.ClearRecoveryPolicy {
		proj.RecoveryPolicy = nil
	} else if body.RecoveryPolicy != nil {
		proj.RecoveryPolicy = store.NormalizeRecoveryPolicy(body.RecoveryPolicy)
	}
	if body.ProjectQuestionAutonomy != nil {
		proj.Autonomy.QuestionAutonomy = store.NormalizeQuestionAutonomy(*body.ProjectQuestionAutonomy)
	} else if body.QuestionSettings != nil && strings.TrimSpace(body.QuestionSettings.AutonomyLevel) != "" {
		proj.Autonomy.QuestionAutonomy = store.NormalizeQuestionAutonomy(body.QuestionSettings.AutonomyLevel)
	}

	if err := s.store.UpdateProject(ctx, proj); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate("project", proj)
	if !s.hub.fleetPaused(ctx) {
		s.hub.kickScheduler()
	}
	writeJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, &proj))
}
