package protocol

import (
	"context"
	"encoding/json/v2"
	"testing"
)

// The history request and its result keep their fields across the wire; what is empty is
// left out, and an open's history fetch (syred's own) never travels.
func TestAgentChatHistoryRoundTrip(t *testing.T) {
	req := AgentChatHistoryRequest{ChatID: "c", RequestID: "r", TurnID: "t"}
	raw, err := NewEnvelope(MsgAgentChatHistoryRequest, "", req)
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if got, err := DecodePayload[AgentChatHistoryRequest](env); err != nil || got != req || env.Type != "agent.chat.history.request" {
		t.Fatalf("request %+v, type %s, err %v", got, env.Type, err)
	}
	res := AgentChatHistoryResult{RequestID: "r", ChatID: "c", Text: "<syre-session-history>", Turns: 3, Omitted: 1}
	raw, err = NewEnvelope(MsgAgentChatHistoryResult, "", res)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if got, err := DecodePayload[AgentChatHistoryResult](env); err != nil || got != res || env.Type != "agent.chat.history.result" {
		t.Fatalf("result %+v, type %s, err %v", got, env.Type, err)
	}
	if got := envelopePayload(t, AgentChatHistoryResult{RequestID: "r", ChatID: "c"}); got != `{"request_id":"r","chat_id":"c"}` {
		t.Fatalf("empty result %s", got)
	}
	open := AgentChatOpen{ChatID: "c", EngineHistory: func(context.Context, string) (string, error) { return "", nil }}
	if _, err := NewEnvelope(MsgAgentChatOpen, "", open); err != nil {
		t.Fatalf("an open with a history fetch does not encode: %v", err)
	}
	if got := envelopePayload(t, AgentChatHistoryRequest{ChatID: "c", RequestID: "r"}); got != `{"chat_id":"c","request_id":"r"}` {
		t.Fatalf("request without a turn %s", got)
	}
}
