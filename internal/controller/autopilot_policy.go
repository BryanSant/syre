package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

// AutopilotPolicyBundle is the unified declarative two-track Autopilot policy
// returned by GET /api/autopilot/policy and accepted by PUT /api/autopilot/policy
// (SYR-8D5WZ). Exported JSON can be imported directly without transformation.
type AutopilotPolicyBundle struct {
	Scope       string `json:"scope"` // "fleet" | "project"
	ProjectID   string `json:"project_id,omitempty"`
	ProjectName string `json:"project_name,omitempty"`

	// Track 1 · Queue & Routing
	DispatchUnit   string                `json:"dispatch_unit"`
	EpicAffinity   bool                  `json:"epic_affinity"`
	RoutingPolicy  *store.RoutingPolicy  `json:"routing_policy,omitzero"`
	RecoveryPolicy *store.RecoveryPolicy `json:"recovery_policy"`

	// Track 2 · Decisions
	QuestionSettings question.Settings `json:"question_settings"`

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
	QuestionSettings        *question.Settings    `json:"question_settings"`
	ProjectQuestionAutonomy *string               `json:"project_question_autonomy"`
}

func (s *Server) buildAutopilotPolicyBundle(ctx context.Context, proj *store.Project) AutopilotPolicyBundle {
	fleetUnit := s.hub.fleetDispatchUnit(ctx)
	fleetAffinity := s.hub.fleetEpicAffinity(ctx)
	fleetRouting := s.hub.fleetRoutingPolicy(ctx)
	fleetRecovery := s.hub.fleetRecoveryPolicy(ctx)
	qs := s.hub.questions.Settings(ctx)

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

func validateQuestionSettingsInput(s question.Settings) error {
	if lvl := store.NormalizeQuestionAutonomy(s.AutonomyLevel); lvl != "" && !store.ValidQuestionAutonomy(lvl) {
		return errors.New("question_settings.autonomy_level must be manual, auto_override, or full_autopilot")
	}
	if src := strings.ToLower(strings.TrimSpace(s.AnswerSource)); src != "" &&
		src != question.AnswerSourceRecommendation && src != question.AnswerSourceOrchestrator {
		return errors.New("question_settings.answer_source must be recommendation or orchestrator")
	}
	if s.CategoryRoutes != nil {
		for k, v := range s.CategoryRoutes {
			cat := strings.ToLower(strings.TrimSpace(k))
			if cat == "" {
				return errors.New("question_settings.category_routes keys must be non-empty category names")
			}
			route := strings.ToLower(strings.TrimSpace(v))
			if !question.ValidDecisionRoute(route) {
				return fmt.Errorf("question_settings.category_routes[%q] must be local_recommendation, orchestrator, or human_only", cat)
			}
		}
	}
	if s.DelegationGraceSeconds < 0 || s.DelegationGraceSeconds > 3600 {
		return errors.New("question_settings.delegation_grace_seconds must be between 0 and 3600")
	}
	if !question.ValidAutoPermissionTimeout(s.AutoPermissionTimeoutSeconds) {
		return errors.New("question_settings.auto_permission_timeout_seconds must be one of 0, 10, 30, 60, 90, 120, 300")
	}
	if s.NotReversibleTimeout != "" && !s.NotReversibleTimeout.Valid() {
		return errors.New("question_settings.not_reversible_timeout must be one of unlimited, 1h, 30m, 15m, 10m, 5m, 1m")
	}
	if s.AutopilotLoopCap != 0 && !question.ValidAutopilotLoopCap(s.AutopilotLoopCap) {
		return fmt.Errorf("question_settings.autopilot_loop_cap must be between %d and %d", question.MinAutopilotLoopCap, question.MaxAutopilotLoopCap)
	}
	return nil
}

func validateAutopilotPolicyUpdate(u AutopilotPolicyUpdate, projectScoped bool) error {
	if u.DispatchUnit != nil {
		unit := store.NormalizeDispatchUnit(*u.DispatchUnit)
		if projectScoped {
			if unit != "" && !store.ValidDispatchUnit(unit) {
				return fmt.Errorf("invalid dispatch_unit %q: must be initiative, epic, issue, or empty to inherit", *u.DispatchUnit)
			}
		} else {
			if !store.ValidDispatchUnit(unit) {
				return fmt.Errorf("invalid dispatch_unit %q: must be initiative, epic, or issue", *u.DispatchUnit)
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
		hubapi.WriteJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, nil))
		return
	}
	if id, err := s.store.ResolveID(ctx, ids.Project, projectRef); err == nil {
		projectRef = id
	}
	proj, err := s.store.GetProject(ctx, projectRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
			return
		}
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, &proj))
}

func (s *Server) handlePutAutopilotPolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body AutopilotPolicyUpdate
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	projectRef := strings.TrimSpace(r.URL.Query().Get("project_id"))
	projectScoped := projectRef != ""

	if err := validateAutopilotPolicyUpdate(body, projectScoped); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if !projectScoped {
		// Fleet settings go through their Hub writers (settings.go), the same ones
		// PUT /api/settings uses.
		var writes []func() error
		if body.DispatchUnit != nil {
			writes = append(writes, func() error { return s.hub.SetFleetDispatchUnit(ctx, *body.DispatchUnit) })
		}
		if body.EpicAffinity != nil {
			writes = append(writes, func() error { return s.hub.SetFleetEpicAffinity(ctx, *body.EpicAffinity) })
		}
		if body.ClearRoutingPolicy {
			writes = append(writes, func() error { return s.hub.SetFleetRoutingPolicy(ctx, nil) })
		} else if body.RoutingPolicy != nil {
			writes = append(writes, func() error { return s.hub.SetFleetRoutingPolicy(ctx, body.RoutingPolicy) })
		}
		if body.ClearRecoveryPolicy {
			writes = append(writes, func() error { return s.hub.SetFleetRecoveryPolicy(ctx, nil) })
		} else if body.RecoveryPolicy != nil {
			writes = append(writes, func() error { return s.hub.SetFleetRecoveryPolicy(ctx, body.RecoveryPolicy) })
		}
		for _, write := range writes {
			if err := write(); err != nil {
				writeSettingsError(w, err)
				return
			}
		}
		if body.QuestionSettings != nil {
			if _, err := s.hub.questions.SaveSettings(ctx, *body.QuestionSettings); err != nil {
				hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if !s.hub.fleetPaused(ctx) {
			s.hub.kickScheduler()
		}
		hubapi.WriteJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, nil))
		return
	}

	if id, err := s.store.ResolveID(ctx, ids.Project, projectRef); err == nil {
		projectRef = id
	}
	proj, err := s.store.GetProject(ctx, projectRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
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
	s.hub.broadcastFleetUpdate(protocol.FleetKindProject, proj)
	if !s.hub.fleetPaused(ctx) {
		s.hub.kickScheduler()
	}
	hubapi.WriteJSON(w, http.StatusOK, s.buildAutopilotPolicyBundle(ctx, &proj))
}
