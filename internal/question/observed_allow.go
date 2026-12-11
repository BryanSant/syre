package question

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Allow and Deny on an observed session's native permission prompt.
//
// Syre cannot press a key in a terminal it does not own, so answering such a prompt
// adopts the session (AdoptAndReply): its CLI is closed and the conversation goes on as
// a Syre chat. The prompt the user answered is gone with the CLI, so:
//
//   - Allow tells the resumed agent to continue and pre-approves exactly the call the
//     prompt showed: when the agent asks permission for the same call again
//     (samePermissionCall), the hub answers that request with "allow once" itself, one
//     time, within observedAllowWindow of the answer, and records it under the observed
//     question. Any other request, a second request for the same call, and the same
//     request after the window go through the chat's permission mode as usual.
//   - Deny tells the resumed agent the user declined the call and not to run it.

const (
	// The option ids of an observed permission prompt's question.
	observedOptionAllow = "observed_allow"
	observedOptionDeny  = "observed_deny"

	// observedAllowWindow is how long after Allow the pre-approval of the call lasts: time
	// for the session to resume and the agent to ask again, and no longer.
	observedAllowWindow = 2 * time.Minute

	// AnswerSourceObservedAllow is the cause source of a permission answered by the
	// pre-approval Allow left.
	AnswerSourceObservedAllow = "observed_allow"
)

// observedPreapproval is the one call Allow pre-approved for an adopted chat.
type observedPreapproval struct {
	// questionID and questionSID are the observed prompt's question: the audit trail the
	// use (or lapse) of the pre-approval is recorded under.
	questionID, questionSID string
	// callKey is the allowed call (protocol.PermissionCallKey); headline names it.
	callKey, headline string
	// by is who allowed it.
	by      store.Cause
	expires time.Time
}

// observedPermission is the permission an observed prompt's question shows for call and
// the call's key, or (nil, "") when there is no call or it could not be told from
// another one (it names no command, path or URL): the question then stays free text,
// since an Allow that could never match the agent's next request would promise nothing.
func observedPermission(call *protocol.ObservedPendingCall) (*store.QuestionPermission, string) {
	p := call.Permission()
	key, ok := protocol.PermissionCallKey(p)
	if !ok {
		return nil, ""
	}
	return toStorePermission(p), "\x1f" + key
}

// observedPermissionOptions are the two answers of an observed permission prompt, with
// the kinds a managed chat's permission options carry so the card lays them out alike.
func observedPermissionOptions() []store.QuestionOption {
	return []store.QuestionOption{
		{ID: observedOptionAllow, Label: "Allow", Kind: protocol.OptionAllowOnce},
		{ID: observedOptionDeny, Label: "Deny", Kind: protocol.OptionRejectOnce},
	}
}

// questionCallKey is the key of the call permission question q asks about.
func questionCallKey(q store.Question) (string, bool) {
	p := q.Permission
	if p == nil {
		return "", false
	}
	return protocol.PermissionCallKey(&protocol.AgentPermission{Action: p.Action, Command: p.Command, Paths: p.Paths, URL: p.URL, Tool: p.Tool})
}

// observedCallText names the call observed permission question q showed, for the reply
// sent to the agent: the tool and what it would run, touch or fetch.
func observedCallText(q store.Question) string {
	p := q.Permission
	if p == nil {
		return strings.TrimSpace(q.Prompt)
	}
	var what string
	switch {
	case p.Command != "":
		what = p.Command
	case len(p.Paths) > 0:
		what = strings.Join(p.Paths, ", ")
	default:
		what = p.URL
	}
	return strings.TrimSpace(p.Tool + ": " + what)
}

// observedAllowReply is the turn Allow resumes the adopted session with.
func observedAllowReply(q store.Question) string {
	return fmt.Sprintf("Continue with what you were doing. You were waiting for my permission for this action, and I allow it:\n\n%s\n\nRun it again now (this session moved into Syre, so the earlier request was not carried out), then carry on.", observedCallText(q))
}

// observedDenyReply is the turn Deny resumes the adopted session with; note is what the
// user typed with it (the caller appends it).
func observedDenyReply(q store.Question, note string) string {
	reply := fmt.Sprintf("I decline the action you were waiting for my permission for. Do not run it:\n\n%s", observedCallText(q))
	if note == "" {
		reply += "\n\nWait for my next instruction."
	}
	return reply
}

