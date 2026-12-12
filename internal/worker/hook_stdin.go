package worker

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// maxHookStdin caps what `syred hook-event` reads from an agent hook's stdin.
const maxHookStdin = 256 << 10

// hookStdinWait bounds waiting for a hook's stdin (agents write it at once and close it).
const hookStdinWait = 500 * time.Millisecond

// hookInput is the JSON Claude Code (and compatible agents) pass to hook commands on stdin.
type hookInput struct {
	SessionID        string         `json:"session_id"`
	TranscriptPath   string         `json:"transcript_path"`
	AgentID          string         `json:"agent_id"`
	AgentType        string         `json:"agent_type"`
	Cwd              string         `json:"cwd"`
	Event            string         `json:"hook_event_name"`
	NotificationType string         `json:"notification_type"`
	ToolName         string         `json:"tool_name"`
	Message          string         `json:"message"`
	RawToolInput     jsontext.Value `json:"tool_input"`
}

type hookToolInput struct {
	Command     string `json:"command"`
	FilePath    string `json:"file_path"`
	Description string `json:"description"`
	Pattern     string `json:"pattern"`
}

// ReadHookStdin fills ev from the hook JSON on stdin, when stdin is a pipe (not a terminal)
// and delivers it promptly. Values given on the command line win.
func ReadHookStdin(ev *HookEvent) {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice != 0 {
		return
	}
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(os.Stdin, maxHookStdin))
		done <- b
	}()
	select {
	case b := <-done:
		ApplyHookInput(ev, b)
	case <-time.After(hookStdinWait):
	}
}

// ApplyHookInput merges a hook's stdin JSON into ev (fields already set are kept).
func ApplyHookInput(ev *HookEvent, raw []byte) {
	var in hookInput
	if len(raw) == 0 || json.Unmarshal(raw, &in, protocol.JSONOptions) != nil {
		return
	}
	if ev.SessionID == "" {
		ev.SessionID = in.SessionID
	}
	if ev.TranscriptPath == "" {
		ev.TranscriptPath = in.TranscriptPath
	}
	if ev.AgentID == "" {
		ev.AgentID = in.AgentID
	}
	if ev.AgentType == "" {
		ev.AgentType = in.AgentType
	}
	if ev.Cwd == "" {
		ev.Cwd = in.Cwd
	}
	if in.Event != "" && (ev.Event == "" || ev.Event == "working") {
		ev.Event = in.Event
	}
	if ev.NotificationType == "" && in.NotificationType != "" {
		ev.NotificationType = in.NotificationType
	}
	if ev.Tool == "" {
		ev.Tool = in.ToolName
	}
	var ti hookToolInput
	if len(in.RawToolInput) > 0 {
		_ = json.Unmarshal(in.RawToolInput, &ti, protocol.JSONOptions)
	}
	if ev.Message == "" {
		switch {
		case in.Message != "":
			ev.Message = in.Message
		case in.ToolName != "":
			ev.Message = hookToolLabel(in.ToolName, ti)
		}
	}
	if ev.FilePath == "" && ti.FilePath != "" && isEditTool(in.ToolName) {
		ev.FilePath = ti.FilePath
	}
	if ev.PendingCall == nil && strings.EqualFold(ev.Event, "PermissionRequest") && in.ToolName != "" && len(in.RawToolInput) > 0 {
		tc := chat.ClaudeToolCall("", in.ToolName, in.RawToolInput)
		tc.Input = chat.Redact(string(in.RawToolInput))
		if call := protocol.ObservedPendingCallOf(tc, ""); call != nil {
			if in.AgentType != "" {
				subNote := "From " + strings.TrimSpace(in.AgentType) + " subagent"
				if call.Note == "" {
					call.Note = subNote
				} else {
					call.Note = subNote + " · " + call.Note
				}
			}
			ev.PendingCall = call
		}
	}
}

func isEditTool(name string) bool {
	switch strings.ToLower(name) {
	case "edit", "write", "multiedit", "notebookedit":
		return true
	}
	return false
}

// hookToolLabel is a short line for a tool call ("Bash: go test ./...").
func hookToolLabel(toolName string, ti hookToolInput) string {
	arg := ti.Description
	switch {
	case ti.Command != "":
		arg = ti.Command
	case ti.FilePath != "":
		arg = ti.FilePath
	case ti.Pattern != "":
		arg = ti.Pattern
	}
	arg = textutil.Clip(arg, 100)

	if arg == "" {
		return toolName
	}
	return toolName + ": " + arg
}
