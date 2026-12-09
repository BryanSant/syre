package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/branchtpl"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/textutil"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/stall"
	"github.com/BryanSant/syre/internal/store"
)

// llmAPIKeySetting holds the orchestrator's LLM API key, sealed for this key.
const llmAPIKeySetting = "llm_api_key"

// errInvalidSettings wraps validation failures so handlers can map them to 400.
type errInvalidSettings struct{ err error }

func (e errInvalidSettings) Error() string { return "invalid settings: " + e.err.Error() }
func (e errInvalidSettings) Unwrap() error { return e.err }

// SettingsUpdate is a partial settings change (PUT /api/settings). Nil fields are left
// untouched.
type SettingsUpdate struct {
	LLMProvider           *string                  `json:"llm_provider"`
	LLMModel              *string                  `json:"llm_model"`
	LLMBaseURL            *string                  `json:"llm_base_url"`
	LLMAPIKey             *string                  `json:"llm_api_key"`
	ClearAPIKey           bool                     `json:"clear_api_key"`
	DefaultAgent          *string                  `json:"default_agent"`
	DefaultModel          *string                  `json:"default_model"`
	DefaultPermissionMode *protocol.PermissionMode `json:"default_permission_mode"`
	TerminalFontSize      *int                     `json:"terminal_font_size"`
	ChatFontSize          *int                     `json:"chat_font_size"`
	NotifySound           *bool                    `json:"notify_sound"`
	NotifyDesktop         *bool                    `json:"notify_desktop"`
	VetoAckMinutes        *int                     `json:"veto_ack_minutes"`
	// DeviceIdleDays is the sliding expiry of device credentials (1-3650 days).
	DeviceIdleDays *int `json:"device_idle_days"`
	// Global delivery defaults (SYR-H50YW).
	DefaultDeliveryMode *store.DeliveryMode `json:"default_delivery_mode"`
	DefaultMergeStyle   *string             `json:"default_merge_style"`
	// IssueLeaseTTLSeconds is the duration of an issue lease in seconds (default 600 = 10m).
	IssueLeaseTTLSeconds *int `json:"issue_lease_ttl_seconds"`
	// VerifyTimeoutSeconds is the verification command timeout in seconds (default 1200 = 20m).
	VerifyTimeoutSeconds *int `json:"verify_timeout_seconds"`
	// PulseDebounceSeconds is the board pulse batching window in seconds (default 20s).
	PulseDebounceSeconds *int `json:"pulse_debounce_seconds"`
	// AutopilotGlobal enables Autopilot Play across all projects unless explicitly paused.
	AutopilotGlobal *bool `json:"autopilot_global"`
	// OrchestratorPolicyWrites is tighten (default), confirm, or none.
	OrchestratorPolicyWrites *string `json:"orchestrator_policy_writes"`
	// OverrideSelfApprove lets the orchestrator approve its own override requests. It is
	// set over REST only (no MCP tool changes settings, and MCP credentials never reach
	// REST), so an agent cannot turn on its own approvals.
	OverrideSelfApprove *bool `json:"override_self_approve"`
	// OrchestratorWorkerID is the machine new Orchestrator chats run on ("" = the hub's own
	// machine; SYR-CNMDK).
	OrchestratorWorkerID *string `json:"orchestrator_worker_id"`
	// WorkspaceFolder is the home-relative folder used on every machine ("src"; "" =
	// the top suggestion; SYR-W3SVZ).
	WorkspaceFolder *string `json:"workspace_folder"`
	// BranchTemplate is the fleet's branch-name template ("" = Syre's own default;
	// a project's own template wins; SYR-3XZER).
	BranchTemplate *string `json:"branch_template"`
	// DispatchUnit is the fleet's default scheduling granularity:
	// "initiative" | "epic" (default) | "issue" (SYR-RMP1P).
	DispatchUnit *string `json:"dispatch_unit"`
	// EpicAffinity enables keeping sibling issues of an epic on the same machine
	// when capacity allows (default true; SYR-RMP1P).
	EpicAffinity *bool `json:"epic_affinity"`
	// RoutingPolicy configures fleet-default per-stage model/subscription routing
	// waterfalls and exhaustion policies (SYR-7PHCM).
	RoutingPolicy *store.RoutingPolicy `json:"routing_policy"`
	// RecoveryPolicy configures fleet-default per-category failure recovery ladders (SYR-8D5WZ).
	RecoveryPolicy *store.RecoveryPolicy `json:"recovery_policy"`
	// Stall is the stall handling ladder, replaced as a whole
	// (docs/design/stall-handling.md).
	Stall *stall.Settings `json:"stall"`
}

