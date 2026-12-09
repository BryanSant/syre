package sessionmove

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// handoffNote is the prompt the agent on B starts with.
func (m *migration) handoffNote(ctx context.Context, t store.Task, repos []*migrateRepo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are continuing task %s, which moved from machine %s to %s.\n", cmp.Or(t.SID, t.ID), m.fromName, m.toName)
	fmt.Fprintf(&b, "Why it moved: %s.\n", m.reason)
	if m.category != "" {
		fmt.Fprintf(&b, "Failure category of the last run: %s.\n", m.category)
	}
	if m.res.FromOffline {
		b.WriteString("The work is as the hub last had it, at the end of the chat's latest turn it stored")
		if m.res.Note != "" {
			b.WriteString(" (" + m.res.Note + ")")
		}
		b.WriteString(".\n")
	}
	if p := strings.TrimSpace(t.Prompt); p != "" {
		fmt.Fprintf(&b, "\nThe task was:\n%s\n", textutil.EllipsizeRunes(p, 4000))
	}
	restored := func(r *migrateRepo) string {
		if len(r.uncommitted) > 0 {
			return ", with the uncommitted changes restored (none are staged)"
		}
		return ""
	}
	if len(repos) == 1 {
		r := repos[0]
		fmt.Fprintf(&b, "\nYour work tree is on branch %s at %s%s.\n", r.branch, gitutil.ShortSHA(r.state.Head), restored(r))
		if len(r.committed) > 0 || len(r.uncommitted) > 0 {
			b.WriteString("\nFiles changed so far:\n")
			writeFiles(&b, "committed", r.committed)
			writeFiles(&b, "uncommitted", r.uncommitted)
		}
		writeSkipped(&b, r)
	} else {
		fmt.Fprintf(&b, "\nYour work is in %d repos, each a checkout in its own directory:\n", len(repos))
		for _, r := range repos {
			fmt.Fprintf(&b, "- %s: branch %s at %s%s\n", r.name, r.branch, gitutil.ShortSHA(r.state.Head), restored(r))
		}
		for _, r := range repos {
			if len(r.committed) > 0 || len(r.uncommitted) > 0 {
				fmt.Fprintf(&b, "\nFiles changed so far in %s:\n", r.name)
				writeFiles(&b, "committed", r.committed)
				writeFiles(&b, "uncommitted", r.uncommitted)
			}
			writeSkipped(&b, r)
		}
	}
	if lines := m.lastUpdates(ctx, t); len(lines) > 0 {
		b.WriteString("\nThe last updates from the previous session:\n")
		for _, l := range lines {
			b.WriteString("- " + l + "\n")
		}
	}
	if s := strings.TrimSpace(t.Summary); s != "" {
		fmt.Fprintf(&b, "\nIts last summary: %s\n", textutil.Clip(s, 600))
	}
	b.WriteString("\nPick up where it left off: check the work tree, don't redo finished work, and carry on with the task.\n")
	return b.String()
}

// writeSkipped names the files too large to move.
func writeSkipped(b *strings.Builder, r *migrateRepo) {
	if len(r.state.Skipped) == 0 {
		return
	}
	names := make([]string, 0, len(r.state.Skipped))
	for _, sk := range r.state.Skipped {
		names = append(names, sk.Path)
	}
	fmt.Fprintf(b, "- too large to move, left behind on the old machine: %s\n", strings.Join(names, ", "))
}

// migrateNoteFiles caps the files listed per kind in a handoff note.
const migrateNoteFiles = 40

// writeFiles lists the files of one kind (committed, uncommitted), up to
// migrateNoteFiles of them.
func writeFiles(b *strings.Builder, kind string, files []MovedFile) {
	if len(files) == 0 {
		return
	}
	parts := make([]string, 0, min(len(files), migrateNoteFiles))
	for i, f := range files {
		if i == migrateNoteFiles {
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", f.Path, f.Status))
	}
	more := ""
	if len(files) > migrateNoteFiles {
		more = fmt.Sprintf(" and %d more", len(files)-migrateNoteFiles)
	}
	fmt.Fprintf(b, "- %s: %s%s\n", kind, strings.Join(parts, ", "), more)
}

// migrateNoteUpdates is how many of the session's last updates the note lists.
const migrateNoteUpdates = 12

// lastUpdates summarises the previous session's last turns: its milestones, tool
// calls, file edits and summaries (an issue chat's: its messages and tool calls),
// oldest first.
func (m *migration) lastUpdates(ctx context.Context, t store.Task) []string {
	st := m.svc.d.Store
	var out []string
	add := func(kind, msg string) {
		msg = textutil.Clip(strings.TrimSpace(msg), 200)
		if msg == "" || (len(out) > 0 && strings.HasSuffix(out[len(out)-1], msg)) {
			return
		}
		out = append(out, kind+": "+msg)
	}
	if evs, err := st.ListLatestEvents(ctx, t.ID, 1000); err == nil {
		for _, e := range evs {
			switch e.Kind {
			case "milestone", "tool_call", "file_edit", "summary", "waiting_input", "error":
				add(strings.ReplaceAll(e.Kind, "_", " "), e.Message)
			}
		}
	}
	if m.chat != nil {
		if evs, err := st.ListChatEventsBefore(ctx, m.chat.ID, 0, 5000); err == nil {
			for _, e := range evs {
				var ev protocol.AgentChatEvent
				if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) != nil {
					continue
				}
				switch {
				case ev.Kind == protocol.EventMessage:
					add("message", ev.Text)
				case ev.Kind == protocol.EventToolCall && ev.ToolCall != nil && ev.ToolCall.Status == protocol.ToolCompleted:
					add("tool call", ev.ToolCall.Title)
				case ev.Kind == protocol.EventError && ev.Error != nil:
					add("error", ev.Error.Message)
				}
			}
		}
	}
	if len(out) > migrateNoteUpdates {
		out = out[len(out)-migrateNoteUpdates:]
	}
	return out
}
