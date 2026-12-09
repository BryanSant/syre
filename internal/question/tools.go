package question

import (
	"context"

	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AddChatTools registers ask_user on chat cs's MCP server and, for an Orchestrator chat,
// answer_question and escalate_to_human.
func (s *Service) AddChatTools(srv *mcp.Server, cs store.ChatSession) {
	chatID := cs.ID
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ask_user",
		Description: askUserDescription,
		InputSchema: askUserSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AskUserInput) (*mcp.CallToolResult, any, error) {
		ans, err := s.AskUser(ctx, chatID, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ans}}}, nil, nil
	})
	if !cs.FleetTools {
		return
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "answer_question",
		Description: "Decide a question the user delegated to you: an option (label or 1-based number) or text, and a rationale the user sees. " +
			"Only for questions Syre handed to you.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in DecideInput) (*mcp.CallToolResult, any, error) {
		res, err := s.DecideDelegated(ctx, chatID, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "escalate_to_human",
		Description: "Hand a delegated question back to the user when uncertain instead of guessing.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in escalateQuestionInput) (*mcp.CallToolResult, any, error) {
		res, err := s.escalateDelegated(ctx, chatID, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res}}}, nil, nil
	})
}
