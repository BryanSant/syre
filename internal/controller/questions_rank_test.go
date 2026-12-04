package controller

import (
	"context"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func TestAskUserImpactValidationAndStoreRoundTrip(t *testing.T) {
	t.Parallel()
	base := askUserInput{
		Question: "Drop the legacy index?",
		Context:  "Ticket SYR-6J16V touches questions table.",
		WhyNow:   "Need to choose before writing SQL.",
		Options: []askOption{
			{Label: "Yes", Consequence: "Removes unused index", Recommended: true},
			{Label: "No", Consequence: "Keeps index"},
		},
		Rationale: "Index is never read.",
	}

	// Empty impact defaults to medium and passes validation.
	if err := validateAsk(normalizeAskInput(base)); err != nil {
		t.Fatalf("empty impact should pass: %v", err)
	}
	// Valid levels (case-insensitive / trimmed) pass.
	for _, raw := range []string{"low", "MEDIUM", " high "} {
		in := base
		in.Impact = raw
		norm := normalizeAskInput(in)
		if err := validateAsk(norm); err != nil {
			t.Fatalf("impact %q should pass: %v", raw, err)
		}
		if norm.Impact != strings.ToLower(strings.TrimSpace(raw)) {
			t.Fatalf("normalized impact = %q, want %q", norm.Impact, strings.ToLower(strings.TrimSpace(raw)))
		}
	}
	// Invalid impact is rejected cleanly.
	bad := base
	bad.Impact = "critical"
	verr := validateAsk(normalizeAskInput(bad))
	if verr == nil || !strings.Contains(verr.Error(), "impact") {
		t.Fatalf("expected impact validation error, got %v", verr)
	}

	// Store round-trip (Create, Get, Update) + EffectiveImpact().
	cs := newChatServer(t)
	ctx := context.Background()
	q, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID:        "c1",
		Kind:          store.QuestionKindQuestion,
		Source:        store.QuestionSourceAskUser,
		Prompt:        "Schema change?",
		Impact:        store.QuestionImpactHigh,
		Reversibility: store.QuestionReversibilityHardToReverse,
		Blocks:        []string{"tk-1", "tk-2"},
		Status:        store.QuestionOpen,
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	got, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatalf("GetQuestion: %v", err)
	}
	if got.Impact != store.QuestionImpactHigh || got.Reversibility != store.QuestionReversibilityHardToReverse {
		t.Fatalf("got impact=%q reversibility=%q, want high/hard_to_reverse", got.Impact, got.Reversibility)
	}
	if got.EffectiveImpact() != store.QuestionImpactHigh {
		t.Fatalf("EffectiveImpact = %q, want high", got.EffectiveImpact())
	}

	got.Impact = ""
	if err := cs.st.UpdateQuestion(ctx, got); err != nil {
		t.Fatalf("UpdateQuestion: %v", err)
	}
	updated, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatalf("GetQuestion after update: %v", err)
	}
	if updated.Impact != "" || updated.EffectiveImpact() != store.QuestionImpactMedium {
		t.Fatalf("after clear: impact=%q effective=%q, want ''/medium", updated.Impact, updated.EffectiveImpact())
	}
}

