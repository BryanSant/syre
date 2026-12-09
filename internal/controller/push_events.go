package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
	"github.com/BryanSant/syre/internal/textutil"
)

// What reaches devices as Web Push (SYR-Z15J6): a session waiting for you, failed or
// completed (never scratch sessions or shells, like the page alerts), and questions: a P1
// one (its session works a P1 issue) at once, any other once it has blocked longer
// than push_question_after_minutes (default 15). One notification per session or
// question: repeats replace it.

// settingPushQuestionAfter is the minutes a question may block before it is pushed.
const settingPushQuestionAfter = "push_question_after_minutes"

const defaultPushQuestionAfter = 15 * time.Minute

// pushTaskTransition pushes a task's move to waiting, failed or completed.
func (h *Hub) pushTaskTransition(t store.Task, from protocol.TaskStatus) {
	if m, ok := taskTransitionPush(t, from); ok {
		h.notifyDevices(m)
	}
}

// taskTransitionPush is the notification for a task's move from status from, if any.
func taskTransitionPush(t store.Task, from protocol.TaskStatus) (pushMessage, bool) {
	if t.Origin == protocol.TaskOriginScratch || t.Agent == "shell" || t.SessionKind == "terminal" || from == t.Status {
		return pushMessage{}, false
	}
	name := cmp.Or(t.Title, t.SID)
	m := pushMessage{URL: "/work/" + t.SID, Tag: "session:" + t.ID}
	switch t.Status {
	case protocol.TaskStatusWaitingInput:
		m.Category, m.Title, m.Body, m.Urgency = PushWaiting, name+" waits for you", cmp.Or(t.Narration, t.Agent+" needs your input"), webpush.UrgencyHigh
	case protocol.TaskStatusFailed:
		m.Category, m.Title, m.Body = PushFailed, name+" failed", cmp.Or(textutil.EllipsizeRunes(textutil.FirstLine(t.Summary), 160), t.Agent+" stopped with an error")
	case protocol.TaskStatusCompleted:
		// An observed session takes its title from its first prompt: one with neither a
		// title nor a summary was opened (or cleared) and closed without being used.
		if t.Origin == protocol.TaskOriginExternal && strings.TrimSpace(t.Title) == "" && strings.TrimSpace(t.Summary) == "" {
			return pushMessage{}, false
		}
		m.Category, m.Title, m.Body, m.Urgency = PushCompleted, name+" is done", cmp.Or(textutil.EllipsizeRunes(textutil.FirstLine(t.Summary), 160), t.Agent+" finished"), webpush.UrgencyLow
	case protocol.TaskStatusQueued, protocol.TaskStatusAssigned, protocol.TaskStatusRunning, protocol.TaskStatusIdle, protocol.TaskStatusSuspended, protocol.TaskStatusCanceled:
		fallthrough
	default:
		return pushMessage{}, false
	}
	return m, true
}

// pushChatTransition pushes an agent chat that needs you or failed.
func (h *Hub) pushChatTransition(cs store.ChatSession, from protocol.ChatStatus) {
	if cs.Status == from || cs.QuestionID != "" {
		return
	}
	name := cmp.Or(cs.Title, cs.SID)
	m := pushMessage{URL: "/work/" + cs.SID, Tag: "session:" + cs.ID}
	switch cs.Status {
	case protocol.ChatStatusAwaitingDecision:
		m.Category, m.Title, m.Body, m.Urgency = PushWaiting, name+" waits for you", cs.Agent+" needs your answer", webpush.UrgencyHigh
	case protocol.ChatStatusFailed:
		m.Category, m.Title, m.Body = PushFailed, name+" failed", cs.Agent+" stopped with an error"
	case protocol.ChatStatusStarting, protocol.ChatStatusReady, protocol.ChatStatusIdle, protocol.ChatStatusWorking,
		protocol.ChatStatusDone, protocol.ChatStatusDormant, protocol.ChatStatusCancelled, protocol.ChatStatusSuspended,
		protocol.ChatStatusReleased, "":
		return
	}
	h.notifyDevices(m)
}

// pushedQuestionsSetting keeps the open questions already pushed (a JSON list of ids),
// so a hub restart does not push them again.
const pushedQuestionsSetting = "push_questions_sent"

// pushQuestionsLimit is how many open questions one sweep reads.
const pushQuestionsLimit = 200

// pushQuestions tracks the questions already pushed and the credential warnings sent.
type pushQuestions struct {
	mu sync.Mutex
	// sent: the open questions pushed (loaded from pushedQuestionsSetting on the first
	// sweep; answered ones drop out).
	sent   map[string]bool
	loaded bool
	// credWarned: when each credential's expiry warning was last pushed.
	credWarned map[string]time.Time
}

// pushQuestionsLoop escalates pending questions every 30 seconds.
func (h *Hub) pushQuestionsLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.pushQuestionSweep(ctx, time.Now())
		}
	}
}

