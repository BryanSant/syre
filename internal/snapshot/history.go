package snapshot

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/tokenbudget"
)

// The raw-tail replay (docs/design/snapshots.md, "Raw-tail replay"): a chat's conversation
// handed to an agent that has none of it (a fork that could not fork the agent's own
// session, a chat switched to a machine its session file could not follow it to, an agent
// session that could not be resumed and was replaced by a new one), built from the chat's
// events deterministically. No model summarizes it.

// DefaultReplayTokens is a replay's budget when the configuration sets none.
const DefaultReplayTokens = 40_000

// HistoryTurn is one turn of a replay: its entries in order, verbatim.
type HistoryTurn struct {
	// N is the turn's number in the conversation (1: its first prompt).
	N       int
	TurnID  string
	Entries []string
}

// History is a chat's conversation as a replay carries it: the newest turns that fit the
// budget (taken newest first, whole turns; the newest alone is cut to the budget from its
// start), oldest first, and how many older turns were left out.
type History struct {
	ChatSID string
	// UpTo is the turn snapshot the history ends with (0: the whole conversation).
	UpTo int
	// Turns are the turns kept; Omitted the number of older turns left out, Total all.
	Turns   []HistoryTurn
	Omitted int
	Total   int
	// Tokens is the estimate of the kept entries (tokenbudget.Estimate), Budget the cap.
	Tokens int
	Budget int
}

// History is the chat's conversation, up to the end of snapshot turn upTo (0: all of it),
// within budget tokens (0: the configured Config.ReplayTokens).
func (s *Service) History(ctx context.Context, info ChatInfo, rows []Snapshot, upTo, budget int) (History, error) {
	entries, err := s.chats.Transcript(ctx, info.ID)
	if err != nil {
		return History{}, err
	}
	return s.history(info, entries, rows, upTo, budget), nil
}

// HistoryBefore is the chat's whole conversation without turn turnID, within the
// configured budget: what the prompt of that turn needs when its agent session has none
// of the chat (the turn's own prompt and notes go with the prompt itself). carried
// reports that the turn's prompt already carries a history (a stored preamble went with
// it, shown as the turn's note), so it needs no other.
func (s *Service) HistoryBefore(ctx context.Context, info ChatInfo, turnID string) (h History, carried bool, err error) {
	entries, err := s.chats.Transcript(ctx, info.ID)
	if err != nil {
		return History{}, false, err
	}
	if turnID != "" {
		kept := entries[:0:0]
		for _, e := range entries {
			if e.TurnID != turnID {
				kept = append(kept, e)
				continue
			}
			if e.Kind == TranscriptNote && strings.HasPrefix(strings.TrimSpace(e.Text), historyOpen) {
				carried = true
			}
		}
		entries = kept
	}
	return s.history(info, entries, nil, 0, 0), carried, nil
}

// historyOpen starts a history block (Preamble).
const historyOpen = "<syre-session-history"

// history builds a History of entries (see History).
func (s *Service) history(info ChatInfo, entries []TranscriptEntry, rows []Snapshot, upTo, budget int) History {
	later := map[string]bool{}
	if upTo > 0 {
		for _, r := range rows {
			if r.Seq > upTo && r.TurnID != "" {
				later[r.TurnID] = true
			}
		}
	}
	if budget <= 0 {
		budget = cmp.Or(s.cfg.ReplayTokens, DefaultReplayTokens)
	}
	// Group the entries into turns: a user prompt starts one, and every entry of the same
	// turn id belongs to it (Syre's notes before the prompt included).
	var turns []HistoryTurn
	for _, e := range entries {
		if later[e.TurnID] {
			break
		}
		text := strings.TrimSpace(e.Text)
		if text == "" {
			continue
		}
		line := "[" + string(e.Kind) + "] " + text
		last := len(turns) - 1
		if last < 0 || (e.TurnID != turns[last].TurnID && (e.TurnID != "" || e.Kind == TranscriptUser)) {
			turns = append(turns, HistoryTurn{N: len(turns) + 1, TurnID: e.TurnID})
			last++
		}
		turns[last].Entries = append(turns[last].Entries, line)
	}
	h := History{ChatSID: info.SID, UpTo: upTo, Total: len(turns), Budget: budget}
	keep := len(turns)
	for keep > 0 {
		cost := 0
		for _, l := range turns[keep-1].Entries {
			cost += tokenbudget.Estimate(l + "\n")
		}
		if h.Tokens+cost > budget {
			break
		}
		h.Tokens += cost
		keep--
	}
	h.Turns, h.Omitted = turns[keep:], keep
	if keep == len(turns) && keep > 0 {
		// Not even the newest turn fits: its last entries that do, newest kept.
		t := turns[keep-1]
		from := len(t.Entries)
		for from > 0 && h.Tokens+tokenbudget.Estimate(t.Entries[from-1]+"\n") <= budget {
			h.Tokens += tokenbudget.Estimate(t.Entries[from-1] + "\n")
			from--
		}
		t.Entries = t.Entries[from:]
		h.Turns, h.Omitted = []HistoryTurn{t}, keep-1
	}
	return h
}

// Preamble is the history as a prompt carries it: a <syre-session-history> block whose
// first line says why (intro), a pointer line for the turns left out, then each turn kept,
// oldest first.
func (h History) Preamble(intro string) string {
	var b strings.Builder
	if h.UpTo > 0 {
		fmt.Fprintf(&b, historyOpen+" chat=%q up_to_turn=\"%d\">\n", h.ChatSID, h.UpTo)
	} else {
		fmt.Fprintf(&b, historyOpen+" chat=%q>\n", h.ChatSID)
	}
	b.WriteString(intro)
	b.WriteString("Below is that conversation, verbatim, oldest first. Continue from it.\n")
	if h.Omitted > 0 {
		fmt.Fprintf(&b, "(Older turns 1..%d of %d are left out to stay within %d tokens; chat %s has them.)\n", h.Omitted, h.Total, h.Budget, h.ChatSID)
	}
	for _, t := range h.Turns {
		fmt.Fprintf(&b, "--- turn %d\n", t.N)
		for _, l := range t.Entries {
			b.WriteString(l + "\n")
		}
	}
	b.WriteString("</syre-session-history>")
	return b.String()
}

// PutPreamble keeps a history for the chat's next prompt (TakePreamble gives it once),
// replacing one not taken yet.
func (s *Service) PutPreamble(ctx context.Context, chatID, preamble string) error {
	return s.store.PutPreamble(ctx, chatID, preamble, s.now().UTC())
}

// DropPreamble forgets a chat's history not taken yet (its agent session came along after
// all).
func (s *Service) DropPreamble(ctx context.Context, chatID string) error {
	_, err := s.TakePreamble(ctx, chatID)
	return err
}
