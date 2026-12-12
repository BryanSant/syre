package question

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Side conversations ("Discuss in a side chat", PRD §5.8b). The user asks clarifying questions
// before answering. The answerer is a read-only fork of the asking agent's session on the
// same machine and account (same conversation context), or — when the agent can't fork —
// the orchestrator's agent with a context pack. Either way it runs as a hidden agent
// chat through the normal chat machinery. The asking session stays blocked and
// undisturbed. The answerer can propose an answer ("DRAFT ANSWER: …"), and when the user
// answers it writes the summary delivered with the answer. The hidden chat is discarded
// once the question is answered or cancelled.

// SideConversationSystemPrompt is the answerer's standing instruction.
const SideConversationSystemPrompt = `You are answering a side conversation in Syre. The user is deciding how to answer a question an agent asked and wants to understand it first.
Explain plainly and concretely: what things are (name issues, PRs and files with their titles), why the decision matters now, what each option leads to, and why the recommendation was made.
You are read-only: you may read files and run read-only commands to answer, but never change anything and never act on the decision yourself.
Keep answers short (a few sentences or bullets). When you can propose an answer, end with one line exactly like:
DRAFT ANSWER: <the exact option label, or a short free-text answer>`

// summaryWait bounds how long delivery waits for the answerer's summary.
var summaryWait = 90 * time.Second

// ErrThreadBusy is returned when the answerer is still replying.
var ErrThreadBusy = errors.New("the side conversation is still answering; wait for its reply")

// threadHasUserMessages reports whether the user asked anything in the side conversation.
func (s *Service) threadHasUserMessages(ctx context.Context, questionID string) bool {
	msgs, err := s.store.ListQuestionMessages(ctx, questionID)
	if err != nil {
		return false
	}
	for _, m := range msgs {
		if m.Role == "user" {
			return true
		}
	}
	return false
}

// AskAbout sends the user's message to the question's side conversation,
// starting it (fork or orchestrator) on the first message.
func (s *Service) AskAbout(ctx context.Context, id, text string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	text = strings.TrimSpace(text)
	if text == "" {
		return store.Question{}, errors.New("type what you want to know")
	}
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	if !q.Pending() {
		s.mu.Unlock()
		return q, ErrClosed
	}
	first := q.Thread == nil || q.Thread.Discarded
	if !first && q.Thread.Status == "working" {
		s.mu.Unlock()
		return q, ErrThreadBusy
	}
	var answerer store.ChatSession
	if first {
		answerer, q.Thread, err = s.newThreadChat(ctx, q)
		if err != nil {
			s.mu.Unlock()
			return q, err
		}
	} else if answerer, err = s.store.GetChatSession(ctx, q.Thread.ChatID); err != nil {
		s.mu.Unlock()
		return q, err
	}
	q.Thread.Status = "working"
	if err := s.store.UpdateQuestion(ctx, q); err != nil {
		s.mu.Unlock()
		return q, err
	}
	_, _ = s.store.AppendQuestionMessage(ctx, store.QuestionMessage{QuestionID: q.ID, Role: "user", Text: text})
	s.mu.Unlock()
	s.broadcastQuestion(ctx, q)

	prompt := s.threadPrompt(ctx, q, text, first)
	if err := s.chats.Send(ctx, answerer, hubchat.SendRequest{SessionID: answerer.ID, Content: prompt}); err != nil {
		s.threadFailed(ctx, q.ID, err.Error())
		return s.questionByID(ctx, q.ID), err
	}
	return s.questionByID(ctx, q.ID), nil
}

// threadAsker returns the chat session metadata of the asking session: the managed chat
// for a managed question, or a synthetic snapshot built from the observed external task.
func (s *Service) threadAsker(ctx context.Context, q store.Question) (store.ChatSession, error) {
	if !isObservedQuestion(q) {
		return s.store.GetChatSession(ctx, q.ChatID)
	}
	t, err := s.store.GetTask(ctx, q.TaskID)
	if err != nil {
		return store.ChatSession{}, err
	}
	return store.ChatSession{
		TaskID:         t.ID,
		WorkerID:       t.WorkerID,
		Agent:          t.Agent,
		AccountID:      q.AccountID,
		AgentSessionID: t.ExternalID,
		Model:          t.Model,
		Cwd:            t.Workdir,
		ProjectID:      t.ProjectID,
		Title:          t.Title,
	}, nil
}

