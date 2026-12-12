package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

func TestAutopilotPolicyFleetGetPutAndImportRoundTrip(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	// 1. GET /api/autopilot/policy returns sensible defaults for both tracks.
	code, body := cs.api(t, http.MethodGet, "/api/autopilot/policy", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/autopilot/policy = %d: %s", code, body)
	}
	var initial AutopilotPolicyBundle
	if err := json.Unmarshal(body, &initial); err != nil {
		t.Fatalf("unmarshal initial bundle: %v", err)
	}
	if initial.Scope != "fleet" {
		t.Fatalf("scope = %q, want fleet", initial.Scope)
	}
	if initial.DispatchUnit != store.DispatchUnitEpic || !initial.EpicAffinity {
		t.Fatalf("track1 defaults = (%q, %v), want (epic, true)", initial.DispatchUnit, initial.EpicAffinity)
	}
	if initial.RecoveryPolicy == nil || len(initial.RecoveryPolicy.Ladders) != len(store.RecoveryCategories) {
		t.Fatalf("recovery_policy missing default ladders: %+v", initial.RecoveryPolicy)
	}
	if initial.QuestionSettings.AutonomyLevel != store.QuestionAutonomyManual ||
		initial.QuestionSettings.DelegationGraceSeconds != 600 ||
		initial.QuestionSettings.AutoPermissionTimeoutSeconds != 90 {
		t.Fatalf("track2 defaults unexpected: %+v", initial.QuestionSettings)
	}

	// 2. PUT /api/autopilot/policy updates both Track 1 and Track 2 declaratively.
	putPayload := map[string]any{
		"dispatch_unit": "initiative",
		"epic_affinity": false,
		"routing_policy": map[string]any{
			"stages": map[string]any{
				"implement": []map[string]any{
					{
						"name":          "primary",
						"strategy":      "load_balance_even",
						"on_exhaustion": "wait_for_reset",
						"pool":          []map[string]any{{"agent": "claude", "model": "opus", "effort": "high"}},
					},
				},
			},
		},
		"recovery_policy": map[string]any{
			"ladders": map[string]any{
				"verify": []map[string]any{
					{"action": "retry_same", "max_attempts": 3},
					{"action": "switch_model_or_agent"},
					{"action": "escalate_to_decisions"},
				},
			},
		},
		"question_settings": map[string]any{
			"autonomy_level":                  "auto_override",
			"answer_source":                   "orchestrator",
			"delegation_grace_seconds":        300,
			"auto_permission_timeout_seconds": 60,
			"not_reversible_timeout":          "15m",
			"autopilot_loop_cap":              8,
			"prose_classifier":                "off",
			"category_routes": map[string]string{
				"implementation": "local_recommendation",
				"architecture":   "orchestrator",
				"risk":           "human_only",
			},
		},
	}
	code, body = cs.api(t, http.MethodPut, "/api/autopilot/policy", putPayload)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/autopilot/policy = %d: %s", code, body)
	}
	var updated AutopilotPolicyBundle
	if err := json.Unmarshal(body, &updated); err != nil {
		t.Fatalf("unmarshal updated bundle: %v", err)
	}
	if updated.DispatchUnit != store.DispatchUnitInitiative || updated.EpicAffinity {
		t.Fatalf("updated track1 = (%q, %v), want (initiative, false)", updated.DispatchUnit, updated.EpicAffinity)
	}
	if updated.RoutingPolicy == nil || len(updated.RoutingPolicy.Stages["implement"]) != 1 {
		t.Fatalf("updated routing_policy = %+v", updated.RoutingPolicy)
	}
	if got := updated.RecoveryPolicy.Ladders["verify"]; len(got) != 3 || got[0].MaxAttempts != 3 || got[1].Action != store.RecoveryActionSwitchModelOrAgent {
		t.Fatalf("updated recovery_policy.verify = %+v", got)
	}
	if updated.QuestionSettings.AutonomyLevel != store.QuestionAutonomyAutoOverride ||
		updated.QuestionSettings.DelegationGraceSeconds != 300 ||
		updated.QuestionSettings.AutoPermissionTimeoutSeconds != 60 ||
		updated.QuestionSettings.NotReversibleTimeout != question.NotReversible15m ||
		updated.QuestionSettings.AutopilotLoopCap != 8 ||
		updated.QuestionSettings.ProseClassifier != question.ProseClassifierOff ||
		updated.QuestionSettings.CategoryRoutes["architecture"] != question.DecisionRouteOrchestrator {
		t.Fatalf("updated question_settings = %+v", updated.QuestionSettings)
	}

	// 3. Re-importing the exact exported JSON from GET succeeds cleanly.
	code, exportedBytes := cs.api(t, http.MethodGet, "/api/autopilot/policy", nil)
	if code != http.StatusOK {
		t.Fatalf("GET export = %d", code)
	}
	var exported map[string]any
	if err := json.Unmarshal(exportedBytes, &exported); err != nil {
		t.Fatalf("unmarshal exported: %v", err)
	}
	code, body = cs.api(t, http.MethodPut, "/api/autopilot/policy", exported)
	if code != http.StatusOK {
		t.Fatalf("PUT re-import exported JSON = %d: %s", code, body)
	}
}

