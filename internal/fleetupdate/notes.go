package fleetupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// --- interrupted sessions -----------------------------------------------------------

// recordInterrupted keeps a note for every chat the update stopped mid-work and the
// tasks it stopped.
func (u *Service) recordInterrupted(ctx context.Context, workerID string, st protocol.WorkerUpdateStatus) {
	u.mu.Lock()
	for _, t := range st.InterruptedTasks {
		u.stopped[t] = true
	}
	u.mu.Unlock()
	if len(st.Interrupted) == 0 {
		return
	}
	machine := u.links.Label(ctx, workerID)
	at := u.now()
	u.mu.Lock()
	defer u.mu.Unlock()
	notes := u.loadNotes(ctx)
	for _, a := range st.Interrupted {
		if a.ChatID == "" {
			continue
		}
		notes[a.ChatID] = interruptNote(u.notePrefix, a, st.Version, at, machine)
	}
	u.saveNotes(ctx, notes)
}

// loadNotes reads the interrupted chats' notes (chat id → note).
func (u *Service) loadNotes(ctx context.Context) map[string]string {
	notes := map[string]string{}
	if raw, _, _ := u.store.GetSetting(ctx, updateNotesSetting); raw != "" {
		_ = json.Unmarshal([]byte(raw), &notes)
	}
	return notes
}

// saveNotes stores the notes; callers hold u.mu or call it where no other goroutine
// touches notesPending at the same time (it is a hint, re-read on the next check).
func (u *Service) saveNotes(ctx context.Context, notes map[string]string) {
	raw, _ := json.Marshal(notes)
	_ = u.store.SetSettings(ctx, map[string]string{updateNotesSetting: string(raw)})
	u.notesPending = len(notes) > 0
}

// TakeNote returns and forgets the update note of a chat ("" when none).
func (u *Service) TakeNote(ctx context.Context, chatID string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.notesPending {
		return ""
	}
	notes := u.loadNotes(ctx)
	n, ok := notes[chatID]
	if !ok {
		return ""
	}
	delete(notes, chatID)
	u.saveNotes(ctx, notes)
	return n
}

// interruptNote is the message an interrupted chat resumes with: what the update cut off.
// prefix marks it as Syre's note.
func interruptNote(prefix string, a protocol.SessionActivity, version string, at time.Time, machine string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s Syre restarted %s at %s to update to %s.", prefix, machine, at.Local().Format("15:04"), version)
	switch {
	case a.Label != "":
		fmt.Fprintf(&b, " Your previous turn was interrupted during: %s.", strings.TrimSuffix(a.Label, "."))
	case a.Tool != "":
		fmt.Fprintf(&b, " Your previous turn was interrupted while running %s.", a.Tool)
	case a.State == protocol.ActivityWorking || a.State == protocol.ActivityThinking || a.State == protocol.ActivitySpeaking:
		b.WriteString(" Your previous turn was interrupted.")
	}
	var shells, subs []string
	for _, j := range a.Nodes {
		if j.Finished() {
			continue
		}
		label := strings.TrimSpace(textutil.FirstNonBlank(j.Title, j.Command, j.ID))
		if j.Kind == protocol.NodeServer {
			continue
		}
		if j.IsAgent() {
			subs = append(subs, label)
		} else {
			shells = append(shells, label)
		}
	}
	if len(shells) > 0 {
		fmt.Fprintf(&b, " Background shells that were stopped: %s.", quoteList(shells))
	}
	if len(subs) > 0 {
		fmt.Fprintf(&b, " Sub-agents that did not finish: %s.", quoteList(dedupe(subs)))
	}
	b.WriteString(" Check the working tree and any partial results, then continue where you left off.")
	return b.String()
}

// quoteList joins the non-empty items as code spans ("(unnamed)" when none).
func quoteList(items []string) string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s == "" {
			continue
		}
		out = append(out, "`"+s+"`")
	}
	if len(out) == 0 {
		return "(unnamed)"
	}
	return strings.Join(out, ", ")
}

// dedupe returns in without repeats, in first-seen order.
func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// resumeInterrupted continues every chat on a machine that an update stopped mid-turn:
// with auto-resume on, at once with the note; otherwise the note waits for the user's
// next message (the chat runtime prepends it, TakeNote).
func (u *Service) resumeInterrupted(ctx context.Context, workerID string) {
	if !u.settings(ctx).AutoResume {
		return
	}
	notes := u.loadNotes(ctx)
	if len(notes) == 0 {
		return
	}
	for chatID := range notes {
		cs, err := u.store.GetChatSession(ctx, chatID)
		if err != nil {
			u.TakeNote(ctx, chatID)
			continue
		}
		if cs.WorkerID != workerID {
			continue
		}
		if cs.Status == protocol.ChatStatusReleased || cs.Status == protocol.ChatStatusSuspended {
			continue // the note goes with the next message
		}
		note := u.TakeNote(ctx, chatID)
		if note == "" {
			continue
		}
		u.logger.Info("resuming a chat the update interrupted", "chat_id", chatID, "worker_id", workerID)
		rctx := cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "update", Confidence: store.ConfidenceCertain})
		if err := u.chats.Send(rctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: note}); err != nil {
			u.logger.Warn("could not resume a chat after the update", "chat_id", chatID, "err", err)
		}
	}
}

// TaskStoppedByUpdate reports (and forgets) whether an update stopped a task.
func (u *Service) TaskStoppedByUpdate(taskID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stopped[taskID] {
		delete(u.stopped, taskID)
		return true
	}
	return false
}

// --- prompts waiting for a machine --------------------------------------------------

// Hold keeps a prompt for a chat whose machine is closed for an update; it reports
// whether it did. The prompt is sent when the machine is back on the new version.
func (u *Service) Hold(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) bool {
	if cs.WorkerID == "" || !u.Closed(cs.WorkerID) {
		return false
	}
	u.mu.Lock()
	n := 0
	for _, q := range u.queued[cs.WorkerID] {
		if q.chatID == cs.ID {
			n++
		}
	}
	if n >= maxQueuedPerChat {
		u.mu.Unlock()
		return false
	}
	u.queued[cs.WorkerID] = append(u.queued[cs.WorkerID], queuedSend{chatID: cs.ID, req: req, cause: cause.From(ctx)})
	u.mu.Unlock()
	machine := u.links.Label(ctx, cs.WorkerID)
	u.chats.Emit(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventSyreNote,
		Text: fmt.Sprintf("Syre is updating %s. Your message is sent as soon as it is back on the new version.", machine)}, hubchat.EmitOpts{})
	u.Broadcast()
	return true
}

// flushQueued sends the prompts that waited for a machine.
func (u *Service) flushQueued(ctx context.Context, workerID string) {
	u.mu.Lock()
	q := u.queued[workerID]
	delete(u.queued, workerID)
	u.mu.Unlock()
	for _, s := range q {
		cs, err := u.store.GetChatSession(ctx, s.chatID)
		if err != nil {
			continue
		}
		sctx := ctx
		if !s.cause.IsZero() {
			sctx = cause.With(ctx, s.cause)
		}
		if err := u.chats.Send(sctx, cs, s.req); err != nil {
			u.logger.Warn("could not send a prompt that waited for the update", "chat_id", s.chatID, "err", err)
		}
	}
	if len(q) > 0 {
		u.Broadcast()
	}
}
