package protocol

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/textutil"
)

const (
	// MaxElicitationTextChars caps readable elicitation text stored in RunDigest.Question.Text.
	MaxElicitationTextChars = 120
	// PulseAwaitingDecisionExcerptMaxChars caps the awaiting_decision excerpt shown on a BoardPulse Trigger line.
	PulseAwaitingDecisionExcerptMaxChars = 60
	// maxPermissionRawChars caps the optional raw payload stored for debugging.
	maxPermissionRawChars = 4000
)

// NormalizePermission populates el.Permission, standardizes option labels, and ensures
// el.Title is concise and free of raw tool JSON. No-op for non-permission elicitations.
func NormalizePermission(el *AgentElicitation) {
	if el == nil || el.Kind != ElicitPermission {
		return
	}
	var p AgentPermission
	if el.Permission != nil {
		p = *el.Permission
	}

	var toolInput, toolName, toolTitle string
	var toolKind ToolCallKind
	var toolPaths []string
	if el.ToolCall != nil {
		toolInput = strings.TrimSpace(el.ToolCall.Input)
		toolKind = el.ToolCall.Kind
		toolName = strings.TrimSpace(el.ToolCall.Name)
		toolTitle = strings.TrimSpace(el.ToolCall.Title)
		toolPaths = el.ToolCall.Paths
	}

	fields := parseToolJSONFields(toolInput, el.Detail)

	if p.Command == "" {
		p.Command = firstFieldString(fields, "CommandLine", "command", "cmd")
		if p.Command == "" && toolKind == ToolExecute && toolInput != "" && !strings.HasPrefix(toolInput, "{") {
			p.Command = toolInput
		}
	}
	if p.Cwd == "" {
		p.Cwd = firstFieldString(fields, "Cwd", "cwd", "workdir", "working_directory")
	}
	if p.URL == "" {
		p.URL = firstFieldString(fields, "url", "URL")
	}
	if len(p.Paths) == 0 {
		p.Paths = permissionPaths(p.Paths, fields, toolPaths)
	}
	if p.Tool == "" && toolName != "" {
		p.Tool = toolName
	}
	if p.Summary == "" {
		p.Summary = permissionSummary(fields, el.Detail, toolTitle, p.Command)
	}
	if p.Note == "" && firstFieldBool(fields, "BypassSandbox", "bypass_sandbox", "dangerouslyDisableSandbox") {
		p.Note = "Outside sandbox"
	}
	if p.Raw == "" {
		if toolInput != "" {
			p.Raw = textutil.EllipsizeRunes(toolInput, maxPermissionRawChars)
		} else if strings.Contains(el.Detail, "{") {
			p.Raw = textutil.EllipsizeRunes(strings.TrimSpace(el.Detail), maxPermissionRawChars)
		}
	}
	if p.Action == "" {
		p.Action = permissionAction(&p, toolKind, toolName)
	}

	// Avoid repeating the command, URL, or sole path as the summary.
	p.Summary = collapseWhitespace(p.Summary)
	if p.Summary != "" && summaryRepeatsTarget(&p) {
		p.Summary = ""
	}
	if p.Note != "" {
		p.Note = collapseWhitespace(p.Note)
	}

	el.Permission = &p
	el.Title = permissionHeadline(&p, el.Title)
	el.Detail = ""

	standardizePermissionOptions(el.Options)
}

// permissionPaths is paths (empty) given the path the tool input's fields name
// or, failing that, the tool call's distinct non-empty paths appended.
func permissionPaths(paths []string, fields map[string]any, toolPaths []string) []string {
	if path := firstFieldString(fields,
		"file_path", "path", "filePath", "target_path", "targetPath",
		"TargetFile", "AbsolutePath", "notebook_path",
	); path != "" {
		return []string{path}
	}
	if len(toolPaths) == 0 {
		return paths
	}
	seen := map[string]struct{}{}
	for _, tp := range toolPaths {
		tp = strings.TrimSpace(tp)
		if tp == "" {
			continue
		}
		if _, dup := seen[tp]; !dup {
			seen[tp] = struct{}{}
			paths = append(paths, tp)
		}
	}
	return paths
}

// permissionSummary is the summary the tool input's fields give, else the
// cleaned detail, else the tool call's title when it says more than the
// command.
func permissionSummary(fields map[string]any, detail, toolTitle, command string) string {
	summary := firstFieldString(fields, "toolSummary", "description", "summary", "intention")
	if summary == "" {
		if cleaned := cleanElicitationFragment(detail); cleaned != "" {
			summary = cleaned
		}
	}
	if summary == "" && toolTitle != "" && !strings.HasPrefix(toolTitle, "{") {
		cleaned := cleanPermissionTitle(toolTitle)
		if cleaned != "" && cleaned != command && !strings.EqualFold(cleaned, "run "+command) {
			summary = toolTitle
		}
	}
	return summary
}