func TestRankDeterministicQueueOrder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ptr := func(d time.Duration) *time.Time {
		tm := now.Add(d)
		return &tm
	}
	mk := func(id string, fn func(*QuestionView)) QuestionView {
		v := QuestionView{
			Question: store.Question{
				ID:           id,
				SID:          "q-" + id,
				Status:       store.QuestionOpen,
				BlockedSince: now.Add(-5 * time.Minute),
				CreatedAt:    now.Add(-5 * time.Minute),
				UpdatedAt:    now.Add(-5 * time.Minute),
			},
		}
		if fn != nil {
			fn(&v)
		}
		return v
	}

	views := []QuestionView{
		// Closed items (bucket 2): newest UpdatedAt first.
		mk("closed-old", func(v *QuestionView) {
			v.Status = store.QuestionAnswered
			v.Impact = store.QuestionImpactHigh
			v.Blocks = []string{"tk-1", "tk-2", "tk-3"}
			v.UpdatedAt = now.Add(-10 * time.Minute)
		}),
		mk("closed-new", func(v *QuestionView) {
			v.Status = store.QuestionAnswered
			v.UpdatedAt = now.Add(-1 * time.Minute)
		}),
		// Snoozed item (bucket 1): after all active pending items even if high impact + blocks + countdown.
		mk("snoozed", func(v *QuestionView) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityHardToReverse
			v.Blocks = []string{"tk-1", "tk-2", "tk-3", "tk-4"}
			v.SnoozedUntil = ptr(30 * time.Minute)
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(10 * time.Second)}
		}),
		// Tier 4: Wait age (oldest first) + CreatedAt fallback when BlockedSince is zero.
		mk("low-young", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.BlockedSince = now.Add(-2 * time.Minute)
		}),
		mk("low-old-created", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.BlockedSince = time.Time{}
			v.CreatedAt = now.Add(-20 * time.Minute)
		}),
		// Tier 3: Impact & reversibility (high > medium/"" > low; hard_to_reverse > reversible/"").
		mk("med-rev", func(v *QuestionView) {
			v.Impact = store.QuestionImpactMedium
			v.Reversibility = store.QuestionReversibilityReversible
		}),
		mk("med-default-older", func(v *QuestionView) {
			v.Impact = "" // treated as medium
			v.BlockedSince = now.Add(-10 * time.Minute)
		}),
		mk("med-hard", func(v *QuestionView) {
			v.Impact = store.QuestionImpactMedium
			v.Reversibility = store.QuestionReversibilityHardToReverse
		}),
		mk("high-rev", func(v *QuestionView) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityReversible
		}),
		mk("high-hard", func(v *QuestionView) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityHardToReverse
		}),
		// Held countdown does NOT win Tier 1 — falls through to Tier 3 (medium/reversible).
		mk("held-timer", func(v *QuestionView) {
			v.BlockedSince = now.Add(-1 * time.Minute)
			v.Delegation = &store.QuestionDelegation{
				State:     store.DelegationDecided,
				DeliverAt: ptr(5 * time.Second),
				HeldAt:    ptr(-10 * time.Second),
			}
		}),
		// Hard-stop permission does NOT win Tier 1 even if Delegation is present.
		mk("hard-stop", func(v *QuestionView) {
			v.HardStop = true
			v.BlockedSince = now.Add(-3 * time.Minute)
			v.Delegation = &store.QuestionDelegation{
				State:     store.DelegationDecided,
				DeliverAt: ptr(5 * time.Second),
			}
		}),
		// Tier 2: Downstream blast radius (len(Blocks) descending).
		mk("blocks-1-low", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Blocks = []string{"tk-1"}
		}),
		mk("blocks-3-low", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Blocks = []string{"tk-1", "tk-2", "tk-3"}
		}),
		// Tier 1: Active unheld countdowns first, soonest expiry first.
		mk("countdown-90s", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(90 * time.Second)}
		}),
		mk("countdown-20s", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(20 * time.Second)}
		}),
	}

	sortQueue(views, now)

	var got []string
	for _, v := range views {
		got = append(got, v.ID)
	}
	want := []string{
		// Tier 1: imminent unheld countdowns (soonest first)
		"countdown-20s",
		"countdown-90s",
		// Tier 2: downstream blast radius (more blocks first)
		"blocks-3-low",
		"blocks-1-low",
		// Tier 3: impact & reversibility
		"high-hard",
		"high-rev",
		"med-hard",
		// Tier 4: wait age among medium/reversible (10m, 5m, 3m, 1m)
		"med-default-older",
		"med-rev",
		"hard-stop",
		"held-timer",
		// Low impact sorted by wait age (20m via CreatedAt fallback, then 2m)
		"low-old-created",
		"low-young",
		// Snoozed pending after active pending
		"snoozed",
		// Closed after pending (newest UpdatedAt first)
		"closed-new",
		"closed-old",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sortQueue order mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestRankDerivedBlocksFromTicketDAG(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	proj := store.Project{ID: "proj-dag-rank", Name: "dag-rank"}
	if err := cs.st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mkTicket := func(title, status string) store.Ticket {
		t.Helper()
		tk, err := cs.st.CreateTicket(ctx, store.Ticket{
			ProjectID: proj.ID,
			Kind:      store.TicketKindFeature,
			Title:     title,
			Status:    status,
		})
		if err != nil {
			t.Fatalf("CreateTicket %q: %v", title, err)
		}
		return tk
	}
	// DAG:
	//   tkA (running) blocks tkB (ready), tkC (backlog), tkDone (done), tkCanceled (canceled)
	//   tkB and tkC both block tkD (ready) -> diamond verifies transitive + deduplicated
	//   tkDone blocks tkBehindDone (ready) -> skipped because tkDone is already done
	//   tkLeaf (running) blocks nothing
	tkA := mkTicket("Root blocker", store.TicketStatusRunning)
	tkB := mkTicket("Direct downstream B", store.TicketStatusReady)
	tkC := mkTicket("Direct downstream C", store.TicketStatusBacklog)
	tkD := mkTicket("Transitive downstream D", store.TicketStatusReady)
	tkDone := mkTicket("Already done downstream", store.TicketStatusDone)
	tkCanceled := mkTicket("Canceled downstream", store.TicketStatusCanceled)
	tkBehindDone := mkTicket("Behind done downstream", store.TicketStatusReady)
	tkLeaf := mkTicket("Unblocking leaf ticket", store.TicketStatusRunning)

	edges := [][2]string{
		{tkB.ID, tkA.ID},
		{tkC.ID, tkA.ID},
		{tkD.ID, tkB.ID},
		{tkD.ID, tkC.ID},
		{tkDone.ID, tkA.ID},
		{tkCanceled.ID, tkA.ID},
		{tkBehindDone.ID, tkDone.ID},
	}
	for _, e := range edges {
		if err := cs.st.AddTicketEdge(ctx, e[0], e[1]); err != nil {
			t.Fatalf("AddTicketEdge(%s blocked_by %s): %v", e[0], e[1], err)
		}
	}

	chatA := store.ChatSession{
		ID:       "chat-ticket-a",
		Title:    "Chat A",
		Backend:  store.ChatBackendAgent,
		Agent:    "codex",
		TicketID: tkA.ID,
	}
	if err := cs.st.CreateChatSession(ctx, chatA); err != nil {
		t.Fatalf("CreateChatSession A: %v", err)
	}
	chatLeaf := store.ChatSession{
		ID:       "chat-ticket-leaf",
		Title:    "Chat Leaf",
		Backend:  store.ChatBackendAgent,
		Agent:    "codex",
		TicketID: tkLeaf.ID,
	}
	if err := cs.st.CreateChatSession(ctx, chatLeaf); err != nil {
		t.Fatalf("CreateChatSession Leaf: %v", err)
	}

	// Ask an older question on the unblocking leaf ticket first, with no manual blocks[].
	qLeaf, _, err := cs.h.createOrReuseQuestion(ctx, chatLeaf, store.Question{
		ChatID: chatLeaf.ID,
		Kind:   store.QuestionKindQuestion,
		Source: store.QuestionSourceAskUser,
		Prompt: "Proceed with leaf refactor?",
	})
	if err != nil {
		t.Fatalf("createOrReuseQuestion leaf: %v", err)
	}
	qLeaf.BlockedSince = time.Now().Add(-30 * time.Minute)
	if err := cs.st.UpdateQuestion(ctx, qLeaf); err != nil {
		t.Fatalf("UpdateQuestion leaf: %v", err)
	}

	// Ask a younger, otherwise identical question on Ticket A, with no manual blocks[].
	qA, _, err := cs.h.createOrReuseQuestion(ctx, chatA, store.Question{
		ChatID: chatA.ID,
		Kind:   store.QuestionKindQuestion,
		Source: store.QuestionSourceAskUser,
		Prompt: "Proceed with root API shape?",
	})
	if err != nil {
		t.Fatalf("createOrReuseQuestion A: %v", err)
	}
	qA.BlockedSince = time.Now().Add(-1 * time.Minute)
	if err := cs.st.UpdateQuestion(ctx, qA); err != nil {
		t.Fatalf("UpdateQuestion A: %v", err)
	}

	wantBlocks := []string{
		"ticket " + tkB.SID,
		"ticket " + tkC.SID,
		"ticket " + tkD.SID,
	}
	sort.Strings(wantBlocks)

	if !slices.Equal(qA.Blocks, wantBlocks) {
		t.Fatalf("qA.Blocks = %v, want %v", qA.Blocks, wantBlocks)
	}
	if len(qLeaf.Blocks) != 0 {
		t.Fatalf("qLeaf.Blocks = %v, want empty", qLeaf.Blocks)
	}

	// Queue must deterministically rank Ticket A's question ahead of the older leaf question.
	views, err := cs.h.questionQueue(ctx, false, "")
	if err != nil {
		t.Fatalf("questionQueue: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("got %d queued questions, want 2", len(views))
	}
	if views[0].ID != qA.ID || views[1].ID != qLeaf.ID {
		t.Fatalf("queue order = [%s, %s], want [%s (blocker), %s (leaf)]", views[0].ID, views[1].ID, qA.ID, qLeaf.ID)
	}

	// Also verify indirect binding via cs.TaskID -> task.TicketID (when cs.TicketID is empty).
	taskA := store.Task{
		ID:        "task-ticket-a",
		ProjectID: proj.ID,
		TicketID:  tkA.ID,
		Prompt:    "Work on tkA",
		Status:    "running",
	}
	if err := cs.st.CreateTask(ctx, taskA); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	chatViaTask := store.ChatSession{
		ID:      "chat-via-task-a",
		Title:   "Chat via Task A",
		Backend: store.ChatBackendAgent,
		Agent:   "codex",
		TaskID:  taskA.ID,
	}
	if err := cs.st.CreateChatSession(ctx, chatViaTask); err != nil {
		t.Fatalf("CreateChatSession via task: %v", err)
	}
	qViaTask, _, err := cs.h.createOrReuseQuestion(ctx, chatViaTask, store.Question{
		ChatID: chatViaTask.ID,
		Kind:   store.QuestionKindQuestion,
		Source: store.QuestionSourceAskUser,
		Prompt: "Confirm task-bound ticket decision?",
	})
	if err != nil {
		t.Fatalf("createOrReuseQuestion via task: %v", err)
	}
	if !slices.Equal(qViaTask.Blocks, wantBlocks) {
		t.Fatalf("qViaTask.Blocks = %v, want %v", qViaTask.Blocks, wantBlocks)
	}
}
