package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

// An ordinary word ("inspect", "invest") has the shape of an
// issue ID. A prose question that mentions its issue as shown (I7QK3M or
// I7QK3M-<slug>) next to such a word still expires once that issue settles: a mention
// that names no issue is ignored instead of keeping the question open forever.
func TestSettledIssueExpiresProseQuestionDespiteSIDShapedWords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Title: "Cache eviction", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(prompt string) store.Question {
		t.Helper()
		chat := cs.createChat(t, map[string]any{"title": prompt}) // one each: a newer prose question supersedes
		q, err := cs.st.CreateQuestion(ctx, store.Question{ChatID: chat.ID, Source: store.QuestionSourceProse, Prompt: prompt, AllowText: true})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	byShown := ask("Should I inspect and invest more time in " + store.IssueRef(tk) + "?")
	byStored := ask("Do you want me to increase the timeout for " + tk.SID + "?")
	other := ask("Should I inspect the logs?") // names no issue: never expired by an issue

	named, mentioned := questionIssueRefs(byShown)
	if len(named) != 0 || !containsStr(mentioned, tk.SID) {
		t.Fatalf("refs of %q = %v / %v, want a mention of %s", byShown.Prompt, named, mentioned, tk.SID)
	}

	tk.Status = store.IssueStatusDone
	if tk, err = cs.st.UpdateIssue(ctx, tk); err != nil {
		t.Fatal(err)
	}
	cs.h.expireSettledIssueQuestions(ctx, tk)
	for _, q := range []store.Question{byShown, byStored} {
		got, _ := cs.st.GetQuestion(ctx, q.ID)
		if got.Status != store.QuestionExpired {
			t.Errorf("%q: status %q, want expired", q.Prompt, got.Status)
		}
	}
	if got, _ := cs.st.GetQuestion(ctx, other.ID); got.Status != store.QuestionOpen {
		t.Errorf("%q: status %q, want open", other.Prompt, got.Status)
	}
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// Question references: sids are found as stored or as shown (T7QK3M, I7QK3M-<slug>), stored
// lower-case, and a sid-shaped word that names no record ("message", "inspect") is dropped
// instead of becoming a ref card and an issue group key.
func TestQuestionRefsFindShownSIDsAndDropSIDShapedWords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Title: "Auth retry"})
	if err != nil {
		t.Fatal(err)
	}
	text := "Should I inspect the message queue before " + store.IssueRef(tk) + " lands? See also SYR-2Q0CH."
	var got []string
	for _, r := range detectRefs(text) {
		got = append(got, r.Kind+":"+r.Ref)
	}
	if want := "issue:SYR-2Q0CH issue:inspect machine:message issue:" + tk.SID; strings.Join(got, " ") != want {
		t.Fatalf("detectRefs = %v, want %s", got, want)
	}
	got = got[:0]
	for _, r := range cs.h.questionRefs(ctx, text) {
		got = append(got, r.Kind+":"+r.Ref)
	}
	if want := "issue:SYR-2Q0CH issue:" + tk.SID; strings.Join(got, " ") != want {
		t.Fatalf("questionRefs = %v, want %s", got, want)
	}
	q := store.Question{Refs: cs.h.questionRefs(ctx, text)}
	if key := questionGroupKey(q, store.ChatSession{ID: "c1"}); key != "issue:SYR-2Q0CH" {
		t.Fatalf("group key = %q", key)
	}
	if key := questionGroupKey(store.Question{Refs: cs.h.questionRefs(ctx, "Should I inspect it?")}, store.ChatSession{ID: "c1"}); key != "chat:c1" {
		t.Fatalf("a sid-shaped word must not become an issue group key: %q", key)
	}
}
