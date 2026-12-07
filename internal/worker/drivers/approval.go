package drivers

import (
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// Approval modes and effort for PTY tasks.
//
// LaunchOptions.ApprovalMode is one of Syre's four canonical approval mode IDs
// ("plan", "ask", "auto", "full-access"). When it is set it replaces the approval flags
// that PermissionMode would add (--dangerously-skip-permissions and friends);
// PermissionMode still decides sandboxing. Unknown modes are ignored (PermissionMode
// behaviour applies), and full-access is refused by sandboxed workers (see
// ApprovalModeFullAccess).

var flagValueRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

// flagValue returns v when it is a safe single flag value, else "".
func flagValue(v string) string {
	v = strings.TrimSpace(v)
	if !flagValueRe.MatchString(v) {
		return ""
	}
	return v
}

// ApprovalModeFullAccess reports whether mode gives the agent full access (never asks),
// which sandboxed workers refuse.
func ApprovalModeFullAccess(_ string, mode protocol.ApprovalMode) bool {
	return protocol.IsFullAccessApproval(mode)
}

// permissionModeFlag returns the claude/grok --permission-mode value for a canonical
// Syre approval mode ("" = unknown/none).
func permissionModeFlag(mode protocol.ApprovalMode) string {
	norm, ok := protocol.KnownApprovalMode(string(mode))
	if !ok {
		return ""
	}
	switch norm {
	case protocol.ApprovalModePlan:
		return "plan"
	case protocol.ApprovalModeAsk:
		return "default"
	case protocol.ApprovalModeAuto:
		return "auto"
	case protocol.ApprovalModeFullAccess:
		return "bypassPermissions"
	default:
		return ""
	}
}

// codexApproval maps a canonical Syre approval mode to codex's approval policy and
// sandbox; bypass means --dangerously-bypass-approvals-and-sandbox. ok is false for
// unknown modes.
func codexApproval(mode protocol.ApprovalMode) (policy, sandbox string, bypass, ok bool) {
	norm, known := protocol.KnownApprovalMode(string(mode))
	if !known {
		return "", "", false, false
	}
	switch norm {
	case protocol.ApprovalModePlan:
		return "on-request", "read-only", false, true
	case protocol.ApprovalModeAsk:
		return "untrusted", "workspace-write", false, true
	case protocol.ApprovalModeAuto:
		return "on-request", "workspace-write", false, true
	case protocol.ApprovalModeFullAccess:
		return "", "", true, true
	}
	return "", "", false, false
}
