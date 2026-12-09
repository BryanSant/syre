package chat

import (
	"encoding/json/jsontext"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// ACP tool content extraction (SYR-CG12A): formats diff blocks as unified diffs, reads
// inline terminal output (without emitting a "[terminal output]" placeholder that would
// shadow rawOutput), and unwraps known rawOutput JSON envelopes into plain text.

type acpToolContent struct {
	text      string
	diffs     []string
	diffPaths []string
	images    []protocol.AgentImage
	links     []protocol.AgentLink
}

// acpBlockImage extracts an image reference from an ACP image or resource_link block.
func acpBlockImage(b *acpContentBlock, allowInline bool) (protocol.AgentImage, bool) {
	if b == nil {
		return protocol.AgentImage{}, false
	}
	switch b.Type {
	case "image":
		path := fileURIToPath(b.URI)
		mt := b.MimeType
		if mt == "" && path != "" {
			mt = imageMediaType(path)
		}
		name := b.Name
		if name == "" && path != "" {
			name = filepath.Base(path)
		}
		return inlineImageRef(mt, b.Data, name, path, allowInline)
	case "resource_link":
		path := fileURIToPath(b.URI)
		if path == "" {
			return protocol.AgentImage{}, false
		}
		mt := b.MimeType
		if mt == "" {
			mt = imageMediaType(path)
		}
		if !isAllowedImageMIME(mt) {
			return protocol.AgentImage{}, false
		}
		name := b.Name
		if name == "" {
			name = filepath.Base(path)
		}
		return protocol.AgentImage{Path: path, MediaType: mt, Name: name}, true
	}
	return protocol.AgentImage{}, false
}

// extractToolContent parses ToolCallContent[] (content blocks, diffs, terminals, images).
func extractToolContent(raw jsontext.Value, allowInline bool) acpToolContent {
	if len(raw) == 0 || raw[0] != '[' {
		return acpToolContent{}
	}
	var items []acpContentBlock
	if unmarshal(raw, &items) != nil {
		return acpToolContent{}
	}
	var res acpToolContent
	var parts []string
	for _, it := range items {
		switch it.Type {
		case "content":
			if img, ok := acpBlockImage(it.Content, allowInline); ok {
				res.images = mergeImages(res.images, img)
			} else if link, ok := acpBlockLink(it.Content); ok {
				res.links = MergeLinks(res.links, link)
				parts = append(parts, it.Content.URI)
			} else if it.Content != nil && it.Content.Text != "" {
				parts = append(parts, it.Content.Text)
			} else if it.Content != nil && it.Content.URI != "" {
				parts = append(parts, it.Content.URI)
			}
		case "image", "resource_link":
			if img, ok := acpBlockImage(&it, allowInline); ok {
				res.images = mergeImages(res.images, img)
			} else if link, ok := acpBlockLink(&it); ok {
				res.links = MergeLinks(res.links, link)
				parts = append(parts, it.URI)
			} else if it.URI != "" {
				parts = append(parts, it.URI)
			}
		case "diff":
			if it.Path != "" {
				res.diffPaths = append(res.diffPaths, it.Path)
			}
			if d := formatACPDiff(it); d != "" {
				res.diffs = append(res.diffs, d)
				parts = append(parts, d)
			}
		case "terminal":
			if t := terminalBlockText(it); t != "" {
				parts = append(parts, t)
			}
		case "text":
			if it.Text != "" {
				parts = append(parts, it.Text)
			}
		}
	}
	res.text = strings.Join(parts, "\n")
	return res
}

// toolContentText renders ToolCallContent[] as text (used by copilot_jobs.go).
func toolContentText(raw jsontext.Value) string {
	return extractToolContent(raw, false).text
}

// terminalBlockText extracts inline text from a terminal content block, or "" when the
// block is only a terminalId reference (so mergeToolCall falls through to rawOutput).
func terminalBlockText(it acpContentBlock) string {
	if it.Output != "" {
		return it.Output
	}
	if s := joinStdoutStderr(it.Stdout, it.Stderr); s != "" {
		return s
	}
	if it.Text != "" {
		return it.Text
	}
	if it.Content != nil && it.Content.Text != "" {
		return it.Content.Text
	}
	return ""
}

// hasEditInput reports whether tc.Input already carries the diff or edit payload
// (old/new strings, file content, edits array, or a non-JSON patch/diff).
func hasEditInput(input string) bool {
	t := strings.TrimSpace(input)
	if t == "" {
		return false
	}
	if t[0] != '{' {
		return true
	}
	var o map[string]any
	if unmarshal([]byte(t), &o) != nil {
		return false
	}
	for _, k := range []string{
		"old_string", "new_string", "old_str", "new_str",
		"oldText", "newText", "old_text", "new_text",
		"TargetContent", "ReplacementContent", "Target", "Replacement",
		"content", "Content", "file_text", "CodeContent", "code_edit", "contents", "new_source",
		"patch", "diff",
	} {
		if s, ok := o[k].(string); ok && s != "" {
			return true
		}
	}
	for _, k := range []string{"edits", "ReplacementChunks", "replacements"} {
		if arr, ok := o[k].([]any); ok && len(arr) > 0 {
			return true
		}
	}
	return false
}

// --- unified diff formatting ------------------------------------------------------------

const (
	acpDiffMaxLines = 400
	acpDiffContext  = 3
)

type diffOp struct {
	op   byte // ' ', '-', '+'
	text string
}

// formatACPDiff renders an ACP diff block (path, oldText, newText) as a unified diff with
// 3 lines of context around each change.
func formatACPDiff(d acpContentBlock) string {
	oldStr := ""
	if d.OldText != nil {
		oldStr = *d.OldText
	}
	oldLines := splitDiffLines(oldStr)
	newLines := splitDiffLines(d.NewText)
	if len(oldLines) == 0 && len(newLines) == 0 {
		return ""
	}
	aPath, bPath := diffHeaderPaths(d.Path)
	created := d.OldText == nil || *d.OldText == ""
	if created {
		var b strings.Builder
		b.WriteString("--- /dev/null\n")
		fmt.Fprintf(&b, "+++ %s\n", bPath)
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(newLines))
		for _, l := range newLines {
			b.WriteByte('+')
			b.WriteString(l)
			b.WriteByte('\n')
		}
		return strings.TrimRight(b.String(), "\n")
	}
	if len(newLines) == 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "--- %s\n", aPath)
		b.WriteString("+++ /dev/null\n")
		fmt.Fprintf(&b, "@@ -1,%d +0,0 @@\n", len(oldLines))
		for _, l := range oldLines {
			b.WriteByte('-')
			b.WriteString(l)
			b.WriteByte('\n')
		}
		return strings.TrimRight(b.String(), "\n")
	}

	// Trim common prefix and suffix so small edits in large files stay fast.
	pref := 0
	for pref < len(oldLines) && pref < len(newLines) && oldLines[pref] == newLines[pref] {
		pref++
	}
	if pref == len(oldLines) && pref == len(newLines) {
		return ""
	}
	oldEnd, newEnd := len(oldLines), len(newLines)
	for oldEnd > pref && newEnd > pref && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	midOps := lineDiffOps(oldLines[pref:oldEnd], newLines[pref:newEnd])

	// Build full op list over [ctxStart..ctxEnd] around the changed middle.
	ctxBefore := min(pref, acpDiffContext)
	ctxAfter := min(len(oldLines)-oldEnd, acpDiffContext)
	ops := make([]diffOp, 0, ctxBefore+len(midOps)+ctxAfter)
	for i := pref - ctxBefore; i < pref; i++ {
		ops = append(ops, diffOp{op: ' ', text: oldLines[i]})
	}
	ops = append(ops, midOps...)
	for i := oldEnd; i < oldEnd+ctxAfter; i++ {
		ops = append(ops, diffOp{op: ' ', text: oldLines[i]})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n", aPath)
	fmt.Fprintf(&b, "+++ %s\n", bPath)
	writeUnifiedHunks(&b, ops, pref-ctxBefore+1, pref-ctxBefore+1)
	return strings.TrimRight(b.String(), "\n")
}