// permissionAction is the action p asks for: run a command, fetch a URL, read
// or edit paths, or what the tool's kind implies.
func permissionAction(p *AgentPermission, toolKind ToolCallKind, toolName string) PermissionAction {
	switch {
	case p.Command != "":
		return PermissionActionRun
	case p.URL != "":
		return PermissionActionFetch
	case len(p.Paths) > 0:
		if permissionVerbForPath(toolKind, strings.ToLower(toolName)) == "edit" {
			return PermissionActionEdit
		}
		return PermissionActionRead
	default:
		return permissionActionForTool(toolKind)
	}
}

// summaryRepeatsTarget reports whether p's summary only repeats its command,
// sole path or URL.
func summaryRepeatsTarget(p *AgentPermission) bool {
	if p.Command != "" && (p.Summary == p.Command ||
		strings.EqualFold(p.Summary, "run: "+p.Command) ||
		strings.EqualFold(p.Summary, "run "+p.Command)) {
		return true
	}
	if len(p.Paths) == 1 && (p.Summary == p.Paths[0] ||
		strings.EqualFold(p.Summary, "edit "+p.Paths[0]) ||
		strings.EqualFold(p.Summary, "write "+p.Paths[0]) ||
		strings.EqualFold(p.Summary, "read "+p.Paths[0])) {
		return true
	}
	return p.URL != "" && (p.Summary == p.URL || strings.EqualFold(p.Summary, "fetch "+p.URL))
}

// standardizePermissionOptions gives the allow and reject options their
// standard labels and drops every option's consequence.
func standardizePermissionOptions(options []AgentElicitationOption) {
	for i := range options {
		switch options[i].Kind {
		case OptionAllowOnce:
			options[i].Label = "Allow"
		case OptionAllowAlways:
			options[i].Label = "Always allow"
		case OptionRejectOnce, OptionRejectAlways:
			options[i].Label = "Deny"
		case OptionChoice, "":
		}
		options[i].Consequence = ""
	}
}

func permissionHeadline(p *AgentPermission, fallbackTitle string) string {
	var s string
	switch p.Action {
	case PermissionActionRun:
		if p.Command != "" {
			s = collapseWhitespace(p.Command)
		} else if p.Summary != "" {
			s = p.Summary
		} else {
			s = cleanPermissionTitle(fallbackTitle)
		}
	case PermissionActionEdit:
		switch len(p.Paths) {
		case 1:
			s = "Edit " + p.Paths[0]
		case 0:
			s = p.Summary
		default:
			s = fmt.Sprintf("Edit %d files", len(p.Paths))
		}
	case PermissionActionRead:
		switch len(p.Paths) {
		case 1:
			s = "Read " + p.Paths[0]
		case 0:
			s = p.Summary
		default:
			s = fmt.Sprintf("Read %d files", len(p.Paths))
		}
	case PermissionActionFetch:
		if p.URL != "" {
			s = "Fetch " + p.URL
		} else {
			s = p.Summary
		}
	case PermissionActionOther, "":
		s = p.Summary
		if s == "" {
			s = cleanPermissionTitle(fallbackTitle)
		}
		if s == "" {
			s = p.Tool
		}
	}
	if s == "" {
		s = cleanPermissionTitle(fallbackTitle)
	}
	if s == "" {
		s = "Permission needed"
	}
	return textutil.EllipsizeRunes(collapseWhitespace(s), 200)
}

func firstFieldBool(m map[string]any, keys ...string) bool {
	for _, key := range keys {
		if v, ok := m[key].(bool); ok && v {
			return true
		}
		for k, v := range m {
			if strings.EqualFold(k, key) {
				if b, ok := v.(bool); ok && b {
					return true
				}
			}
		}
	}
	return false
}

