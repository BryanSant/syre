package chat

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// MergeLinks appends next into cur, deduplicating by ID, URL, or Path while keeping the
// richest non-empty Title, Kind, and ID.
func MergeLinks(cur []protocol.AgentLink, next ...protocol.AgentLink) []protocol.AgentLink {
	if len(next) == 0 {
		return cur
	}
	out := append([]protocol.AgentLink(nil), cur...)
	for _, link := range next {
		if link.URL == "" && link.Path == "" {
			continue
		}
		key := linkKey(link)
		idx := -1
		for i, x := range out {
			if linkKey(x) == key || (link.URL != "" && x.URL == link.URL) || (link.Path != "" && x.Path == link.Path) {
				idx = i
				break
			}
		}
		if idx >= 0 {
			if link.URL != "" {
				out[idx].URL = link.URL
			}
			if link.Path != "" {
				out[idx].Path = link.Path
			}
			if link.Title != "" {
				out[idx].Title = link.Title
			}
			if link.Kind != "" {
				out[idx].Kind = link.Kind
			}
			if link.ID != "" {
				out[idx].ID = link.ID
			}
		} else {
			out = append(out, link)
		}
	}
	return out
}

func linkKey(l protocol.AgentLink) string {
	if l.ID != "" {
		return l.ID
	}
	if l.URL != "" {
		return l.URL
	}
	return l.Path
}

// ArtifactFileLink builds a local-file AgentLink for a session artifact on disk.
func ArtifactFileLink(path, title string) (protocol.AgentLink, bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return protocol.AgentLink{}, false
	}
	clean := filepath.Clean(path)
	title = strings.TrimSpace(title)
	if title == "" {
		title = filepath.Base(clean)
	}
	return protocol.AgentLink{
		Path:  clean,
		Title: textutil.EllipsizeBytes(title, 200),
		Kind:  protocol.LinkFile,
		ID:    clean,
	}, true
}

// IsClaudePlanPath reports whether path is a Claude Code plan file (<claude-dir>/plans/<name>.md).
func IsClaudePlanPath(path string) bool {
	if path == "" {
		return false
	}
	slash := filepath.ToSlash(filepath.Clean(path))
	lower := strings.ToLower(slash)
	if !strings.HasSuffix(lower, ".md") {
		return false
	}
	parts := strings.Split(lower, "/")
	if len(parts) < 3 {
		return false
	}
	parent := parts[len(parts)-2]
	grand := parts[len(parts)-3]
	return parent == "plans" && strings.HasPrefix(grand, ".claude")
}

// IsAgyBrainArtifactPath reports whether path is a user-facing artifact directly inside an
// Antigravity brain conversation folder (…/brain/<conv-id>/<file>), excluding internal
// subdirectories (.system_generated, .user_uploaded, scratch) and metadata sidecars.
func IsAgyBrainArtifactPath(path string) bool {
	if path == "" {
		return false
	}
	slash := filepath.ToSlash(filepath.Clean(path))
	parts := strings.Split(slash, "/")
	if len(parts) < 3 {
		return false
	}
	file := parts[len(parts)-1]
	conv := parts[len(parts)-2]
	brain := parts[len(parts)-3]
	if !strings.EqualFold(brain, "brain") || conv == "" || strings.HasPrefix(conv, ".") {
		return false
	}
	lowerFile := strings.ToLower(file)
	if strings.HasPrefix(lowerFile, ".") ||
		strings.HasSuffix(lowerFile, ".metadata.json") ||
		strings.Contains(lowerFile, ".resolved") {
		return false
	}
	return true
}

