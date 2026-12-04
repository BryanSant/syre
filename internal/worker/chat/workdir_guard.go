package chat

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// Hard-stop safety-valve reasons returned by EvaluateWorkdirPermission and stamped
// onto escalated permission elicitations so Auto-mode countdown timers never
// auto-approve them.
const (
	HardStopOutsideWorkspace   = "path outside workspace root"
	HardStopDestructiveRoot    = "destructive operation on workspace root"
	HardStopPrivileged         = "privileged or system-destructive command"
	HardStopProtectedForcePush = "force push to protected branch"
)

// WorkspaceRootConfig holds a machine's locally known workspace root candidates
// used by ResolveSessionWorkspaceRoots to compute the safe Auto-mode boundary on
// that host.
type WorkspaceRootConfig struct {
	// WorkdirRoot is the machine's managed ticket workdir base (e.g. ~/src).
	// Managed runs under <WorkdirRoot>/.syre/... allow WorkdirRoot.
	WorkdirRoot string
	// ConfiguredRoots are explicitly configured per-machine workspace roots
	// (MachinePolicy.WorkspaceRoots, syred AllowedRoots, CheckoutRoots), checked
	// in priority order before ProbedRoots.
	ConfiguredRoots []string
	// ProbedRoots are locally probed workspace roots on this host (e.g. ~/Projects,
	// ~/src from MachineFacts.WorkspaceRoots).
	ProbedRoots []string
	// HomeDir overrides os.UserHomeDir() when non-empty (tests).
	HomeDir string
}

// WorkdirDecision is the result of evaluating a tool permission request against
// the session's resolved workspace-root sandbox boundary.
type WorkdirDecision struct {
	Allowed        bool
	HardStop       bool
	HardStopReason string
}

// pickAllowOption selects an allow option from an elicitation's options (preferring
// allow_once over allow_always). Returns "" if no allow option is present.
func pickAllowOption(opts []protocol.AgentElicitationOption) string {
	for _, kind := range []string{"allow_once", "allow_always"} {
		for _, o := range opts {
			if o.Kind == kind {
				return o.ID
			}
		}
	}
	return ""
}

// pickFullAccessAllowOption deterministically selects an allow option for Full access
// mode (preferring allow_always, then allow_once, then any non-reject allow/accept option).
func pickFullAccessAllowOption(opts []protocol.AgentElicitationOption) string {
	for _, kind := range []string{"allow_always", "allow_once"} {
		for _, o := range opts {
			if o.Kind == kind {
				return o.ID
			}
		}
	}
	for _, o := range opts {
		k := strings.ToLower(o.Kind)
		if strings.HasPrefix(k, "reject") || strings.HasPrefix(k, "deny") || k == "cancel" {
			continue
		}
		id := strings.ToLower(o.ID)
		lbl := strings.ToLower(o.Label)
		if strings.Contains(id, "allow") || strings.Contains(id, "accept") || strings.Contains(id, "approve") ||
			strings.Contains(lbl, "allow") || strings.Contains(lbl, "accept") || strings.Contains(lbl, "approve") {
			return o.ID
		}
	}
	for _, o := range opts {
		k := strings.ToLower(o.Kind)
		if !strings.HasPrefix(k, "reject") && !strings.HasPrefix(k, "deny") && k != "cancel" {
			return o.ID
		}
	}
	return ""
}

// workdirAllowOption returns an allow option ID when the permission request targets
// safe in-workspace operations (reads, edits, non-destructive shell commands inside the
// resolved workspace root), or "" to escalate to the user.
func (s *acpSession) workdirAllowOption(tc *protocol.AgentToolCall, raw jsontext.Value, opts []protocol.AgentElicitationOption) string {
	if !s.opts.AutoApproveWorkdir || protocol.NormalizeApprovalMode(s.approval) != protocol.ApprovalModeAuto {
		return ""
	}
	if !EvaluateWorkdirPermission(s.opts.Cwd, s.opts.EngineWorktrees, s.opts.EngineWorkspaceRoots, tc, raw).Allowed {
		return ""
	}
	return pickAllowOption(opts)
}

