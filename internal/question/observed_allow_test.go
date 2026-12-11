package question

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The turns Allow and Deny resume an adopted session with are Syre's own words, naming
// the call the native prompt showed.
func TestObservedAllowAndDenyReplies(t *testing.T) {
	call := &protocol.ObservedPendingCall{Tool: "Edit", Action: protocol.PermissionActionEdit, Paths: []string{"/work/a.go", "/work/b.go"}}
	perm, key := observedPermission(call)
	if perm == nil || key == "" {
		t.Fatalf("permission of %+v = %+v, key %q", call, perm, key)
	}
	q := store.Question{Kind: store.QuestionKindPermission, Source: store.QuestionSourceObserved, Prompt: "Edit 2 files", Permission: perm, Options: observedPermissionOptions()}

	allow := proseReplyText(q, store.QuestionAnswer{OptionID: observedOptionAllow})
	wantAllow := "Continue with what you were doing. You were waiting for my permission for this action, and I allow it:\n\nEdit: /work/a.go, /work/b.go\n\nRun it again now (this session moved into Syre, so the earlier request was not carried out), then carry on."
	if allow != wantAllow {
		t.Errorf("allow reply = %q, want %q", allow, wantAllow)
	}
	if got := proseReplyText(q, store.QuestionAnswer{OptionID: observedOptionAllow, Text: " Then run the tests. "}); got != wantAllow+"\n\nThen run the tests." {
		t.Errorf("allow reply with a note = %q", got)
	}

	deny := proseReplyText(q, store.QuestionAnswer{OptionID: observedOptionDeny})
	wantDeny := "I decline the action you were waiting for my permission for. Do not run it:\n\nEdit: /work/a.go, /work/b.go\n\nWait for my next instruction."
	if deny != wantDeny {
		t.Errorf("deny reply = %q, want %q", deny, wantDeny)
	}
	wantNote := "I decline the action you were waiting for my permission for. Do not run it:\n\nEdit: /work/a.go, /work/b.go\n\nOnly a.go needs it."
	if got := proseReplyText(q, store.QuestionAnswer{OptionID: observedOptionDeny, Text: "Only a.go needs it."}); got != wantNote {
		t.Errorf("deny reply with a note = %q, want %q", got, wantNote)
	}
	// Typed text alone is the reply as typed, as on any observed prompt.
	if got := proseReplyText(q, store.QuestionAnswer{Text: "what is in dist?"}); got != "what is in dist?" {
		t.Errorf("typed reply = %q", got)
	}
}

// Only a call that can be told from another makes a permission question.
func TestObservedPermissionNeedsAComparableCall(t *testing.T) {
	for name, call := range map[string]*protocol.ObservedPendingCall{
		"no call":      nil,
		"a tool alone": {Tool: "mcp__github__create_issue", Action: protocol.PermissionActionOther, Summary: "Create an issue"},
		"no tool":      {Action: protocol.PermissionActionRun, Command: "ls"},
		"a cut value":  {Tool: "Bash", Action: protocol.PermissionActionRun, Command: "cat <<EOF…"},
	} {
		if perm, key := observedPermission(call); perm != nil || key != "" {
			t.Errorf("%s: permission %+v, key %q; want none", name, perm, key)
		}
	}
}

// The Auto countdown that governs a managed chat's permission prompts refuses an
// observed session's.
func TestAutoPermissionCountdownRefusesObserved(t *testing.T) {
	q := store.Question{ID: "q1", TaskID: "t1", Kind: store.QuestionKindPermission, Source: store.QuestionSourceObserved,
		Status: store.QuestionOpen, Options: observedPermissionOptions()}
	if !isObservedQuestion(q) {
		t.Fatal("a question on an unadopted observed task is not seen as observed")
	}
	// No store is reached: the refusal comes first.
	if (&Service{}).tryAutoPermissionCountdown(t.Context(), q) {
		t.Fatal("a countdown was scheduled for an observed session's permission prompt")
	}
}
