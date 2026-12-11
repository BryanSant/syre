// Package tokenbudget centralizes token estimation and CI token-budget limits
// from docs/design/autopilot.md ("Token budgets as tests").
package tokenbudget

// Hard token budgets enforced in CI.
const (
	Packet        = 300
	Digest        = 250
	Pulse         = 120
	ToolSchemas   = 2700 // fleet_exec (about 420) joined at 2230
	FleetStatus20 = 400
)

// Estimate returns a deterministic ceiling(len(s)/4) token approximation.
func Estimate(s string) int {
	if len(s) == 0 {
		return 0
	}
	return (len(s) + 3) / 4
}