// EvaluateWorkdirPermission checks whether a permission request for tc (with optional
// rawInput JSON) stays inside the session's resolved workspace root(s) and respects
// hard-stop safety valves. It fails closed when roots are unknown, when any target
// path escapes the resolved workspace root, or when a shell command is privileged or
// destructive against a workspace root or protected branch.
func EvaluateWorkdirPermission(workdir string, worktrees []protocol.TaskWorktree, workspaceRoots []string, tc *protocol.AgentToolCall, rawInput jsontext.Value) WorkdirDecision {
	return evaluateWorkdirPermissionWithHome(workdir, worktrees, workspaceRoots, "", tc, rawInput)
}

func evaluateWorkdirPermissionWithHome(workdir string, worktrees []protocol.TaskWorktree, workspaceRoots []string, homeOverride string, tc *protocol.AgentToolCall, rawInput jsontext.Value) WorkdirDecision {
	if tc == nil {
		return WorkdirDecision{}
	}
	home := resolveHomeDir(homeOverride)
	roots := canonicalWorkdirRootsWithHome(workdir, worktrees, workspaceRoots, home)
	if len(roots) == 0 {
		return WorkdirDecision{}
	}

	kind := strings.ToLower(strings.TrimSpace(tc.Kind))
	name := strings.ToLower(strings.TrimSpace(tc.Name))

	// Never auto-approve network/web fetch tools as "in-workspace".
	// (Not a hard-stop safety valve — escalates normally.)
	if kind == "fetch" || name == "webfetch" || name == "websearch" {
		return WorkdirDecision{}
	}

	fields := extractToolInputMap(rawInput, tc.Input)

	// Gather all file/directory paths referenced by the tool call.
	var paths []string
	paths = append(paths, tc.Paths...)
	for _, key := range []string{
		"path", "file_path", "filePath", "target_path", "targetPath",
		"TargetFile", "AbsolutePath", "DirectoryPath", "SearchPath",
		"notebook_path", "cwd", "Cwd", "workdir", "working_directory",
	} {
		if v := mapStringFold(fields, key); v != "" {
			paths = append(paths, v)
		}
	}

	// Determine effective cwd for resolving relative paths/commands: prefer the
	// session's actual workdir (not the broader workspace root) so relative paths
	// like `build/` or `../sibling-wt` resolve accurately.
	sessionCwd := canonicalSinglePath(expandHomePath(workdir, home))
	effectiveCwd := sessionCwd
	if effectiveCwd == "" || !pathInAnyRoot(effectiveCwd, roots) {
		effectiveCwd = roots[0]
	}
	if subCwd := firstNonEmptyMapString(fields, "cwd", "Cwd", "workdir", "working_directory"); subCwd != "" {
		resolved, ok := resolvePathInRootsWithHome(subCwd, effectiveCwd, roots, home)
		if !ok {
			return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
		}
		effectiveCwd = resolved
	}

	// Every referenced path must stay inside the allowed roots.
	for _, p := range paths {
		if _, ok := resolvePathInRootsWithHome(p, effectiveCwd, roots, home); !ok {
			return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
		}
	}

	// Check shell commands.
	cmd := firstNonEmptyMapString(fields, "CommandLine", "command", "cmd")
	isExec := kind == "execute" || isShellToolName(name)
	if cmd == "" && isExec {
		cmd = commandFromTitle(tc.Title)
	}
	if cmd != "" {
		return evaluateWorkdirCommand(cmd, effectiveCwd, sessionCwd, roots, home)
	}
	if isExec {
		// Execute tool with no parseable command: fail closed.
		return WorkdirDecision{}
	}

	// File-mutating tools must have at least one verified in-workspace path.
	if kind == "edit" || kind == "delete" || kind == "move" || isEditToolName(name) {
		return WorkdirDecision{Allowed: len(paths) > 0}
	}

	// Read / search / think tools with no outside paths are safe in-workspace.
	if kind == "read" || kind == "search" || kind == "think" || isReadToolName(name) {
		return WorkdirDecision{Allowed: true}
	}

	// Other tools: allow only if they carried at least one verified in-workspace path.
	return WorkdirDecision{Allowed: len(paths) > 0}
}

// allowInWorkdir reports whether a permission request for tc (with optional rawInput JSON)
// stays inside the resolved workspace roots and respects hard-stop safety valves.
func allowInWorkdir(workdir string, worktrees []protocol.TaskWorktree, workspaceRoots []string, tc *protocol.AgentToolCall, rawInput jsontext.Value) bool {
	return EvaluateWorkdirPermission(workdir, worktrees, workspaceRoots, tc, rawInput).Allowed
}