func diffHeaderPaths(path string) (string, string) {
	if path == "" {
		return "a/file", "b/file"
	}
	if strings.HasPrefix(path, "/") {
		return path, path
	}
	return "a/" + path, "b/" + path
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func lineDiffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	if n > acpDiffMaxLines || m > acpDiffMaxLines {
		out := make([]diffOp, 0, n+m)
		for _, s := range a {
			out = append(out, diffOp{op: '-', text: s})
		}
		for _, s := range b {
			out = append(out, diffOp{op: '+', text: s})
		}
		return out
	}
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	out := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n || j < m {
		if i < n && j < m && a[i] == b[j] {
			out = append(out, diffOp{op: ' ', text: a[i]})
			i++
			j++
		} else if i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]) {
			out = append(out, diffOp{op: '-', text: a[i]})
			i++
		} else {
			out = append(out, diffOp{op: '+', text: b[j]})
			j++
		}
	}
	return out
}

func writeUnifiedHunks(b *strings.Builder, ops []diffOp, baseOld, baseNew int) {
	// Mark ops within acpDiffContext of any change.
	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.op != ' ' {
			lo := max(0, i-acpDiffContext)
			hi := min(len(ops)-1, i+acpDiffContext)
			for k := lo; k <= hi; k++ {
				keep[k] = true
			}
		}
	}
	oldLine, newLine := baseOld, baseNew
	i := 0
	for i < len(ops) {
		if !keep[i] {
			if ops[i].op != '+' {
				oldLine++
			}
			if ops[i].op != '-' {
				newLine++
			}
			i++
			continue
		}
		startOld, startNew := oldLine, newLine
		oldCount, newCount := 0, 0
		j := i
		for j < len(ops) && keep[j] {
			if ops[j].op != '+' {
				oldCount++
				oldLine++
			}
			if ops[j].op != '-' {
				newCount++
				newLine++
			}
			j++
		}
		fmt.Fprintf(b, "@@ -%d,%d +%d,%d @@\n", startOld, oldCount, startNew, newCount)
		for k := i; k < j; k++ {
			b.WriteByte(ops[k].op)
			b.WriteString(ops[k].text)
			b.WriteByte('\n')
		}
		i = j
	}
}