// newThreadChat creates the hidden answerer chat: a fork of the asking session when its
// agent can fork, else the orchestrator's agent. Caller holds s.mu.
func (s *Service) newThreadChat(ctx context.Context, q store.Question) (store.ChatSession, *store.QuestionThread, error) {
	asker, err := s.threadAsker(ctx, q)
	if err != nil {
		return store.ChatSession{}, nil, err
	}
	if ok, why := s.canFork(ctx, asker); ok {
		return s.createThreadChat(ctx, q, asker, store.AnswererFork, "")
	} else {
		return s.createThreadChat(ctx, q, asker, store.AnswererOrchestrator, why)
	}
}

// canFork reports whether the asking chat's session can be forked, or why not.
func (s *Service) canFork(ctx context.Context, cs store.ChatSession) (bool, string) {
	label := agentLabel(cs)
	if cs.AgentSessionID == "" {
		return false, label + " has no session to copy yet"
	}
	if !s.links.Linked(cs.WorkerID) {
		return false, s.links.Label(ctx, cs.WorkerID) + " is not connected"
	}
	a, ok := s.accounts.Lookup(ctx, cs.WorkerID, cs.Agent, cs.AccountID)
	if !ok || !a.Fork {
		return false, label + " can't fork a session"
	}
	return true, ""
}

// ReadOnlyMode returns the account's lowest-risk available approval mode (e.g. plan
// or auto), if any.
func ReadOnlyMode(a protocol.AgentAccount) protocol.ApprovalMode {
	var best protocol.ApprovalMode
	bestRisk := 1 << 30
	for _, m := range a.Approvals {
		if m.Disabled == "" && m.Risk < bestRisk {
			best, bestRisk = m.ID, m.Risk
		}
	}
	return best
}

func (s *Service) createThreadChat(ctx context.Context, q store.Question, asker store.ChatSession, answerer, note string) (store.ChatSession, *store.QuestionThread, error) {
	sid, err := s.store.NewSID(ctx, ids.Chat)
	if err != nil {
		return store.ChatSession{}, nil, err
	}
	cs := store.ChatSession{
		ID: ids.UUID(), SID: sid, Backend: store.ChatBackendAgent, Status: protocol.ChatStatusIdle,
		Title: "Side conversation about " + q.SID, QuestionID: q.ID,
	}
	if answerer == store.AnswererFork {
		if asker.ID != "" {
			cs.ForkOf = asker.ID
		} else {
			// Observed session fork: buildChatOpen resolves ForkFrom from the external task's ExternalID.
			cs.TaskID = asker.TaskID
		}
		cs.WorkerID, cs.Agent, cs.AccountID = asker.WorkerID, asker.Agent, asker.AccountID
		cs.Model, cs.Effort, cs.Cwd = asker.Model, asker.Effort, asker.Cwd
	} else {
		// The orchestrator's agent (its chat's target), else the default agent.
		if orch, ok := s.orchestrators.Current(ctx); ok && orch.ID != asker.ID {
			cs.WorkerID, cs.Agent, cs.AccountID, cs.Model = orch.WorkerID, orch.Agent, orch.AccountID, orch.Model
		} else if asker.FleetTools {
			cs.WorkerID, cs.Agent, cs.AccountID, cs.Model = asker.WorkerID, asker.Agent, asker.AccountID, asker.Model
		}
		s.chats.ResolveTarget(ctx, &cs)
		cs.Cwd = "~"
		if cs.WorkerID == asker.WorkerID && asker.Cwd != "" {
			cs.Cwd = asker.Cwd
		}
	}
	if a, ok := s.accounts.Lookup(ctx, cs.WorkerID, cs.Agent, cs.AccountID); ok {
		cs.ApprovalMode = ReadOnlyMode(a)
	}
	if cs.WorkerID == "" || cs.Agent == "" {
		return cs, nil, errors.New("no connected agent can answer a side conversation")
	}
	if cs.ProjectID == "" {
		cs.ProjectID = asker.ProjectID
	}
	if cs.ProjectID == "" {
		cs.ProjectID = store.DefaultProjectID
	}
	s.work.InitNotesCursor(ctx, &cs)
	if err := s.store.CreateChatSession(ctx, cs); err != nil {
		return cs, nil, err
	}
	return cs, &store.QuestionThread{
		ChatID: cs.ID, Answerer: answerer, Agent: cs.Agent, AccountID: cs.AccountID, WorkerID: cs.WorkerID,
		Status: "idle", Note: note, StartedAt: time.Now().UTC(),
	}, nil
}