// applySettings validates, persists and activates a settings change in one place:
// it updates s.cfg under cfgMu, writes SQLite, and hot-reloads the orchestrator.
// Settings that have their own Hub writer (global Autopilot and the fleet queue
// policy) are validated here with everything else and then written through that writer,
// so every surface audits them and records them on the fleet timeline the same way.
func (s *Server) applySettings(ctx context.Context, u SettingsUpdate) error {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	updates := make(map[string]string)
	next, err := s.orchestratorSettings(u, updates)
	if err != nil {
		return err
	}
	if err := s.preferenceSettings(ctx, u, updates); err != nil {
		return err
	}
	if err := boundedSettings(u, updates); err != nil {
		return err
	}
	hubWrites, err := s.hubOwnedSettings(ctx, u, updates)
	if err != nil {
		return err
	}

	if len(updates) > 0 {
		if err := s.store.SetSettings(ctx, updates); err != nil {
			return err
		}
	}
	if next != s.cfg.Orchestrator {
		s.cfg.Orchestrator = next
		if err := s.orch.UpdateConfig(next); err != nil {
			return errInvalidSettings{err}
		}
		s.orch.SetMaxTokens(next.MaxTokens)
	}
	if u.DeviceIdleDays != nil {
		s.auth.SetIdleExpiry(idleDuration(*u.DeviceIdleDays))
	}
	recordSettingsAudit(ctx, s.hub, updates)
	for _, write := range hubWrites {
		if err := write(); err != nil {
			return err
		}
	}
	return nil
}

// orchestratorSettings returns the Orchestrator's LLM config with the update's
// provider, model, base URL and API key (sealed into updates) applied, validated.
// The caller holds cfgMu.
func (s *Server) orchestratorSettings(u SettingsUpdate, updates map[string]string) (config.OrchestratorConfig, error) {
	next := s.cfg.Orchestrator
	if u.LLMProvider != nil {
		if v := strings.TrimSpace(*u.LLMProvider); v != "" {
			next.Provider = v
			updates["llm_provider"] = v
		}
	}
	if u.LLMModel != nil {
		v := strings.TrimSpace(*u.LLMModel)
		next.Model = v
		updates["llm_model"] = v
	}
	if u.LLMBaseURL != nil {
		v := strings.TrimSpace(*u.LLMBaseURL)
		next.BaseURL = v
		updates["llm_base_url"] = v
	}
	if u.ClearAPIKey {
		next.APIKey = ""
		updates[llmAPIKeySetting] = ""
	} else if u.LLMAPIKey != nil && strings.TrimSpace(*u.LLMAPIKey) != "" {
		v := strings.TrimSpace(*u.LLMAPIKey)
		next.APIKey = v
		sealed, err := s.secrets.Seal(secrets.Setting(llmAPIKeySetting), v)
		if err != nil {
			return next, fmt.Errorf("encrypt API key: %w", err)
		}
		updates[llmAPIKeySetting] = sealed
	}
	if err := validateOrchestratorConfig(next); err != nil {
		return next, errInvalidSettings{err}
	}
	return next, nil
}

// preferenceSettings validates the update's defaults, stall ladder, branch
// template, workspace folder, Orchestrator machine and display preferences into
// updates.
func (s *Server) preferenceSettings(ctx context.Context, u SettingsUpdate, updates map[string]string) error {
	if u.DefaultAgent != nil {
		updates["default_agent"] = strings.TrimSpace(*u.DefaultAgent)
	}
	if u.Stall != nil {
		if err := stall.ApplySettings(*u.Stall, updates); err != nil {
			return errInvalidSettings{err}
		}
	}
	if u.BranchTemplate != nil {
		tpl := strings.TrimSpace(*u.BranchTemplate)
		if err := branchtpl.Validate(tpl); err != nil {
			return errInvalidSettings{err}
		}
		updates[branchTemplateSetting] = tpl
	}
	if u.WorkspaceFolder != nil {
		f, err := normalizeWorkspaceFolder(*u.WorkspaceFolder)
		if err != nil {
			return errInvalidSettings{err}
		}
		updates[workspaceFolderSetting] = f
	}
	if u.OrchestratorWorkerID != nil {
		id := s.hub.resolveMachine(ctx, strings.TrimSpace(*u.OrchestratorWorkerID))
		if id != "" {
			if _, err := s.store.GetWorker(ctx, id); err != nil {
				return errInvalidSettings{errors.New("unknown machine " + *u.OrchestratorWorkerID)}
			}
		}
		updates[orchestratorWorkerSetting] = id
	}
	if u.DefaultModel != nil {
		updates["default_model"] = strings.TrimSpace(*u.DefaultModel)
	}
	if u.DefaultPermissionMode != nil {
		switch v := *u.DefaultPermissionMode; v {
		case protocol.PermissionFullAccess, protocol.PermissionSandboxed:
			updates["default_permission_mode"] = string(v)
		}
	}
	if u.TerminalFontSize != nil && *u.TerminalFontSize >= 10 && *u.TerminalFontSize <= 24 {
		updates["terminal_font_size"] = strconv.Itoa(*u.TerminalFontSize)
	}
	if u.ChatFontSize != nil && *u.ChatFontSize >= 11 && *u.ChatFontSize <= 24 {
		updates["chat_font_size"] = strconv.Itoa(*u.ChatFontSize)
	}
	if u.NotifySound != nil {
		updates["notify_sound"] = strconv.FormatBool(*u.NotifySound)
	}
	if u.NotifyDesktop != nil {
		updates["notify_desktop"] = strconv.FormatBool(*u.NotifyDesktop)
	}
	return nil
}