// --- rawOutput envelope unwrapping ------------------------------------------------------

type rawOutKind int

const (
	rawOutJSON     rawOutKind = iota // unknown JSON shape: keep compact JSON
	rawOutText                       // unwrapped plain text
	rawOutEmpty                      // known envelope whose output was empty (clears tc.Output)
	rawOutMetaOnly                   // metadata-only envelope like {durationMs,isBackground}
)

var grokPromptExitRe = regexp.MustCompile(`^exit: -?\d+\r?\n?`)

// unwrapRawOutput unwraps known ACP rawOutput envelopes into plain text:
//   - Grok envelopes: {"type":"Bash"|"TaskOutput"|"ListDir"|"Todo"|"SearchReplace",…}
//   - Cursor / generic shell envelopes: {"exitCode":N,"stdout":…,"stderr":…}
//   - Generic text fields: output, stdout, stderr, content, text, result, message, error
//   - Metadata-only envelopes: {"durationMs":…,"isBackground":…}
func unwrapRawOutput(raw jsontext.Value) (string, rawOutKind) {
	var s string
	if unmarshal(raw, &s) == nil {
		return s, rawOutText
	}
	var o map[string]any
	if unmarshal(raw, &o) != nil || len(o) == 0 {
		return "", rawOutJSON
	}

	if typ, ok := o["type"].(string); ok {
		switch typ {
		case "Bash":
			return unwrapGrokBash(o)
		case "TaskOutput":
			return unwrapGrokTaskOutput(o)
		case "Todo":
			return unwrapGrokTodo(o)
		case "ListDir":
			return unwrapGrokListDir(o)
		case "SearchReplace":
			return unwrapGrokSearchReplace(o)
		}
	}

	// Cursor / generic shell envelope: {"exitCode":N,"stdout":…,"stderr":…}
	_, hasStdout := o["stdout"]
	_, hasStderr := o["stderr"]
	if hasStdout || hasStderr {
		stdout, _ := o["stdout"].(string)
		stderr, _ := o["stderr"].(string)
		if combined := joinStdoutStderr(stdout, stderr); combined != "" {
			return combined, rawOutText
		}
		return "", rawOutEmpty
	}

	// Generic text fields.
	for _, k := range []string{"output", "content", "text", "result", "message", "error"} {
		if v, ok := o[k].(string); ok {
			if v != "" {
				return v, rawOutText
			}
			if k == "output" {
				return "", rawOutEmpty
			}
		}
	}

	if isMetadataOnlyObject(o) {
		return "", rawOutMetaOnly
	}
	return "", rawOutJSON
}