// LiveOrchestratorChat reports whether cs is an Orchestrator chat Syre can hand work to:
// not detached (dormant) and not released to another client.
func LiveOrchestratorChat(cs store.ChatSession) bool {
	if cs.Backend != store.ChatBackendAgent || !cs.FleetTools || cs.QuestionID != "" {
		return false
	}
	switch cs.Status {
	case protocol.ChatStatusDormant, protocol.ChatStatusReleased:
		return false
	case "", protocol.ChatStatusStarting, protocol.ChatStatusReady, protocol.ChatStatusIdle, protocol.ChatStatusWorking,
		protocol.ChatStatusAwaitingDecision, protocol.ChatStatusDone, protocol.ChatStatusFailed,
		protocol.ChatStatusCanceled, protocol.ChatStatusSuspended:
	}
	return true
}

// threadPrompt is the message sent to the answerer for one user message.
func (s *Service) threadPrompt(ctx context.Context, q store.Question, text string, first bool) string {
	reminder := "(Read-only. If you can propose an answer, end with a line: DRAFT ANSWER: <exact option label or short text>.)"
	if !first {
		return "The user asks: " + text + "\n" + reminder
	}
	var b strings.Builder
	if q.Thread != nil && q.Thread.Answerer == store.AnswererFork {
		b.WriteString("[Syre side conversation] You are a read-only copy of this session. The original session is paused, waiting for the user's answer to the question you asked (below). The user asks about it before answering: answer from your context, and don't change anything.\n\n")
		b.WriteString(questionText(q))
	} else {
		b.WriteString("[Syre side conversation] An agent asked the user the question below and can't answer follow-up questions itself, so you answer for it from this context pack. Don't change anything.\n\n")
		b.WriteString(questionText(q))
		b.WriteString("\n\n")
		b.WriteString(s.contextPack(ctx, q))
	}
	b.WriteString("\n\nThe user asks: " + text + "\n" + reminder)
	return b.String()
}

