package question

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/oneshot"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Running the prose-question classifier in the hub (docs/design/agent-chat.md, "The
// classifier"). It never blocks: the detector's reading (a card, or none) stands at
// once, and the classifier's answer, when it comes in time and validates, raises the
// question the detector missed or upgrades the open one in place. Anything else (the
// classifier is off, no agent can take the call, a timeout, an answer that fails a
// check, a session that moved on meanwhile) leaves the detector's reading as it is, with
// one line in the log. A tail is classified at most once.

// ProseClassifierMode is which agent reads the tails the detector is unsure of
// (Settings.ProseClassifier). Syre picks that agent's cheapest model at its lowest
// effort; a user chooses neither.
type ProseClassifierMode string

const (
	// ProseClassifierAskingAgent: the agent that asked, on its machine and account where
	// they can take the call (the default).
	ProseClassifierAskingAgent ProseClassifierMode = "asking_agent"
	// ProseClassifierNamedAgent: one agent for every classification
	// (Settings.ProseClassifierAgent).
	ProseClassifierNamedAgent ProseClassifierMode = "named_agent"
	// ProseClassifierOff: no model is asked; the detector's reading is final.
	ProseClassifierOff ProseClassifierMode = "off"
)

// ClassifierTarget is the agent a one-shot turn should run on: an agent CLI, and the
// machine and account preferred for it. The hub falls back to another account or
// machine of the same agent, never to another agent.
type ClassifierTarget struct {
	Agent     string
	WorkerID  string
	AccountID string
}

// OneShot runs one bounded, tool-free model turn: the hub's ephemeral agent chat with
// the target's cheapest model at its lowest effort. oneshot.ErrUnavailable when no
// account of the agent can take it.
type OneShot interface {
	Run(ctx context.Context, t ClassifierTarget, system, user string) (oneshot.Result, error)
}

const (
	// proseClassifyParallel is how many classifications run at once; a tail that finds
	// them all busy is not classified (nothing queues behind a slow agent).
	proseClassifyParallel = 3
	// proseClassifiedKeep is how many classified tails are remembered, so a repeated
	// report of one does not call the model again.
	proseClassifiedKeep = 2048
)

// proseClassifyJob is one tail on its way to the classifier.
type proseClassifyJob struct {
	// scope is the session the tail is of ("chat:<id>", "task:<id>") and key the prose
	// key of the tail in it: together they name the tail, once.
	scope, key string
	plan       proseClassifyPlan
	// det and questionID are the detector's open match and the question raised for it
	// (nil and "" when it found no ask).
	det        *proseMatch
	questionID string
	target     ClassifierTarget
	checkout   string
	// raise creates the question for a match the classifier found where the detector
	// had none. It checks, under the questions lock, that the session still stands where
	// the tail left it (proseAwaits).
	raise func(ctx context.Context, m proseMatch)
}

// proseTailKey is the prose key of a chat turn's tail: the turn's, else a hash of the
// tail.
func proseTailKey(turnID, tail string) string {
	if turnID != "" {
		return proseTurnPrefix + turnID
	}
	sum := sha256.Sum256([]byte(tail))
	return proseTurnPrefix + "tail-" + hex.EncodeToString(sum[:8])
}

// proseAwaits reports whether scope still stands at the tail key: no turn began, and
// the session did not end, since the tail was sent to the classifier. Call with s.mu
// held.
func (s *Service) proseAwaits(scope, key string) bool { return s.proseAwait[scope] == key }

// forgetProseAwait records that scope moved on: a classifier answer for its last tail
// is dropped. Call with s.mu held.
func (s *Service) forgetProseAwait(scope string) { delete(s.proseAwait, scope) }

// classifierTarget is the agent that classifies a tail asked by asker under set (ok
// false when the classifier is off or names no agent).
func classifierTarget(set Settings, asker ClassifierTarget) (ClassifierTarget, bool) {
	switch set.ProseClassifier {
	case ProseClassifierAskingAgent:
		return asker, asker.Agent != ""
	case ProseClassifierNamedAgent:
		// The asker's machine is still preferred: the tail then never leaves it.
		return ClassifierTarget{Agent: set.ProseClassifierAgent, WorkerID: asker.WorkerID}, set.ProseClassifierAgent != ""
	case ProseClassifierOff:
	}
	return ClassifierTarget{}, false
}

// startProseClassification sends job's tail to the classifier in the background, at
// most once per tail. It returns at once, saying whether a classification was started:
// one that was not (the classifier is off or busy, no agent names one, the tail was sent
// before) leaves the detector's reading final. A started one for an open question
// (job.questionID) keeps autopilot off the question until it ended, however it ends
// (proseDeciding), and then has autopilot decide who answers it, once.
func (s *Service) startProseClassification(ctx context.Context, job proseClassifyJob) bool {
	if s.oneShot == nil {
		return false
	}
	target, ok := classifierTarget(s.Settings(ctx), job.target)
	if !ok {
		return false
	}
	job.target = target
	name := job.scope + "|" + job.key
	s.mu.Lock()
	if _, done := s.proseClassified[name]; done || s.closed {
		s.mu.Unlock()
		return false
	}
	if len(s.proseClassified) >= proseClassifiedKeep {
		// Forget the tails of over an hour ago (all of them when that frees nothing): one
		// that old is not reported again.
		cut := time.Now().Add(-time.Hour)
		for k, at := range s.proseClassified {
			if at.Before(cut) {
				delete(s.proseClassified, k)
			}
		}
		if len(s.proseClassified) >= proseClassifiedKeep {
			clear(s.proseClassified)
		}
	}
	s.proseClassified[name] = time.Now()
	s.proseAwait[job.scope] = job.key
	s.mu.Unlock()

	select {
	case s.proseSlots <- struct{}{}:
	default:
		s.logger.Info("prose classifier busy: the deterministic reading stands", "session", job.scope, "why", job.plan.Why)
		return false
	}
	s.setProseDeciding(job.questionID, true)
	if !s.bg.Go(func(ctx context.Context) {
		defer func() { <-s.proseSlots }()
		s.runProseClassification(ctx, job)
		if job.questionID != "" {
			// The reading is final now: upgraded, agreed with, or left as the detector's.
			s.setProseDeciding(job.questionID, false)
			s.routeNew(ctx, job.questionID)
		}
	}) {
		<-s.proseSlots
		s.setProseDeciding(job.questionID, false)
		return false
	}
	return true
}