// boundedSettings validates the update's ranged and enumerated settings (veto
// acknowledgement, device idle expiry, delivery and merge defaults, lease, verify
// and pulse timings) into updates.
func boundedSettings(u SettingsUpdate, updates map[string]string) error {
	if u.VetoAckMinutes != nil {
		if *u.VetoAckMinutes < 1 || *u.VetoAckMinutes > 24*60 {
			return errInvalidSettings{errors.New("veto_ack_minutes must be between 1 and 1440")}
		}
		updates[vetoAckSetting] = strconv.Itoa(*u.VetoAckMinutes)
	}
	if u.DeviceIdleDays != nil {
		if *u.DeviceIdleDays < 1 || *u.DeviceIdleDays > maxDeviceIdleDays {
			return errInvalidSettings{errors.New("device_idle_days must be between 1 and 3650")}
		}
		updates[deviceIdleSetting] = strconv.Itoa(*u.DeviceIdleDays)
	}
	if u.DefaultDeliveryMode != nil {
		v := *u.DefaultDeliveryMode
		if !store.ValidDeliveryMode(v) {
			return errInvalidSettings{fmt.Errorf("invalid default_delivery_mode %q", v)}
		}
		updates[deliveryModeSetting] = string(v)
	}
	if u.DefaultMergeStyle != nil {
		v := strings.TrimSpace(*u.DefaultMergeStyle)
		if !store.ValidMergeStyle(v) {
			return errInvalidSettings{fmt.Errorf("invalid default_merge_style %q", v)}
		}
		updates[mergeStyleSetting] = v
	}
	if u.IssueLeaseTTLSeconds != nil {
		if *u.IssueLeaseTTLSeconds < minIssueLeaseTTLSeconds || *u.IssueLeaseTTLSeconds > maxIssueLeaseTTLSeconds {
			return errInvalidSettings{fmt.Errorf("%s must be between %d and %d", issueLeaseTTLSetting, minIssueLeaseTTLSeconds, maxIssueLeaseTTLSeconds)}
		}
		updates[issueLeaseTTLSetting] = strconv.Itoa(*u.IssueLeaseTTLSeconds)
	}
	if u.VerifyTimeoutSeconds != nil {
		if *u.VerifyTimeoutSeconds < minVerifyTimeoutSeconds || *u.VerifyTimeoutSeconds > maxVerifyTimeoutSeconds {
			return errInvalidSettings{fmt.Errorf("%s must be between %d and %d", verifyTimeoutSetting, minVerifyTimeoutSeconds, maxVerifyTimeoutSeconds)}
		}
		updates[verifyTimeoutSetting] = strconv.Itoa(*u.VerifyTimeoutSeconds)
	}
	if u.PulseDebounceSeconds != nil {
		if *u.PulseDebounceSeconds < minPulseDebounceSeconds || *u.PulseDebounceSeconds > maxPulseDebounceSeconds {
			return errInvalidSettings{fmt.Errorf("%s must be between %d and %d", pulseDebounceSetting, minPulseDebounceSeconds, maxPulseDebounceSeconds)}
		}
		updates[pulseDebounceSetting] = strconv.Itoa(*u.PulseDebounceSeconds)
	}
	return nil
}