func TestAutopilotPolicyValidationRejectsInvalidBundlesAtomically(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	cases := []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "invalid dispatch_unit",
			payload: map[string]any{"dispatch_unit": "sprint"},
		},
		{
			name: "invalid routing_policy stage",
			payload: map[string]any{
				"dispatch_unit": "issue",
				"routing_policy": map[string]any{
					"stages": map[string]any{
						"deploy": []map[string]any{{"pool": []map[string]any{{"agent": "claude"}}}},
					},
				},
			},
		},
		{
			name: "invalid recovery_policy action",
			payload: map[string]any{
				"dispatch_unit": "issue",
				"recovery_policy": map[string]any{
					"ladders": map[string]any{
						"oom": []map[string]any{{"action": "reboot_universe"}},
					},
				},
			},
		},
		{
			name: "invalid question_settings auto_permission_timeout_seconds",
			payload: map[string]any{
				"dispatch_unit": "issue",
				"question_settings": map[string]any{
					"autonomy_level":                  "manual",
					"delegation_grace_seconds":        600,
					"auto_permission_timeout_seconds": 45,
				},
			},
		},
		{
			name: "invalid question_settings prose_classifier",
			payload: map[string]any{
				"question_settings": map[string]any{
					"autonomy_level":                  "manual",
					"delegation_grace_seconds":        600,
					"auto_permission_timeout_seconds": 90,
					"prose_classifier":                "cheapest",
				},
			},
		},
		{
			name: "question_settings prose_classifier named_agent without an agent",
			payload: map[string]any{
				"question_settings": map[string]any{
					"autonomy_level":                  "manual",
					"delegation_grace_seconds":        600,
					"auto_permission_timeout_seconds": 90,
					"prose_classifier":                "named_agent",
				},
			},
		},
		{
			name: "invalid question_settings category_routes",
			payload: map[string]any{
				"question_settings": map[string]any{
					"autonomy_level":                  "manual",
					"delegation_grace_seconds":        600,
					"auto_permission_timeout_seconds": 90,
					"category_routes":                 map[string]string{"risk": "magic_ball"},
				},
			},
		},
	}

	for _, tc := range cases {
		code, _ := cs.api(t, http.MethodPut, "/api/autopilot/policy", tc.payload)
		if code != http.StatusBadRequest {
			t.Errorf("%s: PUT status = %d, want 400", tc.name, code)
		}
	}

	// Verify atomic validation: dispatch_unit was NOT mutated by any of the rejected requests.
	code, body := cs.api(t, http.MethodGet, "/api/autopilot/policy", nil)
	if code != http.StatusOK {
		t.Fatalf("GET after invalid PUTs = %d", code)
	}
	var cur AutopilotPolicyBundle
	_ = json.Unmarshal(body, &cur)
	if cur.DispatchUnit != store.DispatchUnitEpic {
		t.Fatalf("dispatch_unit mutated to %q after rejected PUTs, want epic", cur.DispatchUnit)
	}
}

func TestAutopilotPolicyProjectScopeOverrides(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	if err := cs.st.CreateProject(ctx, store.Project{Name: "Alpha"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]

	// Unknown project -> 404
	if code, _ := cs.api(t, http.MethodGet, "/api/autopilot/policy?project_id=missing-proj", nil); code != http.StatusNotFound {
		t.Fatalf("GET missing project = %d, want 404", code)
	}

	// Update project-scoped policy via SID
	code, body := cs.api(t, http.MethodPut, "/api/autopilot/policy?project_id="+proj.SID, map[string]any{
		"dispatch_unit": "issue",
		"epic_affinity": false,
		"recovery_policy": map[string]any{
			"ladders": map[string]any{
				"timeout": []map[string]any{{"action": "give_up"}},
			},
		},
		"project_question_autonomy": "full_autopilot",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT project policy = %d: %s", code, body)
	}
	var got AutopilotPolicyBundle
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal project policy: %v", err)
	}
	if got.Scope != "project" || got.ProjectID != proj.ID {
		t.Fatalf("project scope metadata = (%q, %q), want (project, %q)", got.Scope, got.ProjectID, proj.ID)
	}
	if got.DispatchUnit != store.DispatchUnitIssue || got.EpicAffinity {
		t.Fatalf("project track1 = (%q, %v), want (issue, false)", got.DispatchUnit, got.EpicAffinity)
	}
	if len(got.RecoveryPolicy.Ladders["timeout"]) != 1 || got.RecoveryPolicy.Ladders["timeout"][0].Action != store.RecoveryActionGiveUp {
		t.Fatalf("project timeout ladder = %+v, want [give_up]", got.RecoveryPolicy.Ladders["timeout"])
	}
	// Non-overridden categories still inherit defaults.
	if len(got.RecoveryPolicy.Ladders["oom"]) != 2 || got.RecoveryPolicy.Ladders["oom"][0].Action != store.RecoveryActionMigrateMachine {
		t.Fatalf("project oom ladder = %+v, want default migrate_machine", got.RecoveryPolicy.Ladders["oom"])
	}
	if got.ProjectQuestionAutonomy != store.QuestionAutonomyFullAutopilot || got.QuestionSettings.AutonomyLevel != store.QuestionAutonomyFullAutopilot {
		t.Fatalf("project question autonomy = (%q, %q), want full_autopilot", got.ProjectQuestionAutonomy, got.QuestionSettings.AutonomyLevel)
	}

	// Fleet policy remains unchanged.
	code, body = cs.api(t, http.MethodGet, "/api/autopilot/policy", nil)
	if code != http.StatusOK {
		t.Fatalf("GET fleet = %d", code)
	}
	var fleet AutopilotPolicyBundle
	_ = json.Unmarshal(body, &fleet)
	if fleet.DispatchUnit != store.DispatchUnitEpic || !fleet.EpicAffinity {
		t.Fatalf("fleet policy was affected by project update: %+v", fleet)
	}
}
