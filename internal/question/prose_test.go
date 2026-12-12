package question

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestDetectProseQuestion(t *testing.T) {
	t.Parallel()

	longCompletion := strings.Repeat("All tests pass and the refactor is complete across every package. ", 5)

	cases := []struct {
		name        string
		text        string
		wantMatch   bool
		wantRule    ProseRule
		wantPrompt  string
		wantContext string // substring expected in Context ("" means Context must be empty)
	}{
		{
			name:       "simple trailing question",
			text:       "Want me to go ahead?",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Want me to go ahead?",
		},
		{
			name:        "question followed by reasoning in same paragraph",
			text:        "Should I continue? I think it is the correct thing to do.",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Should I continue?",
			wantContext: "I think it is the correct thing to do.",
		},
		{
			name:       "inline code holding '?' and '.' does not shift the prompt",
			text:       "I ran `rg 'TODO?' main.go`. Should I delete the stale `cfg.v1` keys? They are unused.",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Should I delete the stale `cfg.v1` keys?",
		},
		{
			name:        "question followed by reasoning in next paragraph",
			text:        "Should I continue?\n\nI think it is the correct thing to do.",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Should I continue?",
			wantContext: "I think it is the correct thing to do.",
		},
		{
			name:        "question followed by numbered option list",
			text:        "Which approach do you prefer?\n\n1. Option A — keep the old format\n2. Option B — migrate all rows",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Which approach do you prefer?",
			wantContext: "2. Option B",
		},
		{
			name:        "question followed by list and trailing recommendation",
			text:        "Which approach do you prefer?\n\n- Option A: fast\n- Option B: thorough\n\nI recommend Option A.",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Which approach do you prefer?",
			wantContext: "I recommend Option A.",
		},
		{
			name:       "bold markdown question",
			text:       "I prepared the patch.\n\n**Should I commit and push?**",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Should I commit and push?",
		},
		{
			name:        "question followed by parenthetical aside",
			text:        "Want me to push? (I can also open a PR.)",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Want me to push?",
			wantContext: "open a PR",
		},
		{
			name:       "whole parenthetical question at end",
			text:       "(Should I also update the docs?)",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "(Should I also update the docs?)",
		},
		{
			name:       "handoff without question mark: let me know",
			text:       "I found two ways to fix this. Let me know how you'd like to proceed.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Let me know how you'd like to proceed.",
		},
		{
			name:       "handoff without question mark: please confirm",
			text:       "The migration drops the legacy index. Please confirm before I run it.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Please confirm before I run it.",
		},
		{
			name:       "handoff without question mark: waiting for approval",
			text:       "Everything is staged. Waiting for your approval to deploy.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Waiting for your approval to deploy.",
		},
		{
			name:       "handoff without question mark: reply with",
			text:       "Reply with 1 or 2 to continue.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Reply with 1 or 2 to continue.",
		},
		{
			name:       "handoff without question mark: go-ahead",
			text:       "Give me the go-ahead and I will merge the PR.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Give me the go-ahead and I will merge the PR.",
		},
		{
			name:      "plain declarative completion",
			text:      "All tests pass and the change is ready.",
			wantMatch: false,
		},
		{
			name:      "question mark only in fenced code block",
			text:      "Updated the interface:\n\n```ts\ninterface Foo {\n  bar?: string;\n  ok: boolean;\n}\n```\n\nDone.",
			wantMatch: false,
		},
		{
			name:      "question mark only in inline code",
			text:      "Changed `foo?: string` and `a ? b : c` to match the new schema.",
			wantMatch: false,
		},
		{
			name:      "question mark only in URL query string",
			text:      "Opened https://example.com/pr/123?tab=files&w=1 — all checks are green.",
			wantMatch: false,
		},
		{
			name:      "question mark only in markdown link target",
			text:      "See [the PR diff](https://example.com/pr/123?w=1) for full details.",
			wantMatch: false,
		},
		{
			name:      "question mark only in blockquote",
			text:      "> Should we fix this flaky test?\n\nFixed the race condition and verified with 50 runs.",
			wantMatch: false,
		},
		{
			name:      "early rhetorical question followed by long completion paragraph",
			text:      "Why did the build fail? Because the lockfile was stale.\n\n" + longCompletion,
			wantMatch: false,
		},
		{
			name:      "mid-sentence parenthetical question",
			text:      "I fixed the flaky test (why did it fail? race condition) and all checks pass.",
			wantMatch: false,
		},
		{
			name:      "markdown heading question followed by answer and bullets",
			text:      "### 2. Was this caused because Google logged you out?\n\n**No.** It was caused by restarting the worker:\n\n- Restarting syred severed the connection.\n- Clicking Retry succeeded before re-auth.",
			wantMatch: false,
		},
		{
			name:      "markdown heading question without blank line before answer",
			text:      "### Did we just get lucky?\n**Yes, mostly.** The build had already finished before the restart.",
			wantMatch: false,
		},
		{
			name:      "self-answered rhetorical question in prose",
			text:      "Was this caused by an auth expiry? No. The daemon was restarted mid-turn.",
			wantMatch: false,
		},
		{
			name:      "self-answered rhetorical question across paragraphs",
			text:      "Did the migration break existing rows?\n\nNot quite — only rows without a default value were affected.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with Note and let me know offer",
			text:      "All subtasks are complete and verified.\n\nNote: Epic ih4xv9 still has 3 child issues in todo — let me know if you'd like me to move them to backlog.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with bold Note",
			text:      "Deployed to staging.\n\n**Note:** The legacy flag is still enabled; let me know how you want to schedule cleanup.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with FYI",
			text:      "Tests are green.\n\nFYI: There are two unused fixtures left in testdata — let me know if you want me to remove them.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with Aside",
			text:      "Merged the fix.\n\nAside: Let me know if you'd like any follow-up benchmarks.",
			wantMatch: false,
		},
		{
			name:      "trailing soft offer after completed summary without question mark",
			text:      "I implemented the parser changes and all unit tests pass. Let me know if you'd like me to open a PR.",
			wantMatch: false,
		},
		{
			name:      "trailing polite closing let me know if you need anything else",
			text:      "The migration succeeded and the service is healthy.\n\nLet me know if you need anything else.",
			wantMatch: false,
		},
		{
			name:       "Note paragraph with explicit confirmation request still triggers",
			text:       "Prepared the schema migration.\n\nNote: This drops the legacy index. Please confirm before I run it.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Please confirm before I run it.",
		},
		{
			name:       "Note paragraph with explicit question mark still triggers",
			text:       "All subtasks are done.\n\nNote: Should I move the remaining child issues of ih4xv9 to backlog?",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Note: Should I move the remaining child issues of ih4xv9 to backlog?",
		},
		{
			name:       "real blocking handoff choosing between options still triggers",
			text:       "I'm paused on the schema choice. Let me know which option you prefer.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Let me know which option you prefer.",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := detectProseQuestion(c.text)
			if ok != c.wantMatch {
				t.Fatalf("detectProseQuestion(%q) matched=%v (%+v), want %v", c.text, ok, got, c.wantMatch)
			}
			if !c.wantMatch {
				return
			}
			if got.Rule != c.wantRule {
				t.Errorf("rule = %q, want %q", got.Rule, c.wantRule)
			}
			if got.Prompt != c.wantPrompt {
				t.Errorf("prompt = %q, want %q", got.Prompt, c.wantPrompt)
			}
			if c.wantContext != "" && !strings.Contains(got.Context, c.wantContext) {
				t.Errorf("context = %q, want substring %q", got.Context, c.wantContext)
			}
		})
	}
}