// allowWindow is how long a pre-approval lasts. The caller holds s.mu.
func (s *Service) allowWindow() time.Duration {
	if s.observedAllowWindowOverride > 0 {
		return s.observedAllowWindowOverride
	}
	return observedAllowWindow
}

// SetObservedAllowWindow replaces observedAllowWindow with d (0 restores it). For tests.
func (s *Service) SetObservedAllowWindow(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observedAllowWindowOverride = d
}

// armObservedAllowLocked pre-approves, for adopted chat cs, the call observed permission
// question q showed, when q was just answered with Allow. The caller holds s.mu.
func (s *Service) armObservedAllowLocked(q store.Question, cs store.ChatSession) {
	if q.Source != store.QuestionSourceObserved || q.Kind != store.QuestionKindPermission ||
		q.Answer == nil || q.Answer.OptionID != observedOptionAllow {
		return
	}
	key, ok := questionCallKey(q)
	if !ok {
		return
	}
	s.preapproved[cs.ID] = observedPreapproval{
		questionID: q.ID, questionSID: q.SID, callKey: key, headline: q.Prompt,
		by: q.Answer.By, expires: time.Now().Add(s.allowWindow()),
	}
}

// allowPreapproved answers q, a permission prompt chat cs's agent just raised, with
// "allow once" when it asks about the call the user allowed on the session's own prompt
// before adoption, and reports whether it did. The pre-approval is used up by it. It is
// dropped unused once its window has passed, and it is never used for a hard stop or for
// a prompt with no allow-once option: those wait for the user.
func (s *Service) allowPreapproved(ctx context.Context, cs store.ChatSession, q store.Question) bool {
	if q.Kind != store.QuestionKindPermission {
		return false
	}
	s.mu.Lock()
	pa, armed := s.preapproved[cs.ID]
	if !armed {
		s.mu.Unlock()
		return false
	}
	if !time.Now().Before(pa.expires) {
		delete(s.preapproved, cs.ID)
		s.mu.Unlock()
		s.timeline.Record(ctx, store.FleetEvent{
			Kind: store.EventKindQuestion, Action: "preapproval_expired", WorkerID: cs.WorkerID, ChatID: cs.ID,
			Cause:    store.Cause{Actor: store.ActorSystem, Source: AnswerSourceObservedAllow, Confidence: store.ConfidenceCertain},
			Summary:  fmt.Sprintf("The allowance from %s (%s) lapsed unused: the agent did not ask for that action again in time", pa.questionSID, textutil.Clip(pa.headline, 120)),
			MetaJSON: audit.Meta(map[string]any{"question_sid": pa.questionSID, "source": AnswerSourceObservedAllow}),
		})
		return false
	}
	key, ok := questionCallKey(q)
	var allow *store.QuestionOption
	for i := range q.Options {
		if q.Options[i].Kind == protocol.OptionAllowOnce {
			allow = &q.Options[i]
			break
		}
	}
	if !ok || key != pa.callKey || q.HardStop || allow == nil {
		s.mu.Unlock()
		return false // another call: the permission mode decides, and the allowance waits
	}
	delete(s.preapproved, cs.ID)
	s.mu.Unlock()

	// The user's decision, applied by the hub: the answer names both.
	by := store.Cause{Actor: store.ActorSystem, Source: AnswerSourceObservedAllow, Confidence: store.ConfidenceCertain}
	if _, err := s.answerQuestionIf(cause.With(ctx, by), q.ID, AnswerInput{OptionID: allow.ID}, nil); err != nil {
		s.logger.Warn("pre-approved permission could not be answered; it waits for the user", "question", q.SID, "err", err)
		return false
	}
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "preapproved", Cause: by, WorkerID: cs.WorkerID, ChatID: cs.ID,
		Summary: fmt.Sprintf("Allowed %s (%s) once in %s: %s allowed it on the session's own prompt %s before adopting it",
			q.SID, textutil.Clip(q.Prompt, 120), cs.SID, cause.DescribeActor(pa.by), pa.questionSID),
		MetaJSON: audit.Meta(map[string]any{
			"question_sid": pa.questionSID, "permission_question_sid": q.SID, "option_id": allow.ID,
			"source": AnswerSourceObservedAllow, "allowed_by": pa.by.Actor,
		}),
	})
	return true
}
