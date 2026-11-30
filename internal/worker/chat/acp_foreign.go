package chat

import "github.com/BryanSant/syre/internal/protocol"

// onForeignUpdateLocked drops session/update frames that are not the chat's own turn:
// another session's (grok 2.0 streams a sub-agent's thoughts, messages and tool calls
// under the sub-agent's own sessionId) are never merged into the turn. The sub-agent
// shows as a job from grok's subagent_spawned / subagent_finished (grok_jobs.go). It
// reports false for the chat's own frames. Caller holds s.mu.
func (s *acpSession) onForeignUpdateLocked(sid string, _ *acpUpdate) ([]protocol.AgentChatEvent, bool) {
	own := sid == "" || sid == s.sessionID || s.sessionID == "" || s.connecting
	return nil, !own
}
