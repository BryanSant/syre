// Package policy checks new work against a machine's policy (protocol.MachinePolicy).
// The hub runs Check before it admits work to a machine and the daemon runs it again
// before it starts the work, with the same rules, so a hub that is wrong (stale
// metrics) still cannot place work a machine's owner ruled out.
package policy

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Default idle-boost parameters (SYR-6KKCC).
const (
	DefaultAwaySharePct = 100
	DefaultAwayAfterS   = 300
)

// ShareResolution is the live resolved Syre Share state for a machine.
type ShareResolution struct {
	SharePct          int   `json:"share_pct"`
	EffectiveSharePct int   `json:"effective_share_pct"`
	BoostWhenAway     bool  `json:"boost_when_away"`
	BoostActive       bool  `json:"boost_active"`
	AwaySharePct      int   `json:"away_share_pct"`
	AwayAfterS        int   `json:"away_after_s"`
	UserIdleS         int64 `json:"user_idle_s"`
}

// ResolveShare computes the active vs. away Syre Share percentage from p and userIdleS
// (< 0 when idle duration is unknown).
func ResolveShare(p *protocol.MachinePolicy, userIdleS int64) ShareResolution {
	base := 100
	if p != nil && p.SharePct != nil {
		base = clampPct(*p.SharePct)
	}
	if p != nil && p.Role == protocol.MachineRoleControlOnly {
		base = 0
	}
	awayShare := DefaultAwaySharePct
	if p != nil && p.AwaySharePct > 0 {
		awayShare = clampPct(p.AwaySharePct)
	}
	awayAfter := DefaultAwayAfterS
	if p != nil && p.AwayAfterS > 0 {
		awayAfter = p.AwayAfterS
	}
	boostEnabled := p != nil && p.BoostWhenAway && awayShare > base && (p.Role != protocol.MachineRoleControlOnly)
	boostActive := boostEnabled && userIdleS >= 0 && userIdleS >= int64(awayAfter)
	eff := base
	if boostActive {
		eff = awayShare
	}
	return ShareResolution{
		SharePct:          base,
		EffectiveSharePct: eff,
		BoostWhenAway:     p != nil && p.BoostWhenAway,
		BoostActive:       boostActive,
		AwaySharePct:      awayShare,
		AwayAfterS:        awayAfter,
		UserIdleS:         userIdleS,
	}
}