// The walk back for a turn's last answer stops where the turn began: at the note of a
// turn Syre started as at a user's message, so the turn before is not read as this one's.
func TestTurnAssistantTextStopsAtASyreStartedTurn(t *testing.T) {
	t.Parallel()
	s, st := newTestService(t)
	chat := newTestChat(t, st, "orchestrator")
	seq := int64(0)
	add := func(ev protocol.AgentChatEvent) {
		t.Helper()
		seq++
		ev.ChatID, ev.Seq = chat.ID, seq
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendChatEvent(t.Context(), store.ChatEvent{ChatID: chat.ID, Seq: seq, TurnID: ev.TurnID, Kind: ev.Kind, JSON: string(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	end := func() protocol.AgentChatEvent {
		return protocol.AgentChatEvent{ChatID: chat.ID, Seq: seq + 1, Kind: protocol.EventTurnEnd}
	}
	// A turn that was cut off with its answer and no turn end, then a turn Syre started.
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "ship it"})
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "Shall I push?"})
	add(protocol.AgentChatEvent{Kind: protocol.EventSyreNote, Text: "[SYRE PULSE | autopilot on | 14:32]", StartsTurn: true})
	if got := s.TurnAssistantText(t.Context(), chat.ID, end()); got != "" {
		t.Fatalf("a Syre-started turn with no answer = %q, want none", got)
	}
	// A note that goes with the turn starts nothing: the walk passes it.
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "No action needed."})
	add(protocol.AgentChatEvent{Kind: protocol.EventSyreNote, Text: "[Syre] steered in"})
	if got := s.TurnAssistantText(t.Context(), chat.ID, end()); got != "No action needed." {
		t.Fatalf("the Syre-started turn's answer = %q, want %q", got, "No action needed.")
	}
}

// A rich final assistant message (URL, markdown table, fenced code, option list, recommendation,
// question) preserves the entire verbatim Markdown in Context even though detection stays
// focused on the closing tail.
func TestProsePreservesFullFinalMessageContext(t *testing.T) {
	t.Parallel()
	msg := strings.Join([]string{
		"I've made two clickable mockups of the sign-in dialog, side by side: https://claude.ai/artifact/DBKinvE9iY1PTTabX9BqSH",
		"",
		"| Flow | Steps |",
		"| --- | --- |",
		"| Codex, Copilot | 1 Copy code -> 2 Approve -> 3 Waiting |",
		"| Claude, Antigravity | 1 Sign in -> 2 Paste code |",
		"",
		"```tsx",
		"export function ReloginDialog() { return null; }",
		"```",
		"",
		"The two versions:",
		"- A, guided steps: a progress bar with finished steps folded into a green summary.",
		"- B, one step at a time: a fixed-size dialog with a numbered step track at the top.",
		"",
		"I'd pick **B**. The step track shows the whole journey from the start, and the fixed size keeps it feeling steady, which matters for a dialog people will open this often. A's green summary of finished steps would still be worth bringing into B.",
		"",
		"Which do you want, and should anything carry over from the other one? I'll then rebuild `ReloginDialog.tsx` to match.",
	}, "\n")

	m, ok := detectProseQuestion(msg)
	if !ok {
		t.Fatal("expected prose question match")
	}
	if m.Prompt != "Which do you want, and should anything carry over from the other one?" {
		t.Fatalf("prompt = %q", m.Prompt)
	}
	for _, want := range []string{
		"https://claude.ai/artifact/DBKinvE9iY1PTTabX9BqSH",
		"| Codex, Copilot | 1 Copy code -> 2 Approve -> 3 Waiting |",
		"```tsx",
		"- A, guided steps:",
		"- B, one step at a time:",
		"I'd pick **B**.",
	} {
		if !strings.Contains(m.Context, want) {
			t.Errorf("Context missing %q:\n%s", want, m.Context)
		}
	}
}