// AgyArtifactLink extracts a local artifact link from an Antigravity write/edit tool call's
// JSON input (either via explicit ArtifactMetadata or a path directly inside brain/<conv-id>/).
func AgyArtifactLink(toolName string, rawInput jsontext.Value) (protocol.AgentLink, bool) {
	if len(rawInput) == 0 {
		return protocol.AgentLink{}, false
	}
	var in struct {
		Path             string `json:"Path"`
		TargetFile       string `json:"TargetFile"`
		FilePath         string `json:"file_path"`
		LowerPath        string `json:"path"`
		ArtifactMetadata *struct {
			UserFacing *bool `json:"UserFacing"`
		} `json:"ArtifactMetadata"`
	}
	if json.Unmarshal(rawInput, &in) != nil {
		return protocol.AgentLink{}, false
	}
	path := in.Path
	if path == "" {
		path = in.TargetFile
	}
	if path == "" {
		path = in.FilePath
	}
	if path == "" {
		path = in.LowerPath
	}
	if path == "" {
		return protocol.AgentLink{}, false
	}
	if in.ArtifactMetadata != nil {
		if in.ArtifactMetadata.UserFacing != nil && !*in.ArtifactMetadata.UserFacing {
			return protocol.AgentLink{}, false
		}
		return ArtifactFileLink(path, filepath.Base(filepath.Clean(path)))
	}
	switch toolName {
	case "write_file", "edit_file", "replace_file_content", "multi_replace_file_content", "Write", "Edit", "MultiEdit":
		if IsSessionArtifactPath(path) {
			return ArtifactFileLink(path, filepath.Base(filepath.Clean(path)))
		}
	}
	return protocol.AgentLink{}, false
}

// acpBlockLink extracts a remote URL or local file link from a non-image ACP resource_link block.
func acpBlockLink(b *acpContentBlock) (protocol.AgentLink, bool) {
	if b == nil || b.Type != "resource_link" || b.URI == "" {
		return protocol.AgentLink{}, false
	}
	if isSafeHTTPURL(b.URI) {
		kind := protocol.LinkExternal
		if isClaudeArtifactURL(b.URI) {
			kind = protocol.LinkArtifact
		}
		return protocol.AgentLink{
			URL:   b.URI,
			Title: textutil.EllipsizeBytes(strings.TrimSpace(b.Name), 200),
			Kind:  kind,
			ID:    b.URI,
		}, true
	}
	if path := fileURIToPath(b.URI); path != "" {
		return ArtifactFileLink(path, b.Name)
	}
	return protocol.AgentLink{}, false
}

// artifactURLRe finds a claude.ai artifact link in free text.
var artifactURLRe = regexp.MustCompile(`https://(?:[A-Za-z0-9-]+\.)*claude\.ai/artifact/[A-Za-z0-9_-]+(?:[/?#][^\s"'<>(){}\[\]]*)?`)

// isArtifactToolName reports whether name is a tool of the artifacts MCP server, in any
// agent's spelling: mcp__claude-artifacts__publish_version (Claude Code),
// claude-artifacts.publish_version (Codex), "claude-artifacts: publish_version" (ACP titles).
func isArtifactToolName(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "claude-artifacts") || strings.Contains(n, "claude_artifacts")
}

// ToolLinks finds the artifacts a tool call published or opened, whatever agent ran it.
// name is the tool's name or title as the agent reports it, kind its kind, and texts its
// output (the whole output where the driver still has it: a card's output is cut).
//
//   - The artifacts server's JSON reply ({"slug","url","title"}) gives the link, and its
//     title, for any tool of that server, or for any MCP-like tool (kind other) whose
//     reply's url is a claude.ai artifact, so a server registered under another name
//     still counts.
//   - Otherwise an artifacts tool's output that names an artifact URL in free text.
//
// Reads, searches, shell commands and fetches that merely mention an artifact URL add
// nothing: the strip lists what the session made, not every link it saw.
func ToolLinks(name string, kind protocol.ToolCallKind, texts ...string) []protocol.AgentLink {
	artifactTool := isArtifactToolName(name)
	if !artifactTool && kind != protocol.ToolOther {
		return nil
	}
	var out []protocol.AgentLink
	for _, text := range texts {
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if link, ok := artifactReplyLink(text, artifactTool); ok {
			out = MergeLinks(out, link)
			continue
		}
		if !artifactTool {
			continue
		}
		for _, u := range artifactURLRe.FindAllString(text, 8) {
			// A sentence's closing punctuation is not part of the link.
			out = MergeLinks(out, artifactURLLink(strings.TrimRight(u, ".,;:!?"), ""))
		}
	}
	return out
}

