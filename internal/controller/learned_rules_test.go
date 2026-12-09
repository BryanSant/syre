package controller

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// learnRig is a synthetic fleet, all linux/amd64: small (8 GB, 7 GB free), big
// (64 GB, 3 GB free) and huge (128 GB, 2.5 GB free). The work key's profile says it
// peaks at 2 GB (the OOM on small says otherwise), so by score it goes to small, the
// machine with the most room to spare; only a rule sends it elsewhere.
type learnRig struct {
	*chatServer
	n int
}

const learnKey = "ml/train"

func newLearnRig(t *testing.T) *learnRig {
	t.Helper()
	cs := newChatServer(t)
	if err := cs.st.UpsertWorkProfile(t.Context(), store.WorkProfile{WorkKey: learnKey, MachineClass: "linux/amd64", Runs: 3, PeakRSSMaxMB: 2000}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		id, name string
		ramMB    uint64
		usedMB   uint64
	}{{"w-small", "small", 8192, 1024}, {"w-big", "big", 65536, 62536}, {"w-huge", "huge", 131072, 128572}} {
		info := testWorkerInfo(m.id, m.name)
		info.Facts = &protocol.MachineFacts{RAMTotalMB: m.ramMB}
		cs.connectWorker(t, info, nil, m.id)
		cs.h.mu.Lock()
		cs.h.workerMetrics[m.id] = &protocol.WorkerMetrics{MemTotalMB: m.ramMB, MemUsedMB: m.usedMB}
		cs.h.mu.Unlock()
	}
	return &learnRig{chatServer: cs}
}

