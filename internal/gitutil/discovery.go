package gitutil

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/BryanSant/syre/internal/protocol"
)

// WellKnownWorkspaceDirs lists common home-relative directories where developers keep git repos.
var WellKnownWorkspaceDirs = []string{
	"src",
	"code", "Code",
	"projects", "Projects",
	"dev", "Dev",
	"repos", "Repos",
	"workspace", "Workspace", "workspaces",
	"git",
	"Documents/GitHub",
	"Documents/Projects",
	"source/repos",
	"Developer",
	"work",
	"sandbox",
	"go/src",
}

// ProbeWorkspaceRoots probes well-known workspace directories under home (plus any extraRoots
// lying inside home) at shallow depth (1-2, skipping node_modules, .git, hidden dirs,
// AppData, Library, etc.) and returns inferred workspace root candidates with repo counts.
// Never lists home itself. Returned paths are home-relative with "/" separators.
func ProbeWorkspaceRoots(ctx context.Context, home string, extraRoots []string) []protocol.HomeFolder {
	home = strings.TrimSpace(home)
	if home == "" {
		return nil
	}
	if abs, err := filepath.Abs(home); err == nil {
		home = abs
	}
	seen := make(map[string]bool)
	var out []protocol.HomeFolder

	add := func(rel string) {
		if ctx.Err() != nil {
			return
		}
		rel = strings.Trim(filepath.ToSlash(rel), "/")
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			return
		}
		key := strings.ToLower(rel)
		if seen[key] {
			return
		}
		dir := filepath.Join(home, filepath.FromSlash(rel))
		st, err := os.Stat(dir)
		if err != nil || !st.IsDir() {
			return
		}
		if real := resolveRealCase(home, rel); real != "" {
			rel = real
		}
		seen[key] = true
		repos := countReposShallow(ctx, dir, 2)
		out = append(out, protocol.HomeFolder{
			Path:  rel,
			Repos: repos,
		})
	}

	for _, name := range WellKnownWorkspaceDirs {
		add(name)
	}
	for _, root := range extraRoots {
		if ctx.Err() != nil {
			break
		}
		p := ExpandHome(root)
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if rel, err := filepath.Rel(home, p); err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
			add(rel)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Repos != out[j].Repos {
			return out[i].Repos > out[j].Repos
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func resolveRealCase(home, rel string) string {
	parts := strings.Split(rel, "/")
	dir := home
	for i, p := range parts {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return ""
		}
		found := ""
		for _, e := range entries {
			if e.Name() == p {
				found = p
				break
			}
			if found == "" && strings.EqualFold(e.Name(), p) {
				found = e.Name()
			}
		}
		if found == "" {
			return ""
		}
		parts[i] = found
		dir = filepath.Join(dir, found)
	}
	return strings.Join(parts, "/")
}

// countReposShallow counts primary git repositories (.git directory) inside dir up to maxDepth
// (e.g. maxDepth=2 covers <root>/<repo> and <root>/<org>/<repo>), skipping hidden/vendor/OS dirs.
func countReposShallow(ctx context.Context, dir string, maxDepth int) int {
	if maxDepth <= 0 || ctx.Err() != nil {
		return 0
	}
	return walkCountRepos(ctx, dir, 0, maxDepth)
}

func walkCountRepos(ctx context.Context, dir string, depth, maxDepth int) int {
	if ctx.Err() != nil || depth >= maxDepth || (isWSL() && isWSLWindowsMount(dir)) {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	count := 0
	for _, e := range entries {
		if ctx.Err() != nil {
			break
		}
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if skipCheckoutDirs[name] || strings.HasPrefix(name, ".") {
			continue
		}
		sub := filepath.Join(dir, name)
		if info, err := os.Lstat(filepath.Join(sub, ".git")); err == nil {
			if info.IsDir() {
				count++
			}
			// Never descend into a git repo or linked git worktree.
			continue
		}
		if depth+1 < maxDepth {
			count += walkCountRepos(ctx, sub, depth+1, maxDepth)
		}
	}
	return count
}

// RepoMetadata holds deterministic human-readable metadata extracted from a local git checkout.
type RepoMetadata struct {
	SuggestedName string
	Summary       string
}

const (
	maxMetadataReadBytes = 16 * 1024
	maxSuggestedNameLen  = 80
	maxSummaryLen        = 160
)

// ExtractRepoMetadata deterministically extracts a candidate human-readable name and optional
// 1-line summary for a checkout without running subprocesses:
//  1. README.md first # Heading (cleaned of badges/markdown/links)
//  2. Manifest name (package.json, Cargo.toml, go.mod, pyproject.toml)
//  3. Normalized remote repo name
//  4. Directory basename (title-cased)
//
// Summary prefers the first non-empty README paragraph, falling back to manifest description.
func ExtractRepoMetadata(repoDir, normalizedRemoteURL string) RepoMetadata {
	var name, summary string

	if readmeHeading, readmeSummary := parseReadmeMetadata(repoDir); readmeHeading != "" || readmeSummary != "" {
		name = readmeHeading
		summary = readmeSummary
	}

	if name == "" || summary == "" {
		mName, mDesc := parseManifestMetadata(repoDir)
		if name == "" {
			name = mName
		}
		if summary == "" {
			summary = mDesc
		}
	}

	if name == "" {
		name = SuggestRepoName(normalizedRemoteURL, repoDir)
	}

	return RepoMetadata{
		SuggestedName: name,
		Summary:       truncateSummary(summary, maxSummaryLen),
	}
}

// SuggestRepoName derives a deterministic fallback name from a normalized remote URL or local path.
func SuggestRepoName(remoteURL, repoDir string) string {
	if norm := NormalizeRemoteURL(remoteURL); norm != "" {
		norm = strings.TrimRight(norm, "/")
		if i := strings.LastIndexByte(norm, '/'); i >= 0 && i+1 < len(norm) {
			return norm[i+1:]
		}
		if norm != "" {
			return norm
		}
	}
	base := filepath.Base(strings.TrimRight(strings.TrimSpace(repoDir), `/\`))
	if base == "" || base == "." || base == "/" || base == `\` {
		return ""
	}
	return titleCaseDirName(base)
}

func titleCaseDirName(s string) string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || unicode.IsSpace(r)
	})
	if len(parts) == 0 {
		return strings.TrimSpace(s)
	}
	for i, p := range parts {
		runes := []rune(p)
		if len(runes) > 0 {
			runes[0] = unicode.ToUpper(runes[0])
			parts[i] = string(runes)
		}
	}
	return strings.Join(parts, " ")
}

func readFileHead(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxMetadataReadBytes))
	if err != nil {
		return "", false
	}
	return string(b), true
}

var (
	reBadgeLink   = regexp.MustCompile(`\[!\[[^\]]*\]\([^)]*\)\]\([^)]*\)`)
	reImage       = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	reMdLink      = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	reHTMLTag     = regexp.MustCompile(`<[^>]+>`)
	reHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	reMultiSpace  = regexp.MustCompile(`\s+`)
)

func cleanMarkdownInline(s string) string {
	s = reHTMLComment.ReplaceAllString(s, " ")
	s = reBadgeLink.ReplaceAllString(s, " ")
	s = reImage.ReplaceAllString(s, " ")
	s = reMdLink.ReplaceAllString(s, "$1")
	s = reHTMLTag.ReplaceAllString(s, " ")
	// Strip inline code ticks and emphasis wrappers.
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "#")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func isHorizontalRule(line string) bool {
	trimmed := strings.ReplaceAll(strings.TrimSpace(line), " ", "")
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	for i := 1; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func parseReadmeMetadata(repoDir string) (heading, summary string) {
	candidates := []string{"README.md", "readme.md", "Readme.md", "README.MD"}
	var content string
	var ok bool
	for _, name := range candidates {
		if content, ok = readFileHead(filepath.Join(repoDir, name)); ok {
			break
		}
	}
	if !ok || strings.TrimSpace(content) == "" {
		return "", ""
	}

	// Strip leading UTF-8 BOM and HTML comments.
	content = strings.TrimPrefix(content, "\uFEFF")
	content = reHTMLComment.ReplaceAllString(content, "")

	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	i := 0

	// Skip YAML frontmatter if present.
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for j := 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == "---" {
				i = j + 1
				break
			}
		}
	}

	inFence := false
	var paraLines []string
	flushPara := func() {
		if summary != "" || len(paraLines) == 0 {
			paraLines = nil
			return
		}
		joined := cleanMarkdownInline(strings.Join(paraLines, " "))
		paraLines = nil
		if joined != "" && len([]rune(joined)) >= 4 {
			summary = joined
		}
	}

	for ; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)

		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			flushPara()
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if trimmed == "" {
			flushPara()
			if heading != "" && summary != "" {
				break
			}
			continue
		}
		if isHorizontalRule(trimmed) {
			flushPara()
			continue
		}
		// ATX heading.
		if strings.HasPrefix(trimmed, "#") {
			flushPara()
			if heading == "" && strings.HasPrefix(trimmed, "# ") {
				cleaned := cleanMarkdownInline(strings.TrimSpace(trimmed[2:]))
				if cleaned != "" && len([]rune(cleaned)) <= maxSuggestedNameLen {
					heading = cleaned
				}
			}
			continue
		}
		// Skip tables and list items when searching for a prose summary paragraph.
		if strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			flushPara()
			continue
		}
		// Strip leading blockquote marker for tagline blockquotes.
		if strings.HasPrefix(trimmed, ">") {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
		}
		if cleanMarkdownInline(trimmed) == "" {
			// Badge-only or HTML-only line.
			continue
		}
		if summary == "" {
			paraLines = append(paraLines, trimmed)
		}
	}
	flushPara()
	return heading, summary
}

func parseManifestMetadata(repoDir string) (name, desc string) {
	// 1. package.json
	if raw, ok := readFileHead(filepath.Join(repoDir, "package.json")); ok {
		var pkg struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		if json.Unmarshal([]byte(raw), &pkg) == nil {
			n := strings.TrimSpace(pkg.Name)
			if strings.HasPrefix(n, "@") {
				if slash := strings.IndexByte(n, '/'); slash >= 0 && slash+1 < len(n) {
					n = n[slash+1:]
				}
			}
			if n != "" {
				name = n
			}
			if d := strings.TrimSpace(pkg.Description); d != "" {
				desc = d
			}
			if name != "" {
				return name, desc
			}
		}
	}

	// 2. Cargo.toml
	if raw, ok := readFileHead(filepath.Join(repoDir, "Cargo.toml")); ok {
		n, d := parseTOMLSectionFields(raw, "package")
		if n != "" {
			name = n
		}
		if desc == "" && d != "" {
			desc = d
		}
		if name != "" {
			return name, desc
		}
	}

	// 3. go.mod
	if raw, ok := readFileHead(filepath.Join(repoDir, "go.mod")); ok {
		sc := bufio.NewScanner(strings.NewReader(raw))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if after, ok := strings.CutPrefix(line, "module "); ok {
				mod := strings.Trim(strings.TrimSpace(after), `"`)
				if idx := strings.Index(mod, "//"); idx >= 0 {
					mod = strings.TrimSpace(mod[:idx])
				}
				if mod != "" {
					name = goModShortName(mod)
					break
				}
			}
		}
		if name != "" {
			return name, desc
		}
	}

	// 4. pyproject.toml
	if raw, ok := readFileHead(filepath.Join(repoDir, "pyproject.toml")); ok {
		n, d := parseTOMLSectionFields(raw, "project")
		if n == "" {
			n2, d2 := parseTOMLSectionFields(raw, "tool.poetry")
			if n == "" {
				n = n2
			}
			if d == "" {
				d = d2
			}
		}
		if n != "" {
			name = n
		}
		if desc == "" && d != "" {
			desc = d
		}
	}

	return name, desc
}

