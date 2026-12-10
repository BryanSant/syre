package worker

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
)

type useSource struct {
	agent    string
	sessions []observe.Session
	err      error
}

func (s useSource) Agent() string { return s.agent }
func (s useSource) Discover(context.Context, time.Time) ([]observe.Session, error) {
	return s.sessions, s.err
}
func (s useSource) Read(context.Context, observe.Session, int64) ([]protocol.AgentChatEvent, int64, error) {
	return nil, 0, nil
}

// The survey counts, per agent, the days and sessions of the last month from the session
// files' times; sessions Syre ran, sessions older than the window and stores that cannot
// be read give nothing.
func TestSurveyAgentUse(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.Local)
	at := func(daysAgo int) time.Time { return now.AddDate(0, 0, -daysAgo) }
	sources := []observe.Source{
		useSource{agent: "grok", sessions: []observe.Session{
			{ID: "g1", ModTime: at(1), Cwd: "/home/u/src/app"},
			{ID: "g2", ModTime: at(40), Cwd: "/home/u/src/app"}, // before the window
		}},
		useSource{agent: "claude", sessions: []observe.Session{
			{ID: "c1", ModTime: at(0), Cwd: "/home/u/src/app"},
			{ID: "c2", ModTime: at(0).Add(-time.Hour), Cwd: "/home/u/src/app"},
			{ID: "c3", ModTime: at(3)},
			{ID: "c4", ModTime: at(2), Cwd: "/home/u/.syre/checkouts/abc/app"},       // a Syre task
			{ID: "c5", ModTime: at(2), Cwd: `C:\Users\u\.syre\tmp\syre-agy-usage-1`}, // a Syre probe
		}},
		useSource{agent: "codex", err: errors.New("permission denied"), sessions: []observe.Session{{ID: "x", ModTime: at(1)}}},
		useSource{agent: "pi"},
	}
	got := surveyAgentUse(context.Background(), sources, now, syreRanSession)
	want := []protocol.AgentUse{
		{Agent: "claude", Days: []string{"2026-12-06", "2026-12-09"}, Sessions: 3},
		{Agent: "grok", Days: []string{"2026-12-08"}, Sessions: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("survey = %+v\nwant     %+v", got, want)
	}
}