// hubOwnedSettings validates the update's fleet policy settings. The Orchestrator
// policy settings go into updates; global Autopilot and the fleet queue policy are
// returned as writes their own Hub writer makes after the rest are stored.
func (s *Server) hubOwnedSettings(ctx context.Context, u SettingsUpdate, updates map[string]string) ([]func() error, error) {
	// Hub-owned settings: validated now, written after the rest by their own writer.
	var hubWrites []func() error
	if u.AutopilotGlobal != nil {
		play := *u.AutopilotGlobal
		hubWrites = append(hubWrites, func() error {
			_, err := s.hub.SetGlobalAutopilot(ctx, play)
			return err
		})
	}
	if u.OrchestratorPolicyWrites != nil {
		v, err := directive.NormalizePolicyWrites(*u.OrchestratorPolicyWrites)
		if err != nil {
			return nil, errInvalidSettings{err}
		}
		updates[directive.PolicyWritesSetting] = string(v)
	}
	if u.OverrideSelfApprove != nil {
		updates[overrideSelfApproveSetting] = strconv.FormatBool(*u.OverrideSelfApprove)
	}
	if u.DispatchUnit != nil {
		if _, err := fleetDispatchUnitValue(*u.DispatchUnit); err != nil {
			return nil, err
		}
		unit := *u.DispatchUnit
		hubWrites = append(hubWrites, func() error { return s.hub.SetFleetDispatchUnit(ctx, unit) })
	}
	if u.EpicAffinity != nil {
		on := *u.EpicAffinity
		hubWrites = append(hubWrites, func() error { return s.hub.SetFleetEpicAffinity(ctx, on) })
	}
	if u.RoutingPolicy != nil {
		if _, err := fleetRoutingPolicyValue(u.RoutingPolicy); err != nil {
			return nil, err
		}
		rp := u.RoutingPolicy
		hubWrites = append(hubWrites, func() error { return s.hub.SetFleetRoutingPolicy(ctx, rp) })
	}
	if u.RecoveryPolicy != nil {
		if _, err := fleetRecoveryPolicyValue(u.RecoveryPolicy); err != nil {
			return nil, err
		}
		rp := u.RecoveryPolicy
		hubWrites = append(hubWrites, func() error { return s.hub.SetFleetRecoveryPolicy(ctx, rp) })
	}
	return hubWrites, nil
}

// --- One writer per fleet setting ---
//
// Global Autopilot (SetGlobalAutopilot) and the fleet queue policy below (dispatch unit,
// routing) are written only through these Hub methods, whatever the surface (PUT /api/settings,
// PUT /api/autopilot/policy, the MCP control tool, RemoteFleetClient), so each change is
// validated, normalized, stored, audited and put on the fleet timeline the same way.

// fleetSettingAction is the fleet-timeline action recorded for a fleet policy setting change.
const fleetSettingAction = "settings_update"

// fleetDispatchUnitValue validates and normalizes a fleet dispatch_unit.
func fleetDispatchUnitValue(unit string) (string, error) {
	v := store.NormalizeDispatchUnit(unit)
	if !store.ValidDispatchUnit(v) {
		return "", errInvalidSettings{fmt.Errorf("invalid dispatch_unit %q: must be initiative, epic, or issue", unit)}
	}
	return v, nil
}

// fleetRoutingPolicyValue validates, normalizes and encodes a fleet routing policy
// ("" when p is nil or empty: the setting is cleared).
func fleetRoutingPolicyValue(p *store.RoutingPolicy) (string, error) {
	if err := store.ValidateRoutingPolicy(p); err != nil {
		return "", errInvalidSettings{fmt.Errorf("invalid routing_policy: %w", err)}
	}
	norm := store.NormalizeRoutingPolicy(p)
	if norm == nil {
		return "", nil
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return "", fmt.Errorf("marshal routing_policy: %w", err)
	}
	return string(b), nil
}

// fleetRecoveryPolicyValue validates, normalizes and encodes a fleet recovery policy
// ("" when p is nil or empty: the setting is cleared).
func fleetRecoveryPolicyValue(p *store.RecoveryPolicy) (string, error) {
	if err := store.ValidateRecoveryPolicy(p); err != nil {
		return "", errInvalidSettings{fmt.Errorf("invalid recovery_policy: %w", err)}
	}
	norm := store.NormalizeRecoveryPolicy(p)
	if norm == nil {
		return "", nil
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return "", fmt.Errorf("marshal recovery_policy: %w", err)
	}
	return string(b), nil
}

// SetFleetDispatchUnit sets the fleet default scheduling granularity.
func (h *Hub) SetFleetDispatchUnit(ctx context.Context, unit string) error {
	v, err := fleetDispatchUnitValue(unit)
	if err != nil {
		return err
	}
	return h.writeFleetSetting(ctx, dispatchUnitSetting, v, "the fleet dispatch unit")
}

