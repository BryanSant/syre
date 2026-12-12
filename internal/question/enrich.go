package question

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Reference enrichment (PRD §5.8b): ka issue ids, PR numbers, file paths and Syre
// sids in a question become cards (title, status, short excerpt). Resolution runs after
// the question is shown and never delays it; results are cached briefly.

// refCacheTTL is how long a resolved reference is reused.
var refCacheTTL = 2 * time.Minute

// RefResolveTimeout bounds resolving one reference.
var RefResolveTimeout = 5 * time.Second

type refCacheEntry struct {
	ref store.QuestionRef
	at  time.Time
}

var (
	// ka ids: an upper-case project prefix and five Crockford base32 characters (SYR-2Q0CH).
	KaIDRe = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,9}-[0-9A-HJKMNP-TV-Z]{5})\b`)
	// PR numbers: "#123", "PR 123", "PR #123", "pull request 123".
	prRe = regexp.MustCompile(`(?i)(?:\bPR\s*#?|\bpull request\s*#?|(?:^|[\s(])#)(\d{1,6})\b`)
	// Syre sids as stored (t7qk3m, i7qk3m) or shown (T7QK3M), also as the ID of an issue's
	// ID-slug reference (I7QK3M-auth-retry): a kind prefix and 5-12 Crockford chars, no
	// hyphen. Ordinary words can have that shape ("message"), so Hub.Refs keeps only
	// the ones that name a record.
	sidRe = regexp.MustCompile(`\b((?:rq|rv|dv|pc|mc|dr|pp|t|i|c|m|p|r|h|q|o|v)[0-9a-hjkmnp-tv-z]{5,12}|(?:RQ|RV|DV|PC|MC|DR|PP|T|I|C|M|P|R|H|Q|O|V)[0-9A-HJKMNP-TV-Z]{5,12})\b`)
	// File paths: something/with/slashes.ext or name.ext with a known code extension.
	fileRe = regexp.MustCompile("(?:^|[\\s`'\"(])((?:\\.{0,2}/)?(?:[\\w.@-]+/)+[\\w.@-]+\\.[A-Za-z0-9]{1,8}|[\\w-]+\\.(?:go|ts|tsx|js|py|rs|md|sql|yaml|yml|json|toml|css|html|sh))(?::\\d+)?\\b")
)

// sidRefKinds are the sid kinds detectRefs reports, by QuestionRef kind.
var sidRefKinds = map[ids.Kind]string{ids.Task: "task", ids.Issue: "issue", ids.Chat: "chat", ids.Machine: "machine", ids.Question: "question"}