// artifactReplyLink reads an artifacts server reply: a JSON object with a url (and a
// slug and title). Its url counts when the tool is an artifacts tool or the url is a
// claude.ai artifact.
func artifactReplyLink(text string, artifactTool bool) (protocol.AgentLink, bool) {
	if !strings.HasPrefix(text, "{") {
		return protocol.AgentLink{}, false
	}
	var reply struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Slug  string `json:"slug"`
	}
	if json.Unmarshal([]byte(text), &reply) != nil {
		return protocol.AgentLink{}, false
	}
	u := strings.TrimSpace(reply.URL)
	if !isSafeHTTPURL(u) || !artifactTool && !isClaudeArtifactURL(u) {
		return protocol.AgentLink{}, false
	}
	link := artifactURLLink(u, reply.Title)
	if slug := strings.TrimSpace(reply.Slug); slug != "" {
		link.ID = slug
	}
	return link, true
}

// artifactURLLink is the link for an artifact at u, with the URL's artifact id (the path
// segment after /artifact/) as its id until a reply's slug replaces it. Links match on
// URL too, so a publish and a later edit of one artifact stay one link either way.
func artifactURLLink(u, title string) protocol.AgentLink {
	link := protocol.AgentLink{URL: u, Title: textutil.EllipsizeBytes(strings.TrimSpace(title), 200), Kind: protocol.LinkExternal, ID: u}
	if isClaudeArtifactURL(u) {
		link.Kind = protocol.LinkArtifact
		if p, err := url.Parse(u); err == nil {
			rest := strings.TrimPrefix(p.Path, "/artifact/")
			if slug, _, _ := strings.Cut(rest, "/"); slug != "" {
				link.ID = slug
			}
		}
	}
	return link
}

// IsCopilotPlanPath reports whether path is a Copilot CLI session plan
// (<copilot-dir>/session-state/<session id>/plan.md).
func IsCopilotPlanPath(path string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(filepath.Clean(path))), "/")
	n := len(parts)
	return n >= 3 && parts[n-1] == "plan.md" && parts[n-3] == "session-state" && parts[n-2] != ""
}

// IsSessionArtifactPath reports whether path is a document an agent keeps for its
// session rather than a project file: a Claude plan, an Antigravity brain artifact, a
// Copilot session plan.
func IsSessionArtifactPath(path string) bool {
	return IsClaudePlanPath(path) || IsAgyBrainArtifactPath(path) || IsCopilotPlanPath(path)
}

// AddToolLinks adds to a tool call, for every agent, the artifacts it made: those its
// card output names (ToolLinks) and, for an edit, the session documents it wrote
// (IsSessionArtifactPath). The chat manager and the session observer run it on each
// tool call event. It returns tc itself when nothing is added, else a copy, so a call a
// driver still holds is never written to from here.
func AddToolLinks(tc *protocol.AgentToolCall) *protocol.AgentToolCall {
	if tc == nil || tc.Status == protocol.ToolFailed {
		return tc
	}
	var links []protocol.AgentLink
	if tc.Output != "" {
		name := tc.Name
		if tc.Title != "" {
			name += " " + tc.Title
		}
		links = ToolLinks(name, tc.Kind, tc.Output)
	}
	if tc.Kind == protocol.ToolEdit {
		for _, p := range tc.Paths {
			if IsSessionArtifactPath(p) {
				if link, ok := ArtifactFileLink(p, ""); ok {
					links = MergeLinks(links, link)
				}
			}
		}
	}
	if len(links) == 0 {
		return tc
	}
	merged := MergeLinks(tc.Links, links...)
	if slices.Equal(merged, tc.Links) {
		return tc
	}
	cp := *tc
	cp.Links = merged
	return &cp
}