// contextPack describes the asking session for the orchestrator fallback: who asked,
// where, its goal, a recent transcript excerpt and the files it touched.
func (s *Service) contextPack(ctx context.Context, q store.Question) string {
	var b strings.Builder
	var events []protocol.AgentChatEvent
	if isObservedQuestion(q) {
		t, err := s.store.GetTask(ctx, q.TaskID)
		if err != nil {
			return ""
		}
		fmt.Fprintf(&b, "Asked by: %s in observed session %s (%q) on %s, working directory %s.\n",
			t.Agent, t.SID, t.Title, s.links.Label(ctx, t.WorkerID), t.Workdir)
		if s.observed != nil {
			if tr, terr := s.observed.Transcript(ctx, t.ID); terr == nil && tr.Available {
				events = tr.Events
			}
		}
	} else {
		cs, err := s.store.GetChatSession(ctx, q.ChatID)
		if err != nil {
			return ""
		}
		fmt.Fprintf(&b, "Asked by: %s in chat %s (%q) on %s, working directory %s.\n", agentLabel(cs), cs.SID, cs.Title, s.links.Label(ctx, cs.WorkerID), cs.Cwd)
		evs, err := s.store.ListChatEventsBefore(ctx, cs.ID, 0, chatEventScanLimit)
		if err != nil {
			return b.String()
		}
		events = make([]protocol.AgentChatEvent, 0, len(evs))
		for _, e := range evs {
			var ev protocol.AgentChatEvent
			if json.Unmarshal([]byte(e.JSON), &ev) == nil {
				events = append(events, ev)
			}
		}
	}
	var goal string
	var lines []string
	files := map[string]bool{}
	var fileOrder []string
	for _, ev := range events {
		switch ev.Kind {
		case protocol.EventUserMessage:
			t := ev.Text
			if strings.HasPrefix(t, hubchat.NotePrefix) {
				continue
			}
			if goal == "" {
				goal = t
			}
			lines = append(lines, "User: "+textutil.Clip(t, 400))
		case protocol.EventMessage:
			lines = append(lines, "Agent: "+textutil.Clip(ev.Text, 600))
		case protocol.EventToolCall:
			if ev.ToolCall != nil && (ev.ToolCall.Status == protocol.ToolCompleted || ev.ToolCall.Status == protocol.ToolFailed) {
				lines = append(lines, "Tool: "+textutil.Clip(textutil.FirstNonBlank(ev.ToolCall.Title, ev.ToolCall.Name), 160))
				for _, p := range ev.ToolCall.Paths {
					if !files[p] {
						files[p] = true
						fileOrder = append(fileOrder, p)
					}
				}
			}
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
			protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
			protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventTitle,
			protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	if goal != "" {
		fmt.Fprintf(&b, "Its goal (first message of that chat): %s\n", textutil.Clip(goal, 800))
	}
	if len(fileOrder) > 0 {
		if len(fileOrder) > 20 {
			fileOrder = fileOrder[len(fileOrder)-20:]
		}
		fmt.Fprintf(&b, "Files it touched: %s\n", strings.Join(fileOrder, ", "))
	}
	// The most recent transcript lines, within a budget.
	budget, start := 6000, len(lines)
	for start > 0 && budget-len(lines[start-1]) > 0 {
		budget -= len(lines[start-1])
		start--
	}
	if start < len(lines) {
		b.WriteString("Recent transcript (oldest first):\n")
		for _, l := range lines[start:] {
			b.WriteString(l + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// threadMsg is one answerer message of the running turn (EventMessage replaces by id).
type threadMsg struct{ id, text string }

// OnThreadChatEvent follows a hidden answerer chat: collects its reply, records it in
// the side conversation when the turn ends (or hands it to a summary waiter), and falls
// back to the orchestrator if a fork can't start. Runs under the hidden chat's lock.
func (s *Service) OnThreadChatEvent(ctx context.Context, cs store.ChatSession, ev protocol.AgentChatEvent) {
	switch ev.Kind {
	case protocol.EventMessage:
		s.mu.Lock()
		msgs := s.threadText[cs.ID]
		replaced := false
		for i := range msgs {
			if ev.MessageID != "" && msgs[i].id == ev.MessageID {
				msgs[i].text, replaced = ev.Text, true
			}
		}
		if !replaced {
			msgs = append(msgs, threadMsg{id: ev.MessageID, text: ev.Text})
		}
		s.threadText[cs.ID] = msgs
		s.mu.Unlock()
	case protocol.EventTurnEnd, protocol.EventError:
		s.mu.Lock()
		var parts []string
		for _, m := range s.threadText[cs.ID] {
			if t := strings.TrimSpace(m.text); t != "" {
				parts = append(parts, t)
			}
		}
		text := strings.Join(parts, "\n\n")
		delete(s.threadText, cs.ID)
		if w := s.summaryWaiters[cs.ID]; w != nil {
			delete(s.summaryWaiters, cs.ID)
			s.mu.Unlock()
			w <- text
			return
		}
		q, err := s.store.GetQuestion(ctx, cs.QuestionID)
		if err != nil || q.Thread == nil || q.Thread.ChatID != cs.ID {
			s.mu.Unlock()
			return
		}
		failed := ev.Kind == protocol.EventError && text == ""
		if failed && q.Thread.Answerer == store.AnswererFork && !s.hasAnswererMessage(ctx, q.ID) && q.Pending() {
			// The fork couldn't start (or answer): let the orchestrator answer instead.
			reason := "the fork failed"
			if ev.Error != nil {
				reason = "the fork failed: " + textutil.Clip(ev.Error.Message, 200)
			}
			s.mu.Unlock()
			s.bg.Go(func(bctx context.Context) { s.fallbackToOrchestrator(bctx, q.ID, reason) })
			return
		}
		display, draft := parseDraft(text, q)
		if display != "" {
			_, _ = s.store.AppendQuestionMessage(ctx, store.QuestionMessage{QuestionID: q.ID, Role: "answerer", Text: display, TurnID: ev.TurnID})
		}
		q.Thread.Status = "idle"
		if failed {
			q.Thread.Status = "failed"
			if ev.Error != nil {
				q.Thread.Note = textutil.Clip(ev.Error.Message, 300)
			}
		}
		if draft != nil {
			q.Thread.Draft = draft
		}
		err = s.store.UpdateQuestion(ctx, q)
		s.mu.Unlock()
		if err == nil {
			s.broadcastQuestion(ctx, q)
		}
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
		protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

func (s *Service) hasAnswererMessage(ctx context.Context, questionID string) bool {
	msgs, _ := s.store.ListQuestionMessages(ctx, questionID)
	for _, m := range msgs {
		if m.Role == "answerer" {
			return true
		}
	}
	return false
}

// threadFailed marks the side conversation failed (the answerer could not be reached).
func (s *Service) threadFailed(ctx context.Context, id, why string) {
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err == nil && q.Thread != nil {
		q.Thread.Status, q.Thread.Note = "failed", textutil.Clip(why, 300)
		err = s.store.UpdateQuestion(ctx, q)
	}
	s.mu.Unlock()
	if err == nil {
		s.broadcastQuestion(ctx, q)
	}
}

// fallbackToOrchestrator replaces a failed fork with the orchestrator and re-asks the
// user's messages so far.
func (s *Service) fallbackToOrchestrator(ctx context.Context, id, reason string) {
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || !q.Pending() || q.Thread == nil {
		s.mu.Unlock()
		return
	}
	asker, err := s.threadAsker(ctx, q)
	if err != nil {
		s.mu.Unlock()
		return
	}
	oldChat := q.Thread.ChatID
	cs, thread, err := s.createThreadChat(ctx, q, asker, store.AnswererOrchestrator, textutil.Capitalize(reason)+"; the orchestrator answers instead.")
	if err != nil {
		s.mu.Unlock()
		s.threadFailed(ctx, id, reason+"; "+err.Error())
		return
	}
	thread.Status = "working"
	q.Thread = thread
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return
	}
	s.dropThreadChat(ctx, oldChat, true)
	s.broadcastQuestion(ctx, q)
	var asked []string
	if msgs, err := s.store.ListQuestionMessages(ctx, q.ID); err == nil {
		for _, m := range msgs {
			if m.Role == "user" {
				asked = append(asked, m.Text)
			}
		}
	}
	text := strings.Join(asked, "\n")
	if err := s.chats.Send(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: s.threadPrompt(ctx, q, text, true)}); err != nil {
		s.threadFailed(ctx, id, err.Error())
	}
}

var draftRe = regexp.MustCompile(`(?im)^[ \t>*_]*DRAFT ANSWER[ \t]*[:：][ \t*_]*(.+?)[ \t*_]*$`)

// parseDraft splits the answerer's reply into the text shown and its proposed answer.
func parseDraft(text string, q store.Question) (string, *store.QuestionDraft) {
	ms := draftRe.FindAllStringSubmatchIndex(text, -1)
	if len(ms) == 0 {
		return text, nil
	}
	last := ms[len(ms)-1]
	raw := strings.TrimSpace(text[last[2]:last[3]])
	display := strings.TrimSpace(text[:last[0]] + text[last[1]:])
	raw = strings.Trim(raw, "\"'“”‘’`")
	if raw == "" {
		return display, nil
	}
	d := &store.QuestionDraft{}
	low := strings.ToLower(raw)
	// An exact label or number wins; otherwise the longest label the draft starts with
	// ("Keep strict, ..." is "Keep strict", not "Keep").
	if o := findOption(q, raw); o != nil {
		d.OptionID, d.Label = o.ID, o.Label
		return display, d
	}
	var best *store.QuestionOption
	for i := range q.Options {
		o := &q.Options[i]
		label := strings.ToLower(o.Label)
		if (strings.HasPrefix(low, label+" ") || strings.HasPrefix(low, label+",")) && (best == nil || len(o.Label) > len(best.Label)) {
			best = o
		}
	}
	if best == nil {
		d.Text = raw
		return display, d
	}
	d.OptionID, d.Label = best.ID, best.Label
	rest := strings.TrimSpace(strings.TrimLeft(raw[len(best.Label):], " -—:,"))
	for _, sfx := range recommendedSuffixes {
		if strings.EqualFold(rest, sfx) || strings.EqualFold(rest, strings.Trim(sfx, "()[]- ")) {
			rest = ""
		}
	}
	d.Text = rest
	return display, d
}

// threadSummary asks the answerer for the note delivered with the answer ("The user
// asked …; after learning …, chose … because …"). It falls back to a plain summary when
// the answerer can't write it in time.
func (s *Service) threadSummary(ctx context.Context, q store.Question) string {
	fallback := s.plainSummary(ctx, q)
	if q.Thread == nil {
		return fallback
	}
	cs, err := s.store.GetChatSession(ctx, q.Thread.ChatID)
	if err != nil || !cs.Status.Idle() {
		return fallback
	}
	w := make(chan string, 1)
	s.mu.Lock()
	s.summaryWaiters[cs.ID] = w
	s.mu.Unlock()
	prompt := fmt.Sprintf("[Syre] The user has now answered the original question with %s. Write the note the original agent will receive with the answer: "+
		"one or two sentences, in the form \"The user asked <what they asked>; after learning <the key fact>, chose <the answer> because <their reason, if given or implied>.\" "+
		"Reply with only that note.", answerChoiceText(q.Answer))
	if err := s.chats.Send(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: prompt}); err != nil {
		s.dropSummaryWaiter(cs.ID)
		return fallback
	}
	t := time.NewTimer(summaryWait)
	defer t.Stop()
	select {
	case s := <-w:
		s, _ = parseDraft(strings.TrimSpace(s), q)
		if s = textutil.Clip(s, 600); s != "" {
			return s
		}
	case <-t.C:
		s.dropSummaryWaiter(cs.ID)
	case <-ctx.Done():
		s.dropSummaryWaiter(cs.ID)
	}
	return fallback
}

func (s *Service) dropSummaryWaiter(chatID string) {
	s.mu.Lock()
	delete(s.summaryWaiters, chatID)
	s.mu.Unlock()
}

// plainSummary summarizes a side conversation without the answerer.
func (s *Service) plainSummary(ctx context.Context, q store.Question) string {
	msgs, _ := s.store.ListQuestionMessages(ctx, q.ID)
	var asked []string
	for _, m := range msgs {
		if m.Role == "user" {
			asked = append(asked, m.Text)
		}
	}
	if len(asked) == 0 {
		return ""
	}
	sum := fmt.Sprintf("The user asked %q", textutil.Clip(asked[0], 200))
	if len(asked) > 1 {
		sum += fmt.Sprintf(" and %d follow-up question(s)", len(asked)-1)
	}
	return sum + " before choosing " + answerChoiceText(q.Answer) + "."
}

// discardThread closes and deletes a question's answerer chat (and, for a fork, what
// the agent stored for it) once the question no longer needs it.
func (s *Service) discardThread(ctx context.Context, id string) {
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || q.Thread == nil || q.Thread.Discarded {
		s.mu.Unlock()
		return
	}
	chatID := q.Thread.ChatID
	q.Thread.Discarded = true
	if q.Thread.Status == "working" {
		q.Thread.Status = "idle"
	}
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return
	}
	s.dropThreadChat(ctx, chatID, true)
	s.broadcastQuestion(ctx, q)
}

// dropThreadChat ends a hidden answerer chat's engine (discarding its session) and
// deletes the chat.
func (s *Service) dropThreadChat(ctx context.Context, chatID string, discard bool) {
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil || cs.QuestionID == "" {
		return
	}
	_ = s.links.Send(cs.WorkerID, protocol.MsgAgentChatClose, protocol.AgentChatClose{ChatID: chatID, Discard: discard})
	s.mu.Lock()
	delete(s.threadText, chatID)
	s.mu.Unlock()
	s.chats.Forget(chatID)
	if err := s.store.DeleteChatSession(ctx, chatID); err != nil {
		s.logger.Warn("delete side-conversation chat failed", "chat_id", chatID, "err", err)
	}
}