// Refs is detectRefs without the sid-shaped words that name no record: with no
// hyphen in a sid, "message" or "inspect" look like a machine or issue ID, and a ref that
// names nothing would show as a card and group unrelated questions under it.
func (s *Service) Refs(ctx context.Context, texts ...string) []store.QuestionRef {
	refs := detectRefs(texts...)
	out := refs[:0]
	for _, r := range refs {
		if kind, _, ok := ids.Parse(r.Ref); ok && sidRefKinds[kind] == r.Kind {
			if _, err := s.store.ResolveID(ctx, kind, r.Ref); err != nil {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

// detectRefs finds references in question texts (unresolved, de-duplicated, in order).
func detectRefs(texts ...string) []store.QuestionRef {
	var out []store.QuestionRef
	seen := map[string]bool{}
	add := func(kind, ref string) {
		key := kind + ":" + ref
		if seen[key] || len(out) >= 12 {
			return
		}
		seen[key] = true
		out = append(out, store.QuestionRef{Kind: kind, Ref: ref})
	}
	all := strings.Join(texts, "\n")
	for _, m := range KaIDRe.FindAllStringSubmatch(all, -1) {
		add("issue", m[1])
	}
	for _, m := range prRe.FindAllStringSubmatch(all, -1) {
		add("pr", "#"+m[1])
	}
	for _, m := range sidRe.FindAllStringSubmatch(all, -1) {
		sid := strings.ToLower(m[1])
		kind, _, ok := ids.Parse(sid)
		if !ok {
			continue
		}
		if k, ok := sidRefKinds[kind]; ok {
			add(k, sid)
		}
	}
	for _, m := range fileRe.FindAllStringSubmatch(all, -1) {
		p := strings.TrimSpace(m[1])
		if strings.Contains(p, "://") || strings.HasPrefix(p, "www.") {
			continue
		}
		add("file", p)
	}
	return out
}

// Enrich resolves a question's references and stores the cards.
func (s *Service) Enrich(ctx context.Context, id string) {
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || len(q.Refs) == 0 {
		return
	}
	resolved := make([]store.QuestionRef, len(q.Refs))
	changed := false
	calls := &chatToolCalls{s: s, chatID: q.ChatID}
	for i, r := range q.Refs {
		resolved[i] = s.resolveRefCached(ctx, q, r, calls)
		if resolved[i] != r {
			changed = true
		}
	}
	if !changed {
		return
	}
	s.mu.Lock()
	cur, err := s.store.GetQuestion(ctx, id)
	if err == nil {
		cur.Refs = resolved
		// An issue title makes a better group label; the key stays the issue id.
		err = s.store.UpdateQuestion(ctx, cur)
	}
	s.mu.Unlock()
	if err == nil {
		s.broadcastQuestion(ctx, cur)
	}
}

func (s *Service) resolveRefCached(ctx context.Context, q store.Question, r store.QuestionRef, calls *chatToolCalls) store.QuestionRef {
	key := r.Kind + ":" + r.Ref
	if r.Kind == "file" || r.Kind == "pr" {
		key += "@" + q.ChatID // relative to the asking session's repository
	}
	s.mu.Lock()
	if e, ok := s.refCache[key]; ok && time.Since(e.at) < refCacheTTL {
		s.mu.Unlock()
		return e.ref
	}
	s.mu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, RefResolveTimeout)
	out := s.resolveRef(rctx, q, r, calls)
	cancel()
	now := time.Now()
	s.mu.Lock()
	// Expired entries go as new ones come, so the cache holds only the last TTL's refs.
	for k, e := range s.refCache {
		if now.Sub(e.at) >= refCacheTTL {
			delete(s.refCache, k)
		}
	}
	s.refCache[key] = refCacheEntry{ref: out, at: now}
	s.mu.Unlock()
	return out
}

// resolveRef resolves one reference; unresolvable ones are returned as they are.
func (s *Service) resolveRef(ctx context.Context, q store.Question, r store.QuestionRef, calls *chatToolCalls) store.QuestionRef {
	switch r.Kind {
	case "issue":
		if norm := ids.Normalize(r.Ref); ids.Valid(ids.Issue, norm) {
			if tk, err := s.store.GetIssue(ctx, ids.Resolve(ctx, s.store, ids.Issue, norm)); err == nil {
				r.Title, r.Status, r.Resolved = tk.Title, string(tk.Status), true
				r.Excerpt = issueExcerpt(tk.Body)
				return r
			}
		}
		raw, err := s.kaShow(ctx, r.Ref)
		if err != nil {
			return r
		}
		var t struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Status string `json:"status"`
			Body   string `json:"body"`
		}
		if json.Unmarshal(raw, &t) != nil || t.Title == "" {
			return r
		}
		r.Title, r.Status, r.Resolved = t.Title, t.Status, true
		r.Excerpt = issueExcerpt(t.Body)
	case "pr":
		repo := s.repoSlugFor(ctx, q)
		if repo == "" {
			return r
		}
		raw, err := s.ghPRView(ctx, repo, strings.TrimPrefix(r.Ref, "#"))
		if err != nil {
			return r
		}
		var pr struct {
			Title string `json:"title"`
			State string `json:"state"`
			URL   string `json:"url"`
			Body  string `json:"body"`
		}
		if json.Unmarshal(raw, &pr) != nil || pr.Title == "" {
			return r
		}
		r.Title, r.Status, r.URL, r.Resolved = pr.Title, strings.ToLower(pr.State), pr.URL, true
		r.Excerpt = issueExcerpt(pr.Body)
	case "task":
		if t, err := s.store.GetTask(ctx, ids.Resolve(ctx, s.store, ids.Task, r.Ref)); err == nil {
			r.Title, r.Status, r.Resolved = textutil.Clip(textutil.FirstNonBlank(t.Summary, t.Prompt), 120), string(t.Status), true
			r.Excerpt = textutil.Clip(t.Prompt, 240)
		}
	case "chat":
		if cs, err := s.store.GetChatSession(ctx, ids.Resolve(ctx, s.store, ids.Chat, r.Ref)); err == nil {
			r.Title, r.Status, r.Resolved = cs.Title, string(cs.Status), true
			r.Excerpt = agentLabel(cs) + " on " + s.links.Label(ctx, cs.WorkerID)
		}
	case "machine":
		if w, err := s.store.GetWorker(ctx, ids.Resolve(ctx, s.store, ids.Machine, r.Ref)); err == nil {
			r.Title, r.Status, r.Resolved = w.Name, string(w.Status), true
			r.Excerpt = strings.TrimSpace(w.OS + " " + w.Arch)
		}
	case "question":
		if other, err := s.store.GetQuestion(ctx, ids.Resolve(ctx, s.store, ids.Question, r.Ref)); err == nil {
			r.Title, r.Status, r.Resolved = textutil.Clip(other.Prompt, 120), string(other.Status), true
		}
	case "file":
		if desc := fileActivity(calls.get(ctx), r.Ref); desc != "" {
			r.Excerpt, r.Resolved = desc, true
			r.Title = r.Ref
		}
	}
	return r
}

// issueExcerpt takes the first meaningful paragraph of an issue or PR body.
func issueExcerpt(body string) string {
	for _, para := range strings.Split(body, "\n\n") {
		p := strings.TrimSpace(para)
		if p == "" || strings.HasPrefix(p, "#") || strings.HasPrefix(p, "<!--") {
			continue
		}
		return textutil.Clip(p, 280)
	}
	return ""
}

// repoSlugFor returns owner/repo of the GitHub repository the asking session works in
// when linked to a registered repo via a task, or "".
func (s *Service) repoSlugFor(ctx context.Context, q store.Question) string {
	if q.TaskID != "" {
		if t, err := s.store.GetTask(ctx, q.TaskID); err == nil && t.RepoID != "" {
			if r, err := s.store.GetRepo(ctx, t.RepoID); err == nil {
				return githubSlug(r.RemoteURL)
			}
		}
	}
	return ""
}

var githubRe = regexp.MustCompile(`github\.com[:/]([\w.-]+)/([\w.-]+?)(?:\.git)?/?$`)

func githubSlug(remote string) string {
	m := githubRe.FindStringSubmatch(strings.TrimSpace(remote))
	if m == nil {
		return ""
	}
	return m[1] + "/" + m[2]
}

// chatToolCalls are a chat's tool-call events (a call's updates included), read once per
// enrichment however many file refs the question has.
type chatToolCalls struct {
	s      *Service
	chatID string
	loaded bool
	calls  []*protocol.AgentToolCall
}

func (c *chatToolCalls) get(ctx context.Context) []*protocol.AgentToolCall {
	if c.loaded {
		return c.calls
	}
	c.loaded = true
	evs, err := c.s.store.ListChatEventsBefore(ctx, c.chatID, 0, chatEventScanLimit)
	if err != nil {
		return nil
	}
	for _, e := range evs {
		if e.Kind != protocol.EventToolCall {
			continue
		}
		var ev protocol.AgentChatEvent
		if json.Unmarshal([]byte(e.JSON), &ev) != nil || ev.ToolCall == nil {
			continue
		}
		c.calls = append(c.calls, ev.ToolCall)
	}
	return c.calls
}

// fileActivity describes what the asking session did with a file ("edited 2× in this
// session"), from its tool calls.
func fileActivity(calls []*protocol.AgentToolCall, path string) string {
	clean := strings.TrimPrefix(path, "./")
	if i := strings.LastIndex(clean, ":"); i > 0 && strings.Trim(clean[i+1:], "0123456789") == "" {
		clean = clean[:i]
	}
	counts := map[protocol.ToolCallKind]int{}
	seen := map[string]bool{}
	for _, tc := range calls {
		if seen[tc.ID] {
			continue
		}
		match := false
		for _, p := range tc.Paths {
			if p == clean || strings.HasSuffix(p, "/"+clean) {
				match = true
			}
		}
		if !match && !strings.Contains(tc.Input, clean) {
			continue
		}
		seen[tc.ID] = true
		kind := tc.Kind
		if kind == "" {
			kind = protocol.ToolOther
		}
		counts[kind]++
	}
	var parts []string
	for _, k := range []protocol.ToolCallKind{protocol.ToolEdit, protocol.ToolRead, protocol.ToolExecute, protocol.ToolSearch, protocol.ToolOther} {
		if n := counts[k]; n > 0 {
			verb := map[protocol.ToolCallKind]string{protocol.ToolEdit: "edited", protocol.ToolRead: "read", protocol.ToolExecute: "used in commands", protocol.ToolSearch: "searched", protocol.ToolOther: "touched"}[k]
			parts = append(parts, fmt.Sprintf("%s %d×", verb, n))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return textutil.Capitalize(strings.Join(parts, ", ")) + " in this session"
}