var reMajorVersionSeg = regexp.MustCompile(`^v[2-9][0-9]*$`)

func goModShortName(mod string) string {
	parts := strings.Split(strings.Trim(mod, "/"), "/")
	if len(parts) == 0 {
		return ""
	}
	last := parts[len(parts)-1]
	if reMajorVersionSeg.MatchString(last) && len(parts) >= 2 {
		last = parts[len(parts)-2]
	}
	return last
}

// parseTOMLSectionFields extracts simple string `name` and `description` values from a named
// TOML table (e.g. [package], [project], [tool.poetry]) without external dependencies.
func parseTOMLSectionFields(raw, section string) (name, desc string) {
	sc := bufio.NewScanner(strings.NewReader(raw))
	inSection := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			inSection = (sec == section)
			continue
		}
		if !inSection {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:eq])
		if k != "name" && k != "description" {
			continue
		}
		v := parseTOMLStringValue(strings.TrimSpace(line[eq+1:]))
		if k == "name" && name == "" {
			name = v
		}
		if k == "description" && desc == "" {
			desc = v
		}
		if name != "" && desc != "" {
			break
		}
	}
	return name, desc
}

func parseTOMLStringValue(v string) string {
	if len(v) < 2 {
		return ""
	}
	quote := v[0]
	if quote != '"' && quote != '\'' {
		return ""
	}
	// Strip inline comment after closing quote.
	end := -1
	escaped := false
	for i := 1; i < len(v); i++ {
		if escaped {
			escaped = false
			continue
		}
		if quote == '"' && v[i] == '\\' {
			escaped = true
			continue
		}
		if v[i] == quote {
			end = i
			break
		}
	}
	if end <= 0 {
		return ""
	}
	return strings.TrimSpace(v[1:end])
}

func truncateSummary(s string, maxRunes int) string {
	s = reMultiSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	cut := string(runes[:maxRunes-1])
	if sp := strings.LastIndexByte(cut, ' '); sp > maxRunes/2 {
		cut = cut[:sp]
	}
	return strings.TrimRight(cut, " ,;:-") + "…"
}
