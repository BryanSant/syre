package protocol

import (
	"path"
	"slices"
	"strings"
)

// MaxObservedCommandBytes bounds ObservedPendingCall.Command: a longer command is not
// reported, since a cut one could be neither shown whole nor compared.
const MaxObservedCommandBytes = 4000

// ObservedPendingCall is the tool call an observed session's native permission prompt
// asks the user to approve, as syred read it from the agent's own records. It is sent
// only when the call is identified with certainty; a prompt whose call is not known
// carries none.
type ObservedPendingCall struct {
	// Tool is the tool's name as the agent's records give it ("Bash", "Edit").
	Tool   string           `json:"tool"`
	Action PermissionAction `json:"action"`
	// Command, Paths and URL are what the call would run, touch or fetch (those that apply).
	Command string   `json:"command,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	URL     string   `json:"url,omitempty"`
	// Summary is the agent's own short description of the call, when it gave one.
	Summary string `json:"summary,omitempty"`
	// Note carries short provenance or risk context (e.g. "Outside sandbox", "From general-purpose subagent").
	Note string `json:"note,omitempty"`
}

// ObservedPendingCallOf is the pending call a prompt for tool call tc asks about, read
// through NormalizePermission so it is described as a managed chat's permission prompt
// is. tc.Input is the call's input as the agent wrote it; summary is the agent's own
// description of the call when the input carries none (a title Syre composed is not
// one). nil when tc names no tool, or when its command, a path or its URL is not whole
// (too long, or cut): a cut value could be neither shown nor compared as the call's.
func ObservedPendingCallOf(tc *AgentToolCall, summary string) *ObservedPendingCall {
	if tc == nil || strings.TrimSpace(tc.Name) == "" {
		return nil
	}
	call := *tc
	call.Title = ""
	el := &AgentElicitation{Kind: ElicitPermission, ToolCall: &call, Permission: &AgentPermission{Summary: summary}}
	NormalizePermission(el)
	p := el.Permission
	if p.Tool == "" || len(p.Command) > MaxObservedCommandBytes || !wholeCallValues(p) {
		return nil
	}
	return &ObservedPendingCall{Tool: p.Tool, Action: p.Action, Command: p.Command, Paths: p.Paths, URL: p.URL, Summary: p.Summary, Note: p.Note}
}

// cutMarker ends a value Syre shortened (textutil.Ellipsize*, the workers' TruncateJSON).
const cutMarker = "…"

// wholeCallValues reports whether p's command, paths and URL are all whole: none ends
// with the mark of a cut. A value that ends so by itself is treated as cut too.
func wholeCallValues(p *AgentPermission) bool {
	if strings.HasSuffix(strings.TrimSpace(p.Command), cutMarker) || strings.HasSuffix(strings.TrimSpace(p.URL), cutMarker) {
		return false
	}
	for _, path := range p.Paths {
		if strings.HasSuffix(strings.TrimSpace(path), cutMarker) {
			return false
		}
	}
	return true
}

// Equal reports whether c and o describe the same call (both nil, or every field equal).
func (c *ObservedPendingCall) Equal(o *ObservedPendingCall) bool {
	if c == nil || o == nil {
		return c == o
	}
	return c.Tool == o.Tool && c.Action == o.Action && c.Command == o.Command && c.URL == o.URL &&
		c.Summary == o.Summary && c.Note == o.Note && slices.Equal(c.Paths, o.Paths)
}

// Permission is c as a permission prompt's description.
func (c *ObservedPendingCall) Permission() *AgentPermission {
	if c == nil {
		return nil
	}
	return &AgentPermission{Action: c.Action, Summary: c.Summary, Command: c.Command, Paths: slices.Clone(c.Paths), URL: c.URL, Tool: c.Tool, Note: c.Note}
}

// PermissionHeadline is the one-line title of permission prompt p: its command, "Edit
// <path>", "Fetch <url>", else its summary or tool.
func PermissionHeadline(p *AgentPermission) string {
	if p == nil {
		return ""
	}
	return permissionHeadline(p, "")
}

// PermissionCallKey identifies the call a permission prompt asks about, for deciding
// whether two prompts ask about the same one: the tool's name (case folded), the action,
// the command (trimmed, line endings as "\n", otherwise byte for byte), the paths (slashes
// forward, cleaned, sorted, without duplicates) and the URL (trimmed). ok is false when
// the prompt names no tool or none of a command, a path or a URL (such a call has nothing
// to compare), or when one of those values was cut (wholeCallValues: a managed chat's
// prompt carries a long input shortened, and two commands cut to the same head are not
// the same command): such a call is the same as no other.
func PermissionCallKey(p *AgentPermission) (key string, ok bool) {
	if p == nil || !wholeCallValues(p) {
		return "", false
	}
	tool := strings.ToLower(strings.TrimSpace(p.Tool))
	command := strings.TrimSpace(strings.ReplaceAll(p.Command, "\r\n", "\n"))
	url := strings.TrimSpace(p.URL)
	var paths []string
	for _, raw := range p.Paths {
		if raw = strings.TrimSpace(raw); raw != "" {
			paths = append(paths, path.Clean(strings.ReplaceAll(raw, `\`, "/")))
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if tool == "" || command == "" && len(paths) == 0 && url == "" {
		return "", false
	}
	return strings.Join([]string{tool, string(p.Action), command, strings.Join(paths, "\x1e"), url}, "\x1f"), true
}
