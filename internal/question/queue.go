package question

import (
	"context"
	"sort"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// Get is the question id.
func (s *Service) Get(ctx context.Context, id string) (store.Question, error) {
	return s.store.GetQuestion(ctx, id)
}

// Queue returns the queue: pending questions (and, with all, recent closed
// ones), sorted by blocking impact then age.
func (s *Service) Queue(ctx context.Context, all bool, chatID string) ([]View, error) {
	f := store.QuestionFilter{ChatID: chatID, Limit: 500}
	if !all {
		f.Statuses = []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}
	} else {
		f.Since = time.Now().Add(-7 * 24 * time.Hour)
	}
	qs, err := s.store.ListQuestions(ctx, f)
	if err != nil {
		return nil, err
	}
	v := s.NewViewContext()
	views := make([]View, 0, len(qs))
	for _, q := range qs {
		if !all && isSilentAutopilotQuestion(q) {
			continue
		}
		views = append(views, s.View(ctx, v, q, true))
	}
	sortQueue(views, time.Now())
	return views, nil
}

// Decisions returns auto-decided and delegated questions (newest decision first)
// for the Decisions / Autopilot Audit Log.
func (s *Service) Decisions(ctx context.Context, days int, chatID string) ([]View, error) {
	if days <= 0 || days > 365 {
		days = 30
	}
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		ChatID: chatID,
		Since:  time.Now().Add(-time.Duration(days) * 24 * time.Hour),
		Limit:  500,
	})
	if err != nil {
		return nil, err
	}
	v := s.NewViewContext()
	views := make([]View, 0, len(qs))
	for _, q := range qs {
		if !isDecisionAuditQuestion(q) {
			continue
		}
		views = append(views, s.View(ctx, v, q, false))
	}
	sort.SliceStable(views, func(i, j int) bool {
		ti := decisionTime(views[i].Question)
		tj := decisionTime(views[j].Question)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return views[i].ID > views[j].ID
	})
	return views, nil
}

func isDecisionAuditQuestion(q store.Question) bool {
	if q.Delegation != nil {
		switch q.Delegation.State {
		case store.DelegationDecided, store.DelegationDelivered, store.DelegationOverridden:
			return true
		}
	}
	return q.Status == store.QuestionAnswered && q.Answer != nil && isAutoActor(q.Answer.By.Actor)
}

func decisionTime(q store.Question) time.Time {
	if q.Delegation != nil && q.Delegation.DecidedAt != nil {
		return *q.Delegation.DecidedAt
	}
	if q.Answer != nil && !q.Answer.At.IsZero() {
		return q.Answer.At
	}
	return q.UpdatedAt
}

// Metrics are question-quality figures over a window (settings → insights).
type Metrics struct {
	Days                     int     `json:"days"`
	Asked                    int     `json:"asked"`
	Answered                 int     `json:"answered"`
	AnsweredWithClarify      int     `json:"answered_with_clarification"`
	AnsweredWithoutClarify   int     `json:"answered_without_clarification"`
	Delegated                int     `json:"delegated"`
	DelegationOverrides      int     `json:"delegation_overrides"`
	Rejected                 int     `json:"rejected"` // under-specified ask_user calls sent back
	ProseDetected            int     `json:"prose_detected"`
	ProseDismissed           int     `json:"prose_dismissed"`
	Open                     int     `json:"open"`
	MedianBlockedSeconds     float64 `json:"median_blocked_seconds"`
	P90BlockedSeconds        float64 `json:"p90_blocked_seconds"`
	TotalBlockedSeconds      float64 `json:"total_blocked_seconds"`
	OldestOpenBlockedSeconds float64 `json:"oldest_open_blocked_seconds"`
	// Agents: per agent, how often its questions needed clarification or were rejected.
	Agents []AgentMetrics `json:"agents"`
}

// AgentMetrics is one agent's question quality.
type AgentMetrics struct {
	Agent      string `json:"agent"`
	Asked      int    `json:"asked"`
	Clarified  int    `json:"clarified"` // the user opened a side conversation first
	Rejected   int    `json:"rejected"`  // under-specified attempts
	Delegated  int    `json:"delegated"`
	Unclear    int    `json:"unclear"`      // questions that needed clarification or were rejected first
	UnclearPct int    `json:"unclear_rate"` // percent of asked
}

func (s *Service) Metrics(ctx context.Context, days int) (Metrics, error) {
	since := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	out := Metrics{Days: days, Agents: []AgentMetrics{}}
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{Since: since, Limit: 5000})
	if err != nil {
		return out, err
	}
	rejects, err := s.store.ListQuestionRejects(ctx, since)
	if err != nil {
		return out, err
	}
	per := map[string]*AgentMetrics{}
	agent := func(name string) *AgentMetrics {
		if name == "" {
			name = "unknown"
		}
		if per[name] == nil {
			per[name] = &AgentMetrics{Agent: name}
		}
		return per[name]
	}
	var blocked []float64
	now := time.Now()
	for _, q := range qs {
		a := agent(q.Agent)
		out.Asked++
		a.Asked++
		if q.Source == store.QuestionSourceProse {
			out.ProseDetected++
			if q.Status == store.QuestionDismissed {
				out.ProseDismissed++
			}
		}
		clarified := false
		if q.Thread != nil {
			clarified = s.threadHasUserMessages(ctx, q.ID)
		}
		if clarified {
			a.Clarified++
		}
		if clarified || q.Rejections > 0 {
			a.Unclear++
		}
		if q.Delegation != nil {
			out.Delegated++
			a.Delegated++
			if q.Delegation.State == store.DelegationOverridden {
				out.DelegationOverrides++
			}
		}
		switch {
		case q.Status == store.QuestionAnswered && q.Answer != nil:
			out.Answered++
			if clarified {
				out.AnsweredWithClarify++
			} else {
				out.AnsweredWithoutClarify++
			}
			d := q.Answer.At.Sub(q.BlockedSince).Seconds()
			if d < 0 {
				d = 0
			}
			blocked = append(blocked, d)
			out.TotalBlockedSeconds += d
		case q.Pending():
			out.Open++
			if d := now.Sub(q.BlockedSince).Seconds(); d > out.OldestOpenBlockedSeconds {
				out.OldestOpenBlockedSeconds = d
			}
		}
	}
	for _, r := range rejects {
		out.Rejected++
		agent(r.Agent).Rejected++
	}
	if len(blocked) > 0 {
		sort.Float64s(blocked)
		out.MedianBlockedSeconds = blocked[len(blocked)/2]
		out.P90BlockedSeconds = blocked[min(len(blocked)-1, len(blocked)*9/10)]
	}
	for _, a := range per {
		if a.Asked > 0 {
			a.UnclearPct = a.Unclear * 100 / a.Asked
		}
		out.Agents = append(out.Agents, *a)
	}
	sort.Slice(out.Agents, func(i, j int) bool {
		if out.Agents[i].UnclearPct != out.Agents[j].UnclearPct {
			return out.Agents[i].UnclearPct > out.Agents[j].UnclearPct
		}
		return out.Agents[i].Agent < out.Agents[j].Agent
	})
	return out, nil
}