// pushQuestionSweep pushes the pending questions due: P1 ones at once, others once they
// have blocked longer than the threshold. Each question is pushed once.
func (h *Hub) pushQuestionSweep(ctx context.Context, now time.Time) int {
	if h.store == nil {
		return 0
	}
	after := defaultPushQuestionAfter
	if raw, _, err := h.store.GetSetting(ctx, settingPushQuestionAfter); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
			after = time.Duration(n) * time.Minute
		}
	}
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionOpen}, Limit: pushQuestionsLimit})
	if err != nil {
		return 0
	}
	pq := &h.pushedQuestions
	pq.mu.Lock()
	defer pq.mu.Unlock()
	if !pq.loaded {
		raw, _, err := h.store.GetSetting(ctx, pushedQuestionsSetting)
		if err != nil {
			return 0 // not knowing what was pushed, push nothing yet
		}
		var ids []string
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &ids); err != nil {
				h.logger.Warn("unreadable pushed-questions list; starting over", "err", err)
			}
		}
		pq.sent = make(map[string]bool, len(ids))
		for _, id := range ids {
			pq.sent[id] = true
		}
		pq.loaded = true
	}
	sent := maps.Clone(pq.sent)
	pushed := 0
	for _, q := range qs {
		if sent[q.ID] || q.SnoozedUntil != nil && q.SnoozedUntil.After(now) {
			continue
		}
		p1 := h.questionIsP1(ctx, q)
		if !p1 && now.Sub(q.BlockedSince) < after {
			continue
		}
		title := "A question waits for you"
		if p1 {
			title = "P1: a question waits for you"
		}
		h.notifyDevices(pushMessage{Category: PushQuestion, Title: title, Body: textutil.EllipsizeRunes(textutil.FirstLine(q.Prompt), 160), URL: "/inbox/" + q.SID,
			Tag: "question:" + q.ID, Urgency: webpush.UrgencyHigh})
		sent[q.ID] = true
		pushed++
	}
	if len(qs) < pushQuestionsLimit {
		// Every open question was read: the ones no longer open drop out.
		open := make(map[string]bool, len(qs))
		for _, q := range qs {
			open[q.ID] = true
		}
		maps.DeleteFunc(sent, func(id string, _ bool) bool { return !open[id] })
	}
	if !maps.Equal(sent, pq.sent) {
		pq.sent = sent
		ids := slices.Sorted(maps.Keys(sent))
		raw, _ := json.Marshal(ids)
		if err := h.store.SetSettings(ctx, map[string]string{pushedQuestionsSetting: string(raw)}); err != nil {
			h.logger.Warn("save pushed questions failed", "err", err)
		}
	}
	return pushed
}

// questionIsP1 reports a question whose session works a P1 issue.
func (h *Hub) questionIsP1(ctx context.Context, q store.Question) bool {
	issueID := ""
	if q.ChatID != "" {
		if cs, err := h.store.GetChatSession(ctx, q.ChatID); err == nil {
			issueID = cs.IssueID
		}
	}
	if issueID == "" && q.TaskID != "" {
		if t, err := h.store.GetTask(ctx, q.TaskID); err == nil {
			issueID = t.IssueID
		}
	}
	if issueID == "" {
		return false
	}
	tk, err := h.store.GetIssue(ctx, issueID)
	return err == nil && strings.EqualFold(tk.Priority, "P1")
}

// pushCredentialExpired notifies devices when a subscription's auth expires or
// its OAuth refresh token is rejected, so the user can reconnect before sessions stall.
func (h *Hub) pushCredentialExpired(profileID, provider, name, reason string) {
	label := cmp.Or(strings.TrimSpace(name), subscription.AgentName(provider))
	body := cmp.Or(textutil.EllipsizeRunes(textutil.FirstLine(reason), 160), "Sign in again so chats and runs can continue.")
	h.notifyDevices(pushMessage{
		Category: PushWaiting,
		Title:    label + " needs reauthorization",
		Body:     body,
		URL:      "/settings#settings-credentials",
		Tag:      "cred:" + profileID,
		Urgency:  webpush.UrgencyHigh,
	})
}

// pushCredentialExpiring notifies devices at most once every 12 hours when a
// non-refreshable subscription is approaching expiry.
func (h *Hub) pushCredentialExpiring(profileID, provider, name string, expiresAt time.Time) {
	key := "cred-expiring:" + profileID
	now := time.Now().UTC()
	h.pushedQuestions.mu.Lock()
	if h.pushedQuestions.credWarned == nil {
		h.pushedQuestions.credWarned = map[string]time.Time{}
	}
	if last, ok := h.pushedQuestions.credWarned[key]; ok && now.Sub(last) < 12*time.Hour {
		h.pushedQuestions.mu.Unlock()
		return
	}
	h.pushedQuestions.credWarned[key] = now
	h.pushedQuestions.mu.Unlock()

	label := cmp.Or(strings.TrimSpace(name), subscription.AgentName(provider))
	title, body := label+" sign-in expired", "Sign in again so chats and runs can continue."
	if rem := time.Until(expiresAt).Round(time.Minute); rem > 0 {
		title, body = label+" sign-in expires soon", "Expires in "+rem.String()+". Reconnect soon to avoid interrupting sessions."
	}
	h.notifyDevices(pushMessage{
		Category: PushWaiting,
		Title:    title,
		Body:     body,
		URL:      "/settings#settings-credentials",
		Tag:      "cred:" + profileID,
		Urgency:  webpush.UrgencyNormal,
	})
}