// SetFleetEpicAffinity turns fleet-default epic machine affinity on or off.
func (h *Hub) SetFleetEpicAffinity(ctx context.Context, on bool) error {
	return h.writeFleetSetting(ctx, epicAffinitySetting, strconv.FormatBool(on), "fleet epic affinity")
}

// SetFleetRoutingPolicy replaces the fleet routing policy (nil or empty clears it).
func (h *Hub) SetFleetRoutingPolicy(ctx context.Context, p *store.RoutingPolicy) error {
	v, err := fleetRoutingPolicyValue(p)
	if err != nil {
		return err
	}
	return h.writeFleetSetting(ctx, routingPolicySetting, v, "the fleet routing policy")
}

// SetFleetRecoveryPolicy replaces the fleet recovery policy (nil or empty clears it).
func (h *Hub) SetFleetRecoveryPolicy(ctx context.Context, p *store.RecoveryPolicy) error {
	v, err := fleetRecoveryPolicyValue(p)
	if err != nil {
		return err
	}
	return h.writeFleetSetting(ctx, recoveryPolicySetting, v, "the fleet recovery policy")
}

// writeFleetSetting stores one validated fleet setting, audits it by key name, records
// it on the fleet timeline and wakes the scheduler (placement may change).
func (h *Hub) writeFleetSetting(ctx context.Context, key, value, what string) error {
	if err := h.store.SetSettings(ctx, map[string]string{key: value}); err != nil {
		return err
	}
	recordSettingsAudit(ctx, h, map[string]string{key: value})
	causedBy := cause.From(ctx)
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind:     store.EventKindAction,
		Action:   fleetSettingAction,
		Cause:    causedBy,
		Summary:  fmt.Sprintf("%s changed %s", textutil.Capitalize(cause.DescribeActor(causedBy)), what),
		MetaJSON: audit.Meta(map[string]any{"key": key}),
	})
	if !h.fleetPaused(ctx) {
		h.kickScheduler()
	}
	return nil
}

// recordSettingsAudit audits a settings change by key name only. Values are never
// recorded: llm_api_key is a secret and the others are not needed to audit.
func recordSettingsAudit(ctx context.Context, h *Hub, updates map[string]string) {
	if len(updates) == 0 {
		return
	}
	keys := make([]string, 0, len(updates))
	for k := range updates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h.recordAudit(ctx, store.AuditEvent{
		Action:   audit.SettingsUpdate,
		Message:  "Changed settings: " + strings.Join(keys, ", "),
		MetaJSON: audit.Meta(map[string]any{"keys": keys}),
	})
}

// validateOrchestratorConfig applies config validation plus the orchestrator's own
// provider check (config cannot import orchestrator, so both run here).
func validateOrchestratorConfig(c config.OrchestratorConfig) error {
	if err := c.Validate(); err != nil {
		return err
	}
	return orchestrator.ValidateProvider(c.Provider)
}

// serverControlPlane is the MCP backend used by the controller's /mcp endpoint and by
// Orchestrator chats: the FleetService with MCP-initiated actions attributed to the
// caller. Every authenticated /mcp caller gets the same tools; MCP credentials are
// confined to /mcp (they never reach REST), and no MCP tool changes settings.
type serverControlPlane struct {
	*FleetService
}

// SteerTask and CancelTask attribute MCP-initiated control actions to the calling MCP
// credential (or "mcp" when there is none) in the audit log.
func (b serverControlPlane) SteerTask(ctx context.Context, taskID, inputText string, appendNewline bool) (fleetapi.ActionResult, error) {
	return b.FleetService.SteerTask(audit.WithDefaultActor(ctx, string(audit.SourceMCP), audit.SourceMCP), taskID, inputText, appendNewline)
}

func (b serverControlPlane) CancelTask(ctx context.Context, taskID string) (fleetapi.ActionResult, error) {
	return b.FleetService.CancelTask(audit.WithDefaultActor(ctx, string(audit.SourceMCP), audit.SourceMCP), taskID)
}

// writeSettingsError maps applySettings errors to HTTP statuses.
func writeSettingsError(w http.ResponseWriter, err error) {
	var inv errInvalidSettings
	switch {
	case errors.As(err, &inv):
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

// effectiveModel is the API-key backend's configured model. There is no built-in
// default: agent chats take models from capabilities, and the optional API-key
// backend needs an explicit llm_model.
func effectiveModel(c config.OrchestratorConfig) string {
	return strings.TrimSpace(c.Model)
}
