package worker

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/observe"
)

// surveyAgentUse reads which agents the person used on this machine in the last
// protocol.AgentUseWindowDays days, from the agents' own session stores: per agent, the
// days a session was written and how many were. Only file times are read, never a
// transcript. Sessions Syre ran are not the person's choice of agent and are left out
// (ours). A store that cannot be read gives no evidence for its agent.
func surveyAgentUse(ctx context.Context, sources []observe.Source, now time.Time, ours func(observe.Session) bool) []protocol.AgentUse {
	since := now.AddDate(0, 0, -protocol.AgentUseWindowDays)
	var out []protocol.AgentUse
	for _, src := range sources {
		sessions, err := src.Discover(ctx, since)
		if err != nil || ctx.Err() != nil {
			continue
		}
		days := map[string]bool{}
		n := 0
		for _, s := range sessions {
			if s.ModTime.Before(since) || s.ModTime.After(now) || (ours != nil && ours(s)) {
				continue
			}
			days[s.ModTime.Local().Format(time.DateOnly)] = true
			n++
		}
		if n == 0 {
			continue
		}
		u := protocol.AgentUse{Agent: src.Agent(), Sessions: n}
		for d := range days {
			u.Days = append(u.Days, d)
		}
		slices.Sort(u.Days)
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b protocol.AgentUse) int { return strings.Compare(a.Agent, b.Agent) })
	return out
}

// syreRanSession reports a session Syre ran itself, by where it ran: one of syred's
// probe directories, or a folder under a Syre home (its checkouts and scratch space).
func syreRanSession(s observe.Session) bool {
	if s.Cwd == "" {
		return false
	}
	if chat.IsProbeDir(s.Cwd) {
		return true
	}
	return slices.Contains(strings.FieldsFunc(s.Cwd, func(r rune) bool { return r == '/' || r == '\\' }), ".syre")
}

// agentUseEvery is how often the session stores are surveyed: what a person uses
// changes over days, and a survey stats every transcript on the machine.
const agentUseEvery = 6 * time.Hour

// agentUse is the machine's evidence of agent use, surveyed at most every
// agentUseEvery. A survey cut short by ctx is not kept.
func (d *Daemon) agentUse(ctx context.Context) []protocol.AgentUse {
	d.agentUseMu.Lock()
	defer d.agentUseMu.Unlock()
	now := time.Now()
	if !d.agentUseAt.IsZero() && now.Sub(d.agentUseAt) < agentUseEvery {
		return d.agentUseLast
	}
	// Sources of its own, listing in full: the watcher's remember only what is recent.
	survey := newObservedSessions(observedConfig{
		ClaudeDirs:   func() []observe.ClaudeDir { return observedClaudeDirs() },
		CodexDirs:    func() []observe.CodexDir { return observedCodexDirs() },
		GrokDirs:     func() []observe.GrokDir { return observedGrokDirs() },
		CopilotDirs:  func() []observe.CopilotDir { return observedCopilotDirs() },
		AgyDirs:      func() []observe.AgyDir { return observedAgyDirs() },
		MuseDirs:     func() []observe.MuseDir { return observedMuseDirs() },
		PiDirs:       func() []observe.PiDir { return observedPiDirs() },
		OpencodeDirs: func() []observe.OpencodeDir { return observedOpencodeDirs() },
		KiroDirs:     func() []observe.KiroDir { return observedKiroDirs() },
		Procs:        osProcTable(),
		Fresh:        true,
		Logger:       d.logger,
	}, func(protocol.ExternalSessionPayload) {})
	use := surveyAgentUse(ctx, survey.sources, now, syreRanSession)
	if ctx.Err() != nil {
		return d.agentUseLast
	}
	d.agentUseAt, d.agentUseLast = now, use
	return use
}