// task stores a task of the work key on workerID.
func (r *learnRig) task(t *testing.T, workerID string) store.Task {
	t.Helper()
	r.n++
	tk := store.Task{ID: "t-" + workerID + "-" + string(rune('a'+r.n)), Agent: "mock", Workdir: "/src/train", WorkerID: workerID,
		WorkKey: learnKey, Status: protocol.TaskStatusRunning, CreatedAt: time.Now().UTC()}
	if err := r.st.CreateTask(t.Context(), tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

// fail records the task's attempt as ended with category on its machine.
func (r *learnRig) fail(t *testing.T, tk store.Task, category protocol.ErrorKind) store.Attempt {
	t.Helper()
	now := time.Now().UTC()
	code := 137
	a, err := r.st.UpsertAttempt(t.Context(), store.Attempt{TaskID: tk.ID, Attempt: 1, WorkerID: tk.WorkerID, Agent: "mock",
		StartedAt: &now, EndedAt: &now, Status: store.AttemptFailed, FailureCategory: category, ExitCode: &code})
	if err != nil {
		t.Fatal(err)
	}
	r.h.attemptEnded(t.Context(), "", tk.ID, a.Attempt)
	return a
}

// migrateTo records what MigrateTask does for prev: a new task on workerID with an
// open attempt (cause migration) continuing prev.
func (r *learnRig) migrateTo(t *testing.T, prev store.Attempt, workerID string) (store.Task, store.Attempt) {
	t.Helper()
	nt := r.task(t, workerID)
	now := time.Now().UTC()
	a, err := r.st.UpsertAttempt(t.Context(), store.Attempt{TaskID: nt.ID, Attempt: prev.Attempt + 1, WorkerID: workerID, Agent: "mock",
		QueuedAt: &now, StartedAt: &now, Cause: store.AttemptCauseMigration, PrevAttemptID: prev.ID, Detail: "Migrated from small"})
	if err != nil {
		t.Fatal(err)
	}
	return nt, a
}

// finish ends the migrated task the way a worker's task.status does.
func (r *learnRig) finish(t *testing.T, nt store.Task, status string) {
	t.Helper()
	dig := protocol.RunDigest{Agent: "mock", Status: store.AttemptCompleted}
	taskStatus := protocol.TaskStatusCompleted
	if status == store.AttemptFailed {
		dig.Status, dig.Failure, taskStatus = store.AttemptFailed, &protocol.DigestFailure{Category: protocol.ErrKindOOM}, protocol.TaskStatusFailed
	}
	zero := 0
	r.h.recordAdHocAttempt(t.Context(), nt, nt.WorkerID, dig, taskStatus, &zero)
}

func (r *learnRig) explain(t *testing.T) fleetapi.PlacementExplanation {
	t.Helper()
	code, raw := r.api(t, "POST", "/api/placement/explain", map[string]any{"agent": "mock", "repo_path": "/src/train", "prompt": "train", "work_key": learnKey})
	var res fleetapi.DispatchResult
	if code != 200 || json.Unmarshal(raw, &res) != nil || res.Placement == nil {
		t.Fatalf("explain: %d %s", code, raw)
	}
	return *res.Placement
}

func (r *learnRig) learned(t *testing.T, all bool) []store.PlacementRule {
	t.Helper()
	at := r.h.directiveClock()
	if all {
		at = time.Time{}
	}
	rules, err := r.st.ListPlacementRules(t.Context(), at)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.PlacementRule
	for _, rl := range rules {
		if rl.Provenance == store.RuleProvenanceLearned {
			out = append(out, rl)
		}
	}
	return out
}

// The scenario of SYR-03M8W / SYR-KX2YR: the work OOMs on small, migrates to big and
// succeeds there; the hub learns "prefer linux/amd64/64g+" for the work key with the
// evidence, the next dispatch of the work key goes to the large class, and
// explain_placement cites the rule.
func TestLearnedRuleFromSuccessfulMigration(t *testing.T) {
	t.Parallel()
	r := newLearnRig(t)
	if got := r.explain(t); got.WorkerID != "w-small" || len(got.Detail.Rules) != 0 {
		t.Fatalf("before learning, by score: %s, rules %v", got.WorkerID, got.Detail.Rules)
	}

	failed := r.fail(t, r.task(t, "w-small"), protocol.ErrKindOOM)
	if n := len(r.learned(t, true)); n != 0 {
		t.Fatalf("a failure alone taught %d rules", n)
	}
	nt, migrated := r.migrateTo(t, failed, "w-big")
	r.finish(t, nt, store.AttemptCompleted)

	rules := r.learned(t, false)
	if len(rules) != 1 {
		t.Fatalf("learned rules: %+v", rules)
	}
	rule := rules[0]
	if rule.ScopeKind != store.RuleScopeWorkKey || rule.ScopeValue != learnKey || rule.Effect != store.RuleEffectPrefer ||
		rule.TargetKind != store.RuleTargetClass || rule.Target != "linux/amd64/64g+" {
		t.Fatalf("rule: %+v", rule)
	}
	if rule.ExpiresAt == nil || rule.ExpiresAt.Sub(rule.CreatedAt) != learnedRuleTTL {
		t.Fatalf("expiry: %v (created %v)", rule.ExpiresAt, rule.CreatedAt)
	}
	ev, ok := learnedEvidence(rule)
	if !ok || ev.FailedAttemptID != failed.ID || ev.SucceededAttemptID != migrated.ID || ev.FailureCategory != protocol.ErrKindOOM ||
		ev.SourceMachine != "w-small" || ev.TargetMachine != "w-big" || ev.SourceClass != "linux/amd64/8g" || ev.TargetClass != "linux/amd64/64g" ||
		!strings.Contains(ev.Summary, "oom on small") {
		t.Fatalf("evidence: %+v (%s)", ev, rule.Evidence)
	}

	// The next dispatch of the work key goes to the large class (big has the most
	// room in it), and the explanation cites the rule with its evidence.
	got := r.explain(t)
	if got.WorkerID != "w-big" {
		t.Fatalf("after learning: placed on %s", got.WorkerID)
	}
	if len(got.Detail.Rules) != 1 || got.Detail.Rules[0].ID != rule.ID || !strings.Contains(got.Detail.Rules[0].Evidence, failed.ID) {
		t.Fatalf("explain rules: %+v", got.Detail.Rules)
	}
	for _, s := range got.Detail.Ranked {
		if want := s.ID != "w-small"; (s.Rule > 0) != want {
			t.Fatalf("rule bonus on %s: %v (the 64g+ class is big and huge)", s.ID, s.Rule)
		}
	}
	res, err := r.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{Agent: "mock", RepoPath: "/src/train", Prompt: "train again", WorkKey: learnKey})
	if err != nil || res.WorkerID != "w-big" {
		t.Fatalf("real dispatch: %+v %v", res, err)
	}
	// The rule's creation is audited.
	events, _ := r.st.ListAudit(t.Context(), store.AuditFilter{Action: AuditPlacementRuleCreate})
	if len(events) != 1 || !strings.Contains(events[0].Message, "Learned placement rule") {
		t.Fatalf("audit: %+v", events)
	}
}

// Nothing is learned from a migration whose previous run did not fail with a
// classified failure, nor from a migrated run that failed.
func TestNoLearnedRuleWithoutClassifiedFailure(t *testing.T) {
	t.Parallel()
	r := newLearnRig(t)
	prev := r.fail(t, r.task(t, "w-small"), protocol.ErrKindAgentError)
	nt, _ := r.migrateTo(t, prev, "w-big")
	r.finish(t, nt, store.AttemptCompleted)

	oom := r.fail(t, r.task(t, "w-small"), protocol.ErrKindOOM)
	nt2, _ := r.migrateTo(t, oom, "w-big")
	r.finish(t, nt2, store.AttemptFailed)

	// A plain (non-migrated) success after an OOM elsewhere teaches nothing either.
	plain := r.task(t, "w-big")
	r.finish(t, plain, store.AttemptCompleted)
	if rules := r.learned(t, true); len(rules) != 0 {
		t.Fatalf("learned without a classified failure: %+v", rules)
	}
}

// The same lesson learned twice is one rule; a classified failure on the learned
// class ends it; and it lapses at its review date.
func TestLearnedRuleNoDuplicatesWeakensAndExpires(t *testing.T) {
	t.Parallel()
	r := newLearnRig(t)
	learn := func(to string) {
		t.Helper()
		nt, _ := r.migrateTo(t, r.fail(t, r.task(t, "w-small"), protocol.ErrKindOOM), to)
		r.finish(t, nt, store.AttemptCompleted)
	}
	learn("w-big")
	learn("w-big")
	if rules := r.learned(t, true); len(rules) != 1 {
		t.Fatalf("after learning twice: %+v", rules)
	}
	// A migration to huge teaches 128g+: it replaces the 64g+ rule for oom.
	learn("w-huge")
	if rules := r.learned(t, false); len(rules) != 1 || rules[0].Target != "linux/amd64/128g+" {
		t.Fatalf("replacement: %+v", rules)
	}

	// An OOM of the work key on huge (in the learned class) ends the rule.
	r.fail(t, r.task(t, "w-huge"), protocol.ErrKindOOM)
	if rules := r.learned(t, false); len(rules) != 0 {
		t.Fatalf("after an OOM on the learned class: %+v", rules)
	}
	if got := r.explain(t); len(got.Detail.Rules) != 0 {
		t.Fatalf("an ended rule still applies: %+v", got.Detail.Rules)
	}

	// Learned again, then the clock passes its review date: it no longer applies.
	learn("w-big")
	if got := r.explain(t); got.WorkerID != "w-big" || len(got.Detail.Rules) != 1 {
		t.Fatalf("relearned: %s %+v", got.WorkerID, got.Detail.Rules)
	}
	later := time.Now().Add(learnedRuleTTL + time.Hour)
	r.h.setDirectiveClock(func() time.Time { return later })
	if got := r.explain(t); got.WorkerID != "w-small" || len(got.Detail.Rules) != 0 {
		t.Fatalf("after expiry: %s %+v", got.WorkerID, got.Detail.Rules)
	}
}

// A failure that does not point at RAM learns the machine, not a class; a failure on
// another machine leaves the rule alone.
func TestLearnedRuleMachineTargetForDiskFull(t *testing.T) {
	t.Parallel()
	r := newLearnRig(t)
	nt, _ := r.migrateTo(t, r.fail(t, r.task(t, "w-small"), protocol.ErrKindDiskFull), "w-huge")
	r.finish(t, nt, store.AttemptCompleted)
	rules := r.learned(t, false)
	if len(rules) != 1 || rules[0].TargetKind != store.RuleTargetMachine || rules[0].Target != "w-huge" {
		t.Fatalf("disk_full rule: %+v", rules)
	}
	r.fail(t, r.task(t, "w-big"), protocol.ErrKindDiskFull)
	if got := r.learned(t, false); len(got) != 1 {
		t.Fatalf("a failure on another machine ended the rule: %+v", got)
	}
	if got := r.explain(t); got.WorkerID != "w-huge" {
		t.Fatalf("placed on %s", got.WorkerID)
	}
}

func TestClassMatchesAtLeastTier(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		class, target string
		want          bool
	}{
		{"linux/amd64/64g", "linux/amd64/64g+", true},
		{"linux/amd64/128g/container", "linux/amd64/64g+", true},
		{"linux/amd64/32g", "linux/amd64/64g+", false},
		{"linux/arm64/128g", "linux/amd64/64g+", false},
		{"linux/amd64", "linux/amd64/64g+", false},
		{"linux/amd64/64g", "linux/amd64", true},
		{"linux/amd64/64g", "linux/amd64/", true},
		{"linux/amd64/64g", "linux/amd64/6", false}, // whole segments only
		{"linux/arm64/16g", "linux/arm", false},
		{"linux/arm/16g", "linux/arm", true},
		{"linux/amd64/64g", "", false},
	} {
		if got := classMatches(c.class, c.target); got != c.want {
			t.Errorf("classMatches(%q, %q) = %v", c.class, c.target, got)
		}
	}
}
