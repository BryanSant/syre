package observe

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
)

func TestObserveToolCallLongInputValidJSON(t *testing.T) {
	big := strings.Repeat("line of code\n", 500) // ~6.5 KB (> 4000 byte cap)

	// agy write_file
	agyArgs, _ := json.Marshal(map[string]any{"Content": big, "Path": "/w/big.go", "Overwrite": true})
	agyCall := pb(1, "id1", 2, "write_file", 3, agyArgs)
	tcAgy := agyCallFrom(agyCall)
	var gotAgy map[string]any
	if err := json.Unmarshal([]byte(tcAgy.Input), &gotAgy); err != nil {
		t.Fatalf("agy input invalid JSON: %v", err)
	}
	if gotAgy["Path"] != "/w/big.go" || gotAgy["Overwrite"] != true {
		t.Fatalf("agy fields lost: %v", gotAgy)
	}

	// copilot edit
	copArgs, _ := json.Marshal(map[string]any{"content": big, "path": "/w/big.go"})
	tcCop := copilotToolCall("id2", "write", "", jsontext.Value(copArgs))
	var gotCop map[string]any
	if err := json.Unmarshal([]byte(tcCop.Input), &gotCop); err != nil {
		t.Fatalf("copilot input invalid JSON: %v", err)
	}
	if gotCop["path"] != "/w/big.go" {
		t.Fatalf("copilot path lost: %v", gotCop)
	}

	// cursor Shell
	curArgs, _ := json.Marshal(map[string]any{"command": big, "description": "long cmd", "block_until_ms": 5000})
	tcCur := cursorToolCall("id3", "Shell", jsontext.Value(curArgs))
	var gotCur map[string]any
	if err := json.Unmarshal([]byte(tcCur.Input), &gotCur); err != nil {
		t.Fatalf("cursor input invalid JSON: %v", err)
	}
	if gotCur["description"] != "long cmd" || gotCur["block_until_ms"] != float64(5000) {
		t.Fatalf("cursor fields lost: %v", gotCur)
	}

	// codex function_call (JSON args)
	codArgs, _ := json.Marshal(map[string]any{"cmd": big, "workdir": "/w", "yield_time_ms": 1000})
	tcCod := codexToolCall("id4", "exec_command", string(codArgs))
	var gotCod map[string]any
	if err := json.Unmarshal([]byte(tcCod.Input), &gotCod); err != nil {
		t.Fatalf("codex input invalid JSON: %v", err)
	}
	if gotCod["workdir"] != "/w" || gotCod["yield_time_ms"] != float64(1000) {
		t.Fatalf("codex fields lost: %v", gotCod)
	}
}
