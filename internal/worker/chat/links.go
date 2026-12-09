package chat

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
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
		Title: ccTruncate(title, 200),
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
		if IsAgyBrainArtifactPath(path) || IsClaudePlanPath(path) {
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
			Title: ccTruncate(strings.TrimSpace(b.Name), 200),
			Kind:  kind,
			ID:    b.URI,
		}, true
	}
	if path := fileURIToPath(b.URI); path != "" {
		return ArtifactFileLink(path, b.Name)
	}
	return protocol.AgentLink{}, false
}