func isShellToolName(name string) bool {
	switch name {
	case "bash", "powershell", "shell", "run_command", "execute_command", "terminal", "exec":
		return true
	}
	return strings.Contains(name, "shell") || strings.Contains(name, "terminal") || strings.Contains(name, "run_command")
}

func isEditToolName(name string) bool {
	switch name {
	case "edit", "write", "multiedit", "notebookedit", "write_file", "edit_file", "replace_file_content", "multi_replace_file_content", "write_to_file", "delete_file":
		return true
	}
	return strings.Contains(name, "write") || strings.Contains(name, "edit") || strings.Contains(name, "delete")
}

func isReadToolName(name string) bool {
	switch name {
	case "read", "read_file", "view_file", "glob", "grep", "grep_search", "find_by_name", "list_dir", "list_files":
		return true
	}
	return strings.Contains(name, "read") || strings.Contains(name, "search") || strings.Contains(name, "list") || strings.Contains(name, "view")
}

func commandFromTitle(title string) string {
	t := strings.TrimSpace(title)
	for _, prefix := range []string{"Run: ", "Run ", "Execute: ", "Execute ", "Bash: ", "Shell: "} {
		if strings.HasPrefix(t, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(t, prefix))
		}
	}
	return ""
}

// ResolveSessionWorkspaceRoots resolves the safe Auto-mode workspace-root boundary
// locally on this machine for a session running in cwd:
//   - Managed Autopilot runs (<workdirRoot>/.syre/...): allows workdirRoot.
//   - Interactive / checkout sessions: allows whichever local workspace root on THIS
//     machine contains cwd (configured roots first, else locally probed roots).
//   - Safety guard: NEVER promotes $HOME, /, an ancestor of $HOME, or a drive root
//     (e.g. C:\) to a workspace root. If no safe workspace root contains cwd (e.g. a
//     repo sitting directly in ~/my-repo), returns nil so the guard falls back to cwd
//     alone.
func ResolveSessionWorkspaceRoots(cwd string, worktrees []protocol.TaskWorktree, cfg WorkspaceRootConfig) []string {
	home := resolveHomeDir(cfg.HomeDir)
	cleanCwd := canonicalSinglePath(expandHomePath(cwd, home))
	if cleanCwd == "" {
		return nil
	}
	realCwd := evalExistingPrefix(cleanCwd)

	matchesCwd := func(root string) bool {
		if isWithinRoot(cleanCwd, root) {
			return true
		}
		if realCwd != "" && isWithinRoot(realCwd, root) {
			return true
		}
		if realRoot := evalExistingPrefix(root); realRoot != "" {
			if isWithinRoot(cleanCwd, realRoot) || (realCwd != "" && isWithinRoot(realCwd, realRoot)) {
				return true
			}
		}
		return false
	}

	// 1. Managed Autopilot runs under <workdirRoot>/.syre/...
	if wr := canonicalSinglePath(expandWorkspaceRootCandidate(cfg.WorkdirRoot, home)); wr != "" && !isUnsafeWorkspaceRoot(wr, home) {
		syreDir := filepath.Join(wr, ".syre")
		if matchesCwd(syreDir) {
			return []string{wr}
		}
	}
	// Also detect <base>/.syre/tickets/<sid> lexically if WorkdirRoot wasn't explicitly populated.
	if base := managedSyreBaseDir(cleanCwd); base != "" && !isUnsafeWorkspaceRoot(base, home) {
		return []string{base}
	}

	// 2. Interactive / checkout sessions: configured roots first, then locally probed roots.
	pickBest := func(candidates []string) string {
		best := ""
		for _, raw := range candidates {
			cand := canonicalSinglePath(expandWorkspaceRootCandidate(raw, home))
			if cand == "" || isUnsafeWorkspaceRoot(cand, home) {
				continue
			}
			if !matchesCwd(cand) {
				continue
			}
			// Prefer the most specific (deepest) matching workspace root.
			if best == "" || len(cand) > len(best) {
				best = cand
			}
		}
		return best
	}

	if best := pickBest(cfg.ConfiguredRoots); best != "" {
		return []string{best}
	}
	if best := pickBest(cfg.ProbedRoots); best != "" {
		return []string{best}
	}
	return nil
}