// FormatElicitationText renders an elicitation as a short, human-readable line with raw
// tool JSON stripped and length capped at MaxElicitationTextChars (~120 runes):
//   - permission elicitations: "permission: run <cmd>" / "permission: edit <file>" / "permission: read <file>"
//   - question elicitations: the question text itself
func FormatElicitationText(el *AgentElicitation) string {
	if el == nil {
		return ""
	}
	if el.Kind != ElicitPermission {
		text := cleanElicitationFragment(el.Title)
		if text == "" {
			text = cleanElicitationFragment(el.Detail)
		}
		return textutil.EllipsizeRunes(text, MaxElicitationTextChars)
	}
	if p := el.Permission; p != nil {
		switch {
		case p.Command != "":
			return textutil.EllipsizeRunes("permission: run "+collapseWhitespace(p.Command), MaxElicitationTextChars)
		case len(p.Paths) > 0:
			verb := "edit"
			if p.Action == PermissionActionRead {
				verb = "read"
			}
			return textutil.EllipsizeRunes("permission: "+verb+" "+collapseWhitespace(p.Paths[0]), MaxElicitationTextChars)
		case p.URL != "":
			return textutil.EllipsizeRunes("permission: fetch "+collapseWhitespace(p.URL), MaxElicitationTextChars)
		case p.Summary != "":
			return textutil.EllipsizeRunes("permission: "+collapseWhitespace(p.Summary), MaxElicitationTextChars)
		}
	}

	var toolInput, toolName string
	var toolKind ToolCallKind
	var toolPaths []string
	if el.ToolCall != nil {
		toolInput = el.ToolCall.Input
		toolKind = el.ToolCall.Kind
		toolName = strings.ToLower(strings.TrimSpace(el.ToolCall.Name))
		toolPaths = el.ToolCall.Paths
	}

	fields := parseToolJSONFields(toolInput, el.Detail)

	if cmd := firstFieldString(fields, "CommandLine", "command", "cmd"); cmd != "" {
		return textutil.EllipsizeRunes("permission: run "+collapseWhitespace(cmd), MaxElicitationTextChars)
	}

	path := firstFieldString(fields,
		"file_path", "path", "filePath", "target_path", "targetPath",
		"TargetFile", "AbsolutePath", "notebook_path",
	)
	if path == "" && len(toolPaths) > 0 {
		path = strings.TrimSpace(toolPaths[0])
	}
	if path != "" {
		verb := permissionVerbForPath(toolKind, toolName)
		return textutil.EllipsizeRunes("permission: "+verb+" "+collapseWhitespace(path), MaxElicitationTextChars)
	}

	// Fallback: clean the title (or detail) with any raw JSON stripped.
	fallback := cleanPermissionTitle(el.Title)
	if fallback == "" {
		fallback = cleanPermissionTitle(el.Detail)
	}
	if fallback == "" {
		fallback = "tool call"
	}
	if strings.HasPrefix(strings.ToLower(fallback), "permission:") {
		return textutil.EllipsizeRunes(fallback, MaxElicitationTextChars)
	}
	return textutil.EllipsizeRunes("permission: "+fallback, MaxElicitationTextChars)
}

// FormatPulseAwaitingDecisionExcerpt formats a digest question/permission string into a <=60-char
// excerpt suitable for the BoardPulse Trigger line (e.g. "permission to run ls -la").
func FormatPulseAwaitingDecisionExcerpt(text string) string {
	s := cleanElicitationFragment(text)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "permission: ") {
		s = "permission to " + strings.TrimSpace(s[len("permission: "):])
	}
	return textutil.EllipsizeRunes(s, PulseAwaitingDecisionExcerptMaxChars)
}

// permissionActionForTool is the action a permission for a tool call of kind asks for,
// when its input names no command, URL or path.
func permissionActionForTool(kind ToolCallKind) PermissionAction {
	switch kind {
	case ToolExecute:
		return PermissionActionRun
	case ToolEdit:
		return PermissionActionEdit
	case ToolRead, ToolSearch:
		return PermissionActionRead
	case ToolFetch:
		return PermissionActionFetch
	case ToolThink, ToolOther, "":
		return PermissionActionOther
	}
	return PermissionActionOther
}

func permissionVerbForPath(kind ToolCallKind, name string) string {
	switch kind {
	case ToolRead:
		return "read"
	case ToolSearch:
		return "search"
	case ToolEdit:
		return "edit"
	case ToolExecute, ToolFetch, ToolThink, ToolOther, "":
	}
	switch {
	case strings.Contains(name, "read") || strings.Contains(name, "view") || strings.Contains(name, "list"):
		return "read"
	case strings.Contains(name, "search") || name == "glob" || name == "grep":
		return "search"
	default:
		return "edit"
	}
}

func parseToolJSONFields(sources ...string) map[string]any {
	out := map[string]any{}
	for _, src := range sources {
		s := strings.TrimSpace(src)
		if s == "" {
			continue
		}
		start := strings.IndexByte(s, '{')
		if start < 0 {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(s[start:]), &m, JSONOptions) != nil || len(m) == 0 {
			continue
		}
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
	return out
}

func firstFieldString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		for k, v := range m {
			if strings.EqualFold(k, key) {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	return ""
}

func cleanPermissionTitle(raw string) string {
	s := cleanElicitationFragment(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "Allow ") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "Allow "))
		s = strings.TrimSuffix(s, "?")
		s = strings.TrimSpace(s)
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "run: "):
		return "run " + strings.TrimSpace(s[len("run: "):])
	case strings.HasPrefix(lower, "bash: "):
		return "run " + strings.TrimSpace(s[len("bash: "):])
	case strings.HasPrefix(lower, "shell: "):
		return "run " + strings.TrimSpace(s[len("shell: "):])
	case strings.HasPrefix(lower, "edit: "):
		return "edit " + strings.TrimSpace(s[len("edit: "):])
	case strings.HasPrefix(lower, "write: "):
		return "edit " + strings.TrimSpace(s[len("write: "):])
	case strings.HasPrefix(lower, "read: "):
		return "read " + strings.TrimSpace(s[len("read: "):])
	}
	return s
}

func cleanElicitationFragment(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip an inline/appended JSON object (e.g. "cmd: {\"CommandLine\":...}" or raw "{...}").
	if idx := strings.IndexByte(s, '{'); idx >= 0 {
		if idx == 0 {
			return ""
		}
		s = strings.TrimSpace(s[:idx])
		s = strings.TrimRight(s, ":")
		s = strings.TrimSpace(s)
	}
	return collapseWhitespace(s)
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