func clampPct(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// EffectiveReserveRAMMB returns the RAM reserved on top of survivalReserveMB, combining
// explicit policy overrides with the Syre Share dial (adjusted for Boost when away).
func EffectiveReserveRAMMB(p *protocol.MachinePolicy, totalRAMMB, survivalReserveMB int, userIdleS int64) int {
	explicit := ExtraReserveMB(p)
	res := ResolveShare(p, userIdleS)
	if res.EffectiveSharePct >= 100 || totalRAMMB <= survivalReserveMB {
		return explicit
	}
	usable := totalRAMMB - max(0, survivalReserveMB)
	shareReserve := int(math.Round(float64(usable) * (1 - float64(res.EffectiveSharePct)/100.0)))
	if shareReserve > explicit {
		return shareReserve
	}
	return explicit
}

// EffectiveReserveCPU returns the cores reserved for the host/user, combining explicit
// ReserveCPU with the Syre Share dial.
func EffectiveReserveCPU(p *protocol.MachinePolicy, cpus int, userIdleS int64) float64 {
	var explicit float64
	if p != nil && p.ReserveCPU > 0 {
		explicit = p.ReserveCPU
	}
	res := ResolveShare(p, userIdleS)
	if res.EffectiveSharePct >= 100 || cpus <= 0 {
		return explicit
	}
	shareCPU := math.Round(float64(cpus)*(1-float64(res.EffectiveSharePct)/100.0)*10) / 10
	if shareCPU > explicit {
		return shareCPU
	}
	return explicit
}

// State is what Check needs to know about the machine at admission. Unknown values
// are negative (load average, RAM) or zero (CPUs): rules that need them don't apply.
type State struct {
	Work string // protocol.Work*
	// Hosted is the managed sessions already running, the new one not included.
	Hosted int
	// LoadAvg is the 1-minute load average; CPUs the core count.
	LoadAvg float64
	CPUs    int
	// AvailRAMMB is the memory available now; SurvivalReserveMB the guardrails'.
	AvailRAMMB        int
	SurvivalReserveMB int
	Now               time.Time
	// Lifted are rules an approved break-glass override suspends for now.
	Lifted map[string]bool
	// Automatic marks work no person started now (the scheduler, the Orchestrator, an
	// agent); UserIdleS is how long since someone used the machine's keyboard or mouse
	// (< 0 unknown). An interactive machine holds automatic work while it is in use.
	Automatic bool
	UserIdleS int64
}

// InteractiveAwayS is how long the user of an interactive machine must be away before
// it takes automatic work again.
const InteractiveAwayS = 5 * 60

// Rules named in a Violation.
const (
	RuleRole        = "role"
	RuleAllowedWork = "allowed_work"
	RuleQuietHours  = "quiet_hours"
	RuleMaxSessions = "max_sessions"
	RuleMaxLoadAvg  = "max_loadavg"
	RuleReserveCPU  = "reserve_cpu"
	RuleFreeRAM     = "min_free_ram"
	RuleUserActive  = "user_active"
)

// Violation is a policy rule new work would break.
type Violation struct {
	Rule    string
	Message string
}

func (v *Violation) Error() string { return v.Message }

// Check returns the first rule the work would break, or nil.
func Check(p *protocol.MachinePolicy, st State) *Violation {
	if p == nil {
		return nil
	}
	// A rule an override lifted reports nothing: the next rule decides.
	v := func(rule, format string, args ...any) *Violation {
		if st.Lifted[rule] {
			return nil
		}
		return &Violation{Rule: rule, Message: "machine policy: " + fmt.Sprintf(format, args...)}
	}
	return check(p, st, v)
}

// Rules lists every rule name Check can report (what an override may lift).
var Rules = []string{RuleRole, RuleAllowedWork, RuleQuietHours, RuleMaxSessions, RuleMaxLoadAvg, RuleReserveCPU, RuleFreeRAM, RuleUserActive}

func check(p *protocol.MachinePolicy, st State, v func(rule, format string, args ...any) *Violation) *Violation {
	if p.Role == protocol.MachineRoleControlOnly {
		if vi := v(RuleRole, "this machine is control-only and runs no work"); vi != nil {
			return vi
		}
	}
	// A serving machine runs deployed services next to nothing else: no override lifts
	// this, so an agent can never share a production host (docs/design/factory.md).
	if p.Role == protocol.MachineRoleServing && st.Work != protocol.WorkDeploy {
		what := "agent or pipeline"
		if st.Work != "" {
			what = st.Work
		}
		return &Violation{Rule: RuleRole, Message: "machine policy: this machine is serving: it takes deploys and runs their checks, never " + what + " work"}
	}
	if p.Role == protocol.MachineRoleInteractive && st.Automatic && st.UserIdleS >= 0 && st.UserIdleS < InteractiveAwayS {
		if vi := v(RuleUserActive, "someone is using this machine (last input %ds ago): automatic work waits until they have been away %d minutes",
			st.UserIdleS, InteractiveAwayS/60); vi != nil {
			return vi
		}
	}
	allowed := AllowedWork(p)
	if p.Role == protocol.MachineRoleControlOnly && len(p.AllowedWork) == 0 {
		// Reached only when an override lifted the role rule: the machine runs as
		// dedicated for the override's duration.
		allowed = DefaultAllowedWork(protocol.MachineRoleDedicated)
	}
	if st.Work != "" && !slices.Contains(allowed, st.Work) {
		if vi := v(RuleAllowedWork, "this machine runs only %s work, not %s", strings.Join(allowed, ", "), st.Work); vi != nil {
			return vi
		}
	}
	if w, ok := InQuietHours(p, st.Now); ok {
		if vi := v(RuleQuietHours, "quiet hours (%s to %s %s): no new work", w.Start, w.End, p.TimeZone); vi != nil {
			return vi
		}
	}
	if p.MaxSessions > 0 && st.Hosted >= p.MaxSessions {
		if vi := v(RuleMaxSessions, "at most %d sessions at once (%d running)", p.MaxSessions, st.Hosted); vi != nil {
			return vi
		}
	}
	lim := resourceLimits(p, st)
	if lim.MaxLoadAvg > 0 && st.LoadAvg > lim.MaxLoadAvg {
		if vi := v(RuleMaxLoadAvg, "load average %.1f is above %.1f", st.LoadAvg, lim.MaxLoadAvg); vi != nil {
			return vi
		}
	}
	if lim.ReservedCPU > 0 && st.LoadAvg >= 0 && st.LoadAvg > lim.LoadAvgCeiling {
		if vi := v(RuleReserveCPU, "load average %.1f leaves less than %g of %d cores for the user", st.LoadAvg, lim.ReservedCPU, st.CPUs); vi != nil {
			return vi
		}
	}
	if lim.RAMFloorMB > 0 && st.AvailRAMMB >= 0 && st.AvailRAMMB < lim.RAMFloorMB {
		if vi := v(RuleFreeRAM, "%d MB available, below the %d MB kept free (%d survival reserve + %d policy)",
			st.AvailRAMMB, lim.RAMFloorMB, st.SurvivalReserveMB, lim.RAMFloorMB-st.SurvivalReserveMB); vi != nil {
			return vi
		}
	}
	return nil
}

// ResourceLimits are the numeric limits Check holds new work at, with the rules an
// override lifted (State.Lifted) left out. Zero means no such rule. The machine meters
// draw them (controller/machine_meters.go), so what they show is what Check enforces.
type ResourceLimits struct {
	// MaxLoadAvg (RuleMaxLoadAvg): new work waits while the load average is above it.
	MaxLoadAvg float64
	// ReservedCPU (RuleReserveCPU) is the cores kept for the user: new work waits while
	// the load average is above LoadAvgCeiling, the core count less them.
	ReservedCPU    float64
	LoadAvgCeiling float64
	// RAMFloorMB (RuleFreeRAM) is the survival reserve plus the policy's min free and
	// reserved RAM: new work waits while available memory is below it.
	RAMFloorMB int
}

// Limits are the numeric limits Check holds new work at on a machine in st.
func Limits(p *protocol.MachinePolicy, st State) ResourceLimits {
	if p == nil {
		return ResourceLimits{}
	}
	return resourceLimits(p, st)
}

func resourceLimits(p *protocol.MachinePolicy, st State) ResourceLimits {
	var lim ResourceLimits
	if p.MaxLoadAvg > 0 && !st.Lifted[RuleMaxLoadAvg] {
		lim.MaxLoadAvg = p.MaxLoadAvg
	}
	if p.ReserveCPU > 0 && st.CPUs > 0 && !st.Lifted[RuleReserveCPU] {
		lim.ReservedCPU = p.ReserveCPU
		lim.LoadAvgCeiling = float64(st.CPUs) - p.ReserveCPU
	}
	if keep := p.MinFreeRAMMB + p.ReserveRAMMB; keep > 0 && !st.Lifted[RuleFreeRAM] {
		lim.RAMFloorMB = st.SurvivalReserveMB + keep
	}
	return lim
}

// DefaultAllowedWork is the work a machine in role runs when its policy lists none:
//
//   - dedicated (or no role): everything, including pipeline runs and deploys (a staging
//     environment may target a dedicated machine);
//   - interactive: agent work and pipeline runs, but no deploys unless the user lists
//     deploy in allowed_work;
//   - serving: deploys only (the role rule refuses anything else whatever the list says);
//   - control_only: nothing.
func DefaultAllowedWork(role string) []string {
	switch role {
	case protocol.MachineRoleControlOnly:
		return nil
	case protocol.MachineRoleServing:
		return []string{protocol.WorkDeploy}
	case protocol.MachineRoleInteractive:
		return []string{protocol.WorkChat, protocol.WorkTask, protocol.WorkIssue, protocol.WorkPipeline}
	default:
		return slices.Clone(protocol.WorkClasses)
	}
}

// AllowedWork is the work classes p lets the machine run: its explicit allowed_work,
// else its role's defaults.
func AllowedWork(p *protocol.MachinePolicy) []string {
	if p == nil {
		return DefaultAllowedWork("")
	}
	if len(p.AllowedWork) > 0 {
		return p.AllowedWork
	}
	return DefaultAllowedWork(p.Role)
}

// ExtraReserveMB is the memory the policy keeps free on top of the survival reserve:
// the guardrails' watchdog trips at survival reserve + this.
func ExtraReserveMB(p *protocol.MachinePolicy) int {
	if p == nil {
		return 0
	}
	return max(0, p.MinFreeRAMMB) + max(0, p.ReserveRAMMB)
}

var dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// InQuietHours reports the quiet window now falls in, if any.
func InQuietHours(p *protocol.MachinePolicy, now time.Time) (protocol.QuietWindow, bool) {
	if p == nil || len(p.QuietHours) == 0 || now.IsZero() {
		return protocol.QuietWindow{}, false
	}
	loc, err := time.LoadLocation(p.TimeZone)
	if err != nil || p.TimeZone == "" {
		return protocol.QuietWindow{}, false // Validate refuses this; never guess a zone
	}
	t := now.In(loc)
	mins := t.Hour()*60 + t.Minute()
	for _, w := range p.QuietHours {
		start, err1 := clock(w.Start)
		end, err2 := clock(w.End)
		if err1 != nil || err2 != nil || start == end {
			continue
		}
		// The day the window that covers now started on.
		startDay := t.Weekday()
		var in bool
		if start < end {
			in = mins >= start && mins < end
		} else { // past midnight
			switch {
			case mins >= start:
				in = true
			case mins < end:
				in = true
				startDay = (startDay + 6) % 7
			}
		}
		if in && (len(w.Days) == 0 || slices.Contains(w.Days, dayNames[startDay])) {
			return w, true
		}
	}
	return protocol.QuietWindow{}, false
}

func clock(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q is not a time of day (HH:MM)", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// Validate reports what is wrong with a policy a user is about to save.
func Validate(p *protocol.MachinePolicy) error {
	if p == nil {
		return nil
	}
	switch p.Role {
	case "", protocol.MachineRoleDedicated, protocol.MachineRoleInteractive, protocol.MachineRoleServing, protocol.MachineRoleControlOnly:
	default:
		return fmt.Errorf("role %q: use dedicated, interactive, serving or control_only", p.Role)
	}
	if p.MaxSessions < 0 || p.MaxLoadAvg < 0 || p.ReserveCPU < 0 || p.MinFreeRAMMB < 0 || p.ReserveRAMMB < 0 {
		return fmt.Errorf("limits cannot be negative")
	}
	if p.SharePct != nil && (*p.SharePct < 0 || *p.SharePct > 100) {
		return fmt.Errorf("share_pct %d: must be between 0 and 100", *p.SharePct)
	}
	if p.AwaySharePct < 0 || p.AwaySharePct > 100 {
		return fmt.Errorf("away_share_pct %d: must be between 0 and 100", p.AwaySharePct)
	}
	if p.AwayAfterS < 0 {
		return fmt.Errorf("away_after_s cannot be negative")
	}
	if !p.Admission.Valid() {
		return fmt.Errorf("admission %q: use %s or %s", p.Admission, protocol.AdmissionMeasured, protocol.AdmissionLimits)
	}
	for _, w := range p.AllowedWork {
		if !slices.Contains(protocol.WorkClasses, w) {
			return fmt.Errorf("work class %q: use %s", w, strings.Join(protocol.WorkClasses, ", "))
		}
		if p.Role == protocol.MachineRoleServing && w != protocol.WorkDeploy {
			return fmt.Errorf("work class %q: a serving machine takes deploys only", w)
		}
	}
	if len(p.QuietHours) > 0 {
		if p.TimeZone == "" {
			return fmt.Errorf("quiet hours need a time zone (e.g. America/Denver)")
		}
		if _, err := time.LoadLocation(p.TimeZone); err != nil {
			return fmt.Errorf("time zone %q: %w", p.TimeZone, err)
		}
	}
	for _, w := range p.QuietHours {
		start, err := clock(w.Start)
		if err != nil {
			return err
		}
		end, err := clock(w.End)
		if err != nil {
			return err
		}
		if start == end {
			return fmt.Errorf("quiet window %s-%s is empty", w.Start, w.End)
		}
		for _, d := range w.Days {
			if !slices.Contains(dayNames, d) {
				return fmt.Errorf("day %q: use mon, tue, wed, thu, fri, sat or sun", d)
			}
		}
	}
	for _, root := range p.WorkspaceRoots {
		if err := ValidateWorkspaceRoot(root); err != nil {
			return err
		}
	}
	if err := p.AgentUpdatePin.Validate(); err != nil {
		return fmt.Errorf("agent_update_pin: %w", err)
	}
	return nil
}

// ValidateWorkspaceRoot rejects empty, traversal, $HOME, filesystem root, and drive-root
// paths so a machine policy can never widen the sandbox guard to the entire home or disk.
func ValidateWorkspaceRoot(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("workspace root cannot be empty")
	}
	norm := strings.ReplaceAll(s, "\\", "/")
	trimmed := strings.TrimRight(norm, "/")
	if trimmed == "" || trimmed == "~" || trimmed == "." || trimmed == ".." {
		return fmt.Errorf("workspace root %q is too broad; specify a workspace directory (e.g. ~/Projects, ~/src, or D:\\code)", raw)
	}
	// Reject Windows drive roots such as "C:", "C:\", "C:/".
	if len(trimmed) == 2 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) && trimmed[1] == ':' {
		return fmt.Errorf("workspace root %q cannot be a drive root", raw)
	}
	// Reject parent-traversal segments.
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return fmt.Errorf("workspace root %q cannot contain '..'", raw)
		}
	}
	return nil
}