// managedSyreBaseDir returns <base> when p sits inside <base>/.syre/tickets/...
// (or <base>/.syre/clones/...), otherwise "".
func managedSyreBaseDir(p string) string {
	slash := filepath.ToSlash(filepath.Clean(p))
	for _, marker := range []string{"/.syre/tickets/", "/.syre/clones/"} {
		if idx := strings.Index(strings.ToLower(slash), marker); idx > 0 {
			return filepath.Clean(filepath.FromSlash(slash[:idx]))
		}
	}
	return ""
}

func resolveHomeDir(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return canonicalSinglePath(s)
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return canonicalSinglePath(h)
	}
	return ""
}

func expandHomePath(p, home string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home == "" {
			return ""
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

// expandWorkspaceRootCandidate expands "~", "~/...", or home-relative paths (such as
// "Projects" or "Documents/GitHub" from MachineFacts.WorkspaceRoots) against home.
func expandWorkspaceRootCandidate(raw, home string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if s == "~" || strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`) {
		return expandHomePath(s, home)
	}
	if isAbsAnyOS(s) {
		return s
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, filepath.FromSlash(s))
}

func canonicalSinglePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if isAbsAnyOS(p) {
		return filepath.Clean(p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// IsUnsafeWorkspaceRoot reports whether p is too broad to ever serve as an auto-approve
// workspace root ($HOME, any ancestor of $HOME, /, or a Windows drive root like C:\).
func IsUnsafeWorkspaceRoot(p string) bool {
	home := resolveHomeDir("")
	return isUnsafeWorkspaceRoot(expandHomePath(p, home), home)
}

func isUnsafeWorkspaceRoot(p, home string) bool {
	s := strings.TrimSpace(p)
	if s == "" || s == "~" || s == "." || s == ".." {
		return true
	}
	norm := strings.ReplaceAll(s, "\\", "/")
	trimmed := strings.TrimRight(norm, "/")
	if trimmed == "" || trimmed == "~" || trimmed == "." || trimmed == ".." {
		return true
	}
	// Windows drive root: C:, C:\, C:/
	if isDriveRoot(trimmed) {
		return true
	}
	clean := filepath.Clean(s)
	if filepath.Dir(clean) == clean {
		return true
	}
	if home != "" {
		cleanHome := filepath.Clean(home)
		// Reject $HOME itself and any ancestor of $HOME (e.g. /Users, /home, C:\Users).
		if isWithinRoot(cleanHome, clean) {
			return true
		}
		if realHome := evalExistingPrefix(cleanHome); realHome != "" {
			if isWithinRoot(realHome, clean) {
				return true
			}
			if realCand := evalExistingPrefix(clean); realCand != "" && isWithinRoot(realHome, realCand) {
				return true
			}
		}
	}
	return false
}

func isDriveRoot(trimmedSlashPath string) bool {
	return len(trimmedSlashPath) == 2 &&
		((trimmedSlashPath[0] >= 'A' && trimmedSlashPath[0] <= 'Z') || (trimmedSlashPath[0] >= 'a' && trimmedSlashPath[0] <= 'z')) &&
		trimmedSlashPath[1] == ':'
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func canonicalWorkdirRoots(workdir string, worktrees []protocol.TaskWorktree, workspaceRoots []string) []string {
	return canonicalWorkdirRootsWithHome(workdir, worktrees, workspaceRoots, resolveHomeDir(""))
}

func canonicalWorkdirRootsWithHome(workdir string, worktrees []protocol.TaskWorktree, workspaceRoots []string, home string) []string {
	var raw []string
	for _, r := range workspaceRoots {
		if expanded := expandWorkspaceRootCandidate(r, home); expanded != "" && !isUnsafeWorkspaceRoot(expanded, home) {
			raw = append(raw, expanded)
		}
	}
	if len(raw) == 0 {
		if expanded := expandHomePath(workdir, home); expanded != "" && !isUnsafeWorkspaceRoot(expanded, home) {
			raw = append(raw, expanded)
		}
	} else if expanded := expandHomePath(workdir, home); expanded != "" && !isUnsafeWorkspaceRoot(expanded, home) {
		// Ensure workdir itself is covered if it isn't already inside a workspace root.
		cleanWd := canonicalSinglePath(expanded)
		if !pathInAnyRoot(cleanWd, raw) {
			raw = append(raw, cleanWd)
		}
	}
	for _, wt := range worktrees {
		if expanded := expandHomePath(wt.WorktreePath, home); expanded != "" && !isUnsafeWorkspaceRoot(expanded, home) {
			raw = append(raw, expanded)
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		abs := canonicalSinglePath(p)
		if abs == "" || isUnsafeWorkspaceRoot(abs, home) {
			return
		}
		key := abs
		if runtime.GOOS == "windows" {
			key = strings.ToLower(abs)
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, abs)
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			real = filepath.Clean(real)
			if !isUnsafeWorkspaceRoot(real, home) {
				rkey := real
				if runtime.GOOS == "windows" {
					rkey = strings.ToLower(real)
				}
				if !seen[rkey] {
					seen[rkey] = true
					out = append(out, real)
				}
			}
		}
	}
	for _, r := range raw {
		add(r)
	}
	return out
}

func extractToolInputMap(raw jsontext.Value, fallback string) map[string]any {
	out := map[string]any{}
	parseInto := func(data []byte) {
		if len(data) == 0 {
			return
		}
		var m map[string]any
		if unmarshal(data, &m) != nil || len(m) == 0 {
			return
		}
		// ACP permission payloads nest tool input under "rawInput".
		if nested, ok := m["rawInput"].(map[string]any); ok {
			for k, v := range nested {
				if _, exists := out[k]; !exists {
					out[k] = v
				}
			}
		}
		for k, v := range m {
			if k == "rawInput" {
				continue
			}
			if _, exists := out[k]; !exists {
				out[k] = v
			}
		}
	}
	parseInto(raw)
	if fallback != "" {
		parseInto([]byte(fallback))
	}
	return out
}

func mapStringFold(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func firstNonEmptyMapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := mapStringFold(m, k); v != "" {
			return v
		}
	}
	return ""
}

// resolvePathInRoots resolves p against baseDir and reports whether it lies inside at
// least one root (also resolving symlinks on the longest existing prefix).
func resolvePathInRoots(p, baseDir string, roots []string) (string, bool) {
	return resolvePathInRootsWithHome(p, baseDir, roots, resolveHomeDir(""))
}

func resolvePathInRootsWithHome(p, baseDir string, roots []string, home string) (string, bool) {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, `"'`)
	if p == "" {
		return baseDir, true
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home == "" {
			return "", false
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	var full string
	if isAbsAnyOS(p) {
		full = filepath.Clean(p)
	} else {
		full = filepath.Clean(filepath.Join(baseDir, p))
	}
	if !pathInAnyRoot(full, roots) {
		return "", false
	}
	// Resolve symlinks on the deepest existing ancestor so a symlink escaping the
	// workspace root cannot bypass the lexical check.
	if resolved := evalExistingPrefix(full); resolved != "" && !pathInAnyRoot(resolved, roots) {
		return "", false
	}
	return full, true
}

func evalExistingPrefix(p string) string {
	cur := filepath.Clean(p)
	var tail []string
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{real}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

func pathInAnyRoot(candidate string, roots []string) bool {
	for _, r := range roots {
		if isWithinRoot(candidate, r) {
			return true
		}
	}
	return false
}

func isWithinRoot(candidate, root string) bool {
	if candidate == "" || root == "" {
		return false
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

func isStrictlyWithinAnyRoot(candidate string, roots []string) bool {
	for _, r := range roots {
		rel, err := filepath.Rel(r, candidate)
		if err != nil {
			continue
		}
		if rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func isAbsAnyOS(p string) bool {
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
		return true
	}
	// Windows drive path e.g. C:\ or C:/
	if len(p) >= 3 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	return false
}

// evaluateWorkdirCommand checks a shell command string for hard-stop destructive/privileged
// operations and paths escaping roots.
func evaluateWorkdirCommand(cmd, curDir, sessionCwd string, roots []string, home string) WorkdirDecision {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return WorkdirDecision{}
	}
	// Reject fork bombs and raw backtick / subshell elevation patterns that are obviously dangerous.
	if strings.Contains(cmd, ":(){") {
		return WorkdirDecision{HardStop: true, HardStopReason: HardStopPrivileged}
	}

	segments := splitShellSegments(cmd)
	if len(segments) == 0 {
		return WorkdirDecision{}
	}

	dir := curDir
	for _, seg := range segments {
		tokens := tokenizeShellSegment(seg)
		if len(tokens) == 0 {
			continue
		}
		// Skip leading env assignments (e.g. GOOS=windows go vet ./...).
		idx := 0
		for idx < len(tokens) && isEnvAssign(tokens[idx]) {
			if _, val, ok := strings.Cut(tokens[idx], "="); ok {
				if looksLikePathToken(val) {
					if _, ok := resolvePathInRootsWithHome(val, dir, roots, home); !ok {
						return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
					}
				}
			}
			idx++
		}
		if idx >= len(tokens) {
			continue
		}
		cmdTok := tokens[idx]
		cmdName := strings.ToLower(filepath.Base(cmdTok))
		args := tokens[idx+1:]

		switch cmdName {
		case "sudo", "su", "doas", "pkexec", "gsudo", "runas", "mkfs", "dd", "shutdown", "reboot", "halt", "poweroff":
			return WorkdirDecision{HardStop: true, HardStopReason: HardStopPrivileged}
		case "cd":
			if len(args) == 0 {
				// Bare `cd` jumps to $HOME, outside workspace root.
				return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
			}
			target := args[0]
			if target == "-" {
				return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
			}
			nextDir, ok := resolvePathInRootsWithHome(target, dir, roots, home)
			if !ok {
				return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
			}
			dir = nextDir
			continue
		case "git":
			if dec := evaluateGitCommand(args, dir, roots, home); !dec.Allowed {
				return dec
			}
		case "rm", "rmdir", "rd", "remove-item", "ri":
			if dec := evaluateRmCommand(cmdName, args, dir, sessionCwd, roots, home); !dec.Allowed {
				return dec
			}
		}

		// Inspect all argument tokens (and redirections) for paths escaping roots.
		for _, tok := range args {
			if !isSafeCommandArg(tok, dir, roots, home) {
				return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
			}
		}
	}
	return WorkdirDecision{Allowed: true}
}

func evaluateGitCommand(args []string, dir string, roots []string, home string) WorkdirDecision {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-C" && i+1 < len(args) {
			if _, ok := resolvePathInRootsWithHome(args[i+1], dir, roots, home); !ok {
				return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
			}
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-C") && len(a) > 2 {
			if _, ok := resolvePathInRootsWithHome(a[2:], dir, roots, home); !ok {
				return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return WorkdirDecision{Allowed: true}
	}
	sub := strings.ToLower(args[i])
	if sub != "push" {
		return WorkdirDecision{Allowed: true}
	}
	rest := args[i+1:]
	force := false
	var positional []string
	for _, a := range rest {
		switch {
		case a == "-f", a == "--force", a == "--force-with-lease", strings.HasPrefix(a, "--force-with-lease="):
			force = true
		case strings.HasPrefix(a, "-"):
			// Combined short flags like -fu
			if !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f') {
				force = true
			}
		default:
			positional = append(positional, a)
			if strings.HasPrefix(a, "+") {
				force = true
			}
		}
	}
	if !force {
		return WorkdirDecision{Allowed: true}
	}
	// Force push with no explicit refspec (e.g. `git push --force` or `git push -f origin`)
	// could target a protected branch: hard-stop.
	if len(positional) < 2 {
		return WorkdirDecision{HardStop: true, HardStopReason: HardStopProtectedForcePush}
	}
	for _, ref := range positional[1:] {
		if isProtectedBranchRef(ref) {
			return WorkdirDecision{HardStop: true, HardStopReason: HardStopProtectedForcePush}
		}
	}
	return WorkdirDecision{Allowed: true}
}

func isProtectedBranchRef(ref string) bool {
	ref = strings.TrimPrefix(ref, "+")
	if _, dst, ok := strings.Cut(ref, ":"); ok {
		ref = dst
	}
	ref = strings.TrimPrefix(ref, "refs/heads/")
	ref = strings.ToLower(strings.TrimSpace(ref))
	switch ref {
	case "", "main", "master", "release", "production", "prod":
		return true
	}
	return strings.HasPrefix(ref, "release/")
}

func evaluateRmCommand(cmdName string, args []string, dir, sessionCwd string, roots []string, home string) WorkdirDecision {
	recursive := cmdName == "rmdir" || cmdName == "rd"
	var targets []string
	endFlags := false
	for _, a := range args {
		if !endFlags && a == "--" {
			endFlags = true
			continue
		}
		low := strings.ToLower(a)
		if !endFlags && strings.HasPrefix(a, "-") && len(a) > 1 {
			if low == "--recursive" || low == "-recurse" || low == "-r" ||
				(!strings.HasPrefix(a, "--") && cmdName == "rm" && (strings.ContainsRune(a[1:], 'r') || strings.ContainsRune(a[1:], 'R'))) {
				recursive = true
			}
			continue
		}
		if !endFlags && (cmdName == "rmdir" || cmdName == "rd") && strings.HasPrefix(a, "/") && len(a) == 2 {
			// Windows cmd flags like /s /q
			if low == "/s" {
				recursive = true
			}
			continue
		}
		targets = append(targets, a)
	}
	for _, target := range targets {
		resolved, ok := resolvePathInRootsWithHome(target, dir, roots, home)
		if !ok {
			return WorkdirDecision{HardStop: true, HardStopReason: HardStopOutsideWorkspace}
		}
		// Never allow destructive removal of any workspace root itself or the session's own cwd.
		if !isStrictlyWithinAnyRoot(resolved, roots) || (recursive && samePath(resolved, sessionCwd)) {
			return WorkdirDecision{HardStop: true, HardStopReason: HardStopDestructiveRoot}
		}
		// Even without -r, never allow removing a workspace root itself.
		for _, r := range roots {
			if samePath(resolved, r) {
				return WorkdirDecision{HardStop: true, HardStopReason: HardStopDestructiveRoot}
			}
		}
	}
	return WorkdirDecision{Allowed: true}
}

func isSafeCommandArg(tok, dir string, roots []string, home string) bool {
	// Strip shell redirection prefixes like >, >>, 2>, 2>>, <, &>.
	t := strings.TrimSpace(tok)
	for _, pfx := range []string{"2>>", "&>>", ">>", "2>", "&>", ">", "<"} {
		if strings.HasPrefix(t, pfx) {
			t = strings.TrimSpace(strings.TrimPrefix(t, pfx))
			break
		}
	}
	if t == "" {
		return true
	}
	// Check flag=value forms (e.g. --output=/etc/passwd).
	if strings.HasPrefix(t, "-") {
		if _, val, ok := strings.Cut(t, "="); ok && looksLikePathToken(val) {
			_, ok := resolvePathInRootsWithHome(val, dir, roots, home)
			return ok
		}
		return true
	}
	if !looksLikePathToken(t) {
		return true
	}
	_, ok := resolvePathInRootsWithHome(t, dir, roots, home)
	return ok
}

func looksLikePathToken(t string) bool {
	t = strings.Trim(strings.TrimSpace(t), `"'`)
	if t == "" {
		return false
	}
	// Allow standard null/stdio device paths.
	switch t {
	case "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/stdin":
		return false
	}
	// Ignore URLs.
	for _, scheme := range []string{"http://", "https://", "git://", "ssh://", "file://"} {
		if strings.HasPrefix(t, scheme) {
			return false
		}
	}
	if t == "~" || strings.HasPrefix(t, "~/") || strings.HasPrefix(t, `~\`) {
		return true
	}
	if isAbsAnyOS(t) {
		return true
	}
	// Parent traversal segments (`..`, `../foo`, `foo/../..`).
	for _, seg := range strings.FieldsFunc(t, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9' && i > 0) || c == '_') {
			return false
		}
	}
	return true
}

// splitShellSegments splits cmd on unquoted &&, ||, ;, |, and newlines.
func splitShellSegments(cmd string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if quote == 0 && c == '\\' {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			cur.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == ';' || c == '\n' {
			flush()
			continue
		}
		if (c == '&' || c == '|') && i+1 < len(cmd) && cmd[i+1] == c {
			flush()
			i++
			continue
		}
		if c == '|' {
			flush()
			continue
		}
		cur.WriteByte(c)
	}
	flush()
	return out
}

// tokenizeShellSegment splits one shell command segment into words, honoring quotes.
func tokenizeShellSegment(seg string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	hasToken := false
	flush := func() {
		if hasToken || cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
			hasToken = false
		}
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			hasToken = true
			continue
		}
		if quote == 0 && c == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			hasToken = true
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			hasToken = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			flush()
			continue
		}
		cur.WriteByte(c)
		hasToken = true
	}
	flush()
	return out
}
