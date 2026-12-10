package providers

import "slices"

// popularity is the agents from the most to the least widely used, as of December 2026:
// the order a fleet's agents start in when the machines hold no record of which ones
// their person uses (subscription.Service.OrderByUse). It is a bias for a first run, not
// a ranking Syre holds anyone to: evidence of real use always comes first, and a person
// arranges the list as they please.
//
// Review it with each release. The top is from developer surveys (JetBrains Developer
// Ecosystem 2026: Claude Code the most used agent, GitHub Copilot second among all AI
// coding tools, OpenCode at 7%; Pragmatic Engineer 2026: Codex and Antigravity rising).
// No survey places Grok, Muse, Pi or Kiro, so they follow in the order of their vendors'
// reach.
var popularity = []string{"claude", "codex", "copilot", "agy", "opencode", "grok", "muse", "pi", "kiro"}

// PopularityRank is agent's place in the popularity order, lower first; an agent the
// order does not name comes after every one it does.
func PopularityRank(agent string) int {
	if i := slices.Index(popularity, agent); i >= 0 {
		return i
	}
	return len(popularity)
}