// setProseDeciding records whether the classifier may still give question id another
// shape ("" for a tail the detector raised no question for).
func (s *Service) setProseDeciding(id string, deciding bool) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if deciding {
		s.proseDeciding[id] = true
	} else {
		delete(s.proseDeciding, id)
	}
}

// runProseClassification calls the model for job and applies its answer.
func (s *Service) runProseClassification(ctx context.Context, job proseClassifyJob) {
	timeout := s.classifyTimeout
	if timeout <= 0 {
		timeout = oneshot.DefaultTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	start := time.Now()
	var used oneshot.Result
	c, err := classifyProseTail(cctx, job.plan, func(ctx context.Context, system, user string) (string, error) {
		res, err := s.oneShot.Run(ctx, job.target, system, user)
		used = res
		return res.Raw, err
	})
	cancel()
	log := s.logger.With("session", job.scope, "why", job.plan.Why, "signal", job.plan.Signal,
		"agent", job.target.Agent, "model", used.Model, "effort", used.Effort, "took", time.Since(start).Round(time.Millisecond))
	switch {
	case errors.Is(err, oneshot.ErrUnavailable):
		log.Info("prose classifier: no agent can take the call; the deterministic reading stands")
		return
	case err != nil:
		log.Info("prose classifier: the deterministic reading stands", "err", err)
		return
	}
	m, ok := proseClassifiedMatch(job.plan, job.det, c)
	if !ok {
		log.Info("prose classifier: not an ask", "reason", c.Reason)
		return
	}
	ctx = context.WithoutCancel(ctx)
	if job.questionID != "" {
		s.upgradeProseQuestion(ctx, job, m)
		return
	}
	job.raise(ctx, m)
}

// upgradeProseQuestion gives the open question the detector raised for job the
// classifier's reading m, in place: shape, options, recommendation and stakes (raised,
// never lowered), and tells browsers. A question that is no longer open as the detector
// left it (answered, dismissed, expired, delegated, under discussion) is left alone.
func (s *Service) upgradeProseQuestion(ctx context.Context, job proseClassifyJob, m proseMatch) {
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, job.questionID)
	r, isProse := ParseProseCategory(q.Category)
	discussed := q.Thread != nil && !q.Thread.Discarded
	if err != nil || q.Status != store.QuestionOpen || discussed || !isProse || r.Shape != ProseShapeOpen || r.Source != ProseSourceDeterministic {
		s.mu.Unlock()
		s.logger.Info("prose classifier: answer dropped, the question moved on", "question", q.SID, "status", q.Status)
		return
	}
	m.ModelStakes = raiseProseStakes(m.ModelStakes, r.Stakes)
	nq := proseQuestion(m, job.checkout)
	q.Prompt, q.Context, q.Category, q.Options, q.Recommendation = nq.Prompt, nq.Context, nq.Category, nq.Options, nq.Recommendation
	q.Refs = s.Refs(ctx, q.Prompt, q.Context, strings.Join(optionLabels(q.Options), " "))
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		s.logger.Warn("upgrade prose question failed", "question", q.SID, "err", err)
		return
	}
	s.logger.Info("prose classifier: question upgraded", "question", q.SID, "category", q.Category)
	s.broadcastQuestion(ctx, q)
}

// markObservedWaiting shows that observed task q.TaskID waits on q, a question the
// classifier raised after the session's idle report was handled: the task goes from
// idle to waiting_input and its activity to asking, as a report that raises a question
// leaves them.
func (s *Service) markObservedWaiting(ctx context.Context, q store.Question) {
	t, err := s.store.GetTask(ctx, q.TaskID)
	if err != nil || t.Origin != protocol.TaskOriginExternal {
		return
	}
	if t.Status == protocol.TaskStatusIdle && s.observed != nil {
		causedBy := store.Cause{Actor: store.ActorAgent, Source: "question", Confidence: store.ConfidenceCertain}
		if _, err := s.observed.SetStatus(ctx, t.ID, protocol.TaskStatusWaitingInput, t.Summary, causedBy); err != nil {
			s.logger.Warn("mark observed task waiting failed", "task_id", t.ID, "err", err)
			return
		}
	}
	s.activity.Set(protocol.SessionActivity{
		TaskID:   t.ID,
		WorkerID: t.WorkerID,
		State:    protocol.ActivityAsking,
		Label:    textutil.Clip(q.Prompt, 160),
		Coarse:   true,
		Source:   protocol.ActivitySourceHub,
		At:       time.Now().UTC(),
	})
}

// SetProseClassifierTimeout overrides how long a classification may take (tests).
func (s *Service) SetProseClassifierTimeout(d time.Duration) { s.classifyTimeout = d }