func unwrapGrokBash(o map[string]any) (string, rawOutKind) {
	if out, ok := decodeStringOrBytes(o["output"]); ok {
		stderr, _ := decodeStringOrBytes(o["stderr"])
		if combined := joinStdoutStderr(out, stderr); combined != "" {
			return combined, rawOutText
		}
		return "", rawOutEmpty
	}
	if p, ok := o["output_for_prompt"].(string); ok {
		p = grokPromptExitRe.ReplaceAllString(p, "")
		if p != "" {
			return p, rawOutText
		}
	}
	return "", rawOutEmpty
}

func unwrapGrokTaskOutput(o map[string]any) (string, rawOutKind) {
	extractOne := func(m map[string]any) string {
		if out, ok := decodeStringOrBytes(m["output"]); ok && out != "" {
			return out
		}
		for _, k := range []string{"output_for_prompt", "error", "message"} {
			if s, ok := m[k].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	for _, k := range []string{"Result", "result"} {
		if m, ok := o[k].(map[string]any); ok {
			if s := extractOne(m); s != "" {
				return s, rawOutText
			}
			return "", rawOutEmpty
		}
	}
	for _, k := range []string{"Results", "results"} {
		if arr, ok := o[k].([]any); ok {
			var parts []string
			for _, el := range arr {
				if m, ok := el.(map[string]any); ok {
					if s := extractOne(m); s != "" {
						parts = append(parts, s)
					}
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n"), rawOutText
			}
			return "", rawOutEmpty
		}
	}
	if s := extractOne(o); s != "" {
		return s, rawOutText
	}
	return "", rawOutEmpty
}

func unwrapGrokTodo(o map[string]any) (string, rawOutKind) {
	check := func(m map[string]any) (string, bool) {
		if s, ok := m["summary_for_prompt"].(string); ok && s != "" {
			return strings.TrimRight(s, "\n"), true
		}
		if arr, ok := m["todos"].([]any); ok {
			var lines []string
			for _, el := range arr {
				item, ok := el.(map[string]any)
				if !ok {
					continue
				}
				content, _ := item["content"].(string)
				if content == "" {
					continue
				}
				status, _ := item["status"].(string)
				if status != "" {
					lines = append(lines, fmt.Sprintf("- [%s] %s", status, content))
				} else {
					lines = append(lines, "- "+content)
				}
			}
			if len(lines) > 0 {
				return strings.Join(lines, "\n"), true
			}
		}
		return "", false
	}
	if m, ok := o["TodosUpdated"].(map[string]any); ok {
		if s, ok := check(m); ok {
			return s, rawOutText
		}
	}
	if s, ok := check(o); ok {
		return s, rawOutText
	}
	for k, v := range o {
		if k == "type" {
			continue
		}
		if m, ok := v.(map[string]any); ok {
			if s, ok := check(m); ok {
				return s, rawOutText
			}
		}
	}
	return "", rawOutEmpty
}

func unwrapGrokListDir(o map[string]any) (string, rawOutKind) {
	check := func(m map[string]any) (string, bool) {
		for _, k := range []string{"output_for_prompt", "summary_for_prompt", "output", "content", "text"} {
			if s, ok := m[k].(string); ok && s != "" {
				return s, true
			}
		}
		for _, k := range []string{"entries", "files", "items"} {
			arr, ok := m[k].([]any)
			if !ok {
				continue
			}
			var lines []string
			for _, el := range arr {
				switch v := el.(type) {
				case string:
					if v != "" {
						lines = append(lines, v)
					}
				case map[string]any:
					name, _ := v["name"].(string)
					if name == "" {
						name, _ = v["path"].(string)
					}
					if name == "" {
						continue
					}
					isDir, _ := v["is_dir"].(bool)
					if !isDir {
						for _, tk := range []string{"type", "kind", "entry_type"} {
							if ts, ok := v[tk].(string); ok && (ts == "dir" || ts == "directory") {
								isDir = true
								break
							}
						}
					}
					if isDir && !strings.HasSuffix(name, "/") {
						name += "/"
					}
					lines = append(lines, name)
				}
			}
			return strings.Join(lines, "\n"), true
		}
		return "", false
	}
	if s, ok := check(o); ok {
		if s == "" {
			return "", rawOutEmpty
		}
		return s, rawOutText
	}
	for k, v := range o {
		if k == "type" {
			continue
		}
		if m, ok := v.(map[string]any); ok {
			if s, ok := check(m); ok {
				if s == "" {
					return "", rawOutEmpty
				}
				return s, rawOutText
			}
		}
	}
	return "", rawOutEmpty
}

func unwrapGrokSearchReplace(o map[string]any) (string, rawOutKind) {
	check := func(m map[string]any) string {
		for _, k := range []string{"tool_output_for_prompt_concise", "tool_output_for_prompt", "output_for_prompt", "message", "error"} {
			if s, ok := m[k].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	if m, ok := o["EditsApplied"].(map[string]any); ok {
		if s := check(m); s != "" {
			return s, rawOutText
		}
	}
	if s := check(o); s != "" {
		return s, rawOutText
	}
	for k, v := range o {
		if k == "type" {
			continue
		}
		if m, ok := v.(map[string]any); ok {
			if s := check(m); s != "" {
				return s, rawOutText
			}
		}
	}
	return "", rawOutEmpty
}

// decodeStringOrBytes decodes a JSON string or a JSON byte array ([83,101,...], as Rust's
// Vec<u8> serializes in Grok's Bash rawOutput).
func decodeStringOrBytes(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case []any:
		buf := make([]byte, 0, len(x))
		for _, el := range x {
			f, ok := el.(float64)
			if !ok || f < 0 || f > 255 || math.Trunc(f) != f {
				return "", false
			}
			buf = append(buf, byte(f))
		}
		return string(buf), true
	default:
		return "", false
	}
}

func joinStdoutStderr(stdout, stderr string) string {
	switch {
	case stdout != "" && stderr != "":
		if strings.HasSuffix(stdout, "\n") {
			return stdout + stderr
		}
		return stdout + "\n" + stderr
	case stdout != "":
		return stdout
	default:
		return stderr
	}
}

func isMetadataOnlyObject(o map[string]any) bool {
	for k := range o {
		switch k {
		case "durationMs", "duration_ms", "isBackground", "is_background", "exitCode", "exit_code", "status", "ok", "success":
		default:
			return false
		}
	}
	return true
}

// rawOutputTexts is the text a tool's rawOutput holds, for finding links in it: a JSON
// string, an MCP result's text blocks ({"content":[{"type":"text","text":…}]}), or else
// the JSON itself.
func rawOutputTexts(raw jsontext.Value) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if unmarshal(raw, &s) == nil {
		return []string{s}
	}
	var mcp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if unmarshal(raw, &mcp) == nil && len(mcp.Content) > 0 {
		var out []string
		for _, c := range mcp.Content {
			if c.Type == "text" && c.Text != "" {
				out = append(out, c.Text)
			}
		}
		return out
	}
	return []string{string(raw)}
}
