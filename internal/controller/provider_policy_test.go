package controller

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func readyIssue(t *testing.T, st store.Store, proj store.Project, repo store.Repo, title, agent string) store.Issue {
	t.Helper()
	tk, err := st.CreateIssue(context.Background(), store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title,
		Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: agent},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(context.Background(), store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	return tk
}

func accountStamp(t *testing.T, st store.Store, workerID string) time.Time {
	t.Helper()
	recs, err := st.ListAgentAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var latest time.Time
	for _, r := range recs {
		if r.WorkerID == workerID && r.UpdatedAt.After(latest) {
			latest = r.UpdatedAt
		}
	}
	return latest
}

func providerDirectives(t *testing.T, st store.Store) []store.Directive {
	t.Helper()
	list, err := st.ListDirectives(context.Background(), store.DirectiveFilter{
		Kind: store.DirectiveProviderDisable, ActiveOnly: true, Now: time.Now(), Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestIssueFallbackSubstitution(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	proj, repo := createProjectAndRepo(t, th.st, "Billing", true, false)
	tk := readyIssue(t, th.st, proj, repo, "Rotate tokens", "codex")
	until := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	mustDirective(t, th.h, directive.Input{
		Kind: store.DirectiveProviderDisable, Target: "codex", Until: &until,
		Params: store.DirectiveParams{Fallback: "claude"},
	})
	info := testWorkerInfo("w-1", "box-1")
	info.Agents = []string{"codex", "claude"}
	th.markChatCapable(t, "claude", "codex") // before it connects: the pass at connect places the issue once
	fw := th.connectWorker(t, info, nil, "w-1")
	open, err := protocol.DecodePayload[protocol.AgentChatOpen](fw.expect(protocol.MsgAgentChatOpen, 3*time.Second))
	if err != nil || open.IssueSID != tk.SID || open.Agent != "claude" {
		t.Fatalf("fallback dispatch: %+v %v", open, err)
	}
	// Noted once the run has started (right after the open goes out).
	waitFor(t, 3*time.Second, "the attempt to note the substitution", func() bool {
		atts, err := th.st.ListAttempts(ctx, tk.ID, "")
		return err == nil && len(atts) > 0 && strings.Contains(atts[0].Substitution, "substituted claude for codex")
	})
	audits, err := th.st.ListAudit(ctx, store.AuditFilter{Action: AuditPlacementSubstitute, Limit: 10})
	if err != nil || len(audits) != 1 || !strings.Contains(audits[0].Message, "substituted claude for codex") {
		t.Fatalf("audit: %+v %v", audits, err)
	}
	// Later passes leave the running issue (and its audit) alone: one row per started run.
	th.h.SchedulePending(ctx)
	th.h.SchedulePending(ctx)
	if audits, _ := th.st.ListAudit(ctx, store.AuditFilter{Action: AuditPlacementSubstitute, Limit: 10}); len(audits) != 1 {
		t.Fatalf("audits after more passes: %d, want 1", len(audits))
	}
}

// A substitution is audited for a placement whose run started (TestIssueFallbackSubstitution):
// a placement whose run cannot start (here the fallback's only subscription is disabled,
// so the chat gets no subscription lease) is undone, and neither it nor the next pass that tries
// again audits a substitution or notes one on an attempt.
func TestIssueFallbackSubstitutionAuditedOncePerStartedRun(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	proj, repo := createProjectAndRepo(t, th.st, "Billing", true, false)
	tk := readyIssue(t, th.st, proj, repo, "Rotate tokens", "codex")
	until := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	mustDirective(t, th.h, directive.Input{
		Kind: store.DirectiveProviderDisable, Target: "codex", Until: &until,
		Params: store.DirectiveParams{Fallback: "claude"},
	})
	info := testWorkerInfo("w-1", "box-1")
	info.Agents = []string{"codex", "claude"}
	th.markChatCapable(t, "claude", "codex")
	th.provideSubscriptions(t, "w-1", info.Agents)
	claude, err := th.st.ListSubscriptions(ctx, store.SubscriptionFilter{Provider: "claude"})
	if err != nil || len(claude) != 1 {
		t.Fatalf("claude subscriptions: %+v %v", claude, err)
	}
	p := claude[0]
	p.Status = protocol.SubscriptionStatusDisabled
	if err := th.st.UpdateSubscription(ctx, p); err != nil {
		t.Fatal(err)
	}
	fw := th.connectWorker(t, info, nil, "w-1")
	// At least two passes have tried to place it (the one at connect and another).
	waitFor(t, 5*time.Second, "two placement attempts", func() bool {
		th.h.SchedulePending(ctx)
		atts, _ := th.st.ListAttempts(ctx, tk.ID, "")
		return len(atts) >= 2
	})
	if got := fw.drain(protocol.MsgAgentChatOpen, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("a run started without a lease: %d opens", len(got))
	}
	audits, err := th.st.ListAudit(ctx, store.AuditFilter{Action: AuditPlacementSubstitute, Limit: 10})
	if err != nil || len(audits) != 0 {
		t.Fatalf("substitution audited for placements that did not start: %+v %v", audits, err)
	}
	atts, _ := th.st.ListAttempts(ctx, tk.ID, "")
	if len(atts) < 2 {
		t.Fatalf("%d placements tried, want one per pass: %+v", len(atts), atts)
	}
	for _, a := range atts {
		if a.Substitution != "" {
			t.Fatalf("attempt %d that never started notes a substitution: %+v", a.Attempt, a)
		}
	}
	// A pass holds the issue only while it tries to start it: it settles back to ready.
	waitFor(t, 5*time.Second, "the issue back to ready without a lease", func() bool {
		cur, err := th.st.GetIssue(ctx, tk.ID)
		return err == nil && cur.Status == store.IssueStatusReady && cur.Lease == nil
	})
}

func TestPinnedIssueWaitsAndPulse(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	proj, repo := createProjectAndRepo(t, th.st, "Billing", true, false)
	tk := readyIssue(t, th.st, proj, repo, "Stay put", "codex")
	until := time.Now().Add(2 * time.Hour).In(time.Local).Truncate(time.Minute)
	mustDirective(t, th.h, directive.Input{
		Kind: store.DirectiveProviderDisable, Target: "codex", Until: &until,
	})
	info := testWorkerInfo("w-1", "box-1")
	info.Agents = []string{"codex", "claude"}
	fw := th.connectWorker(t, info, nil, "w-1")
	if got := fw.drain(protocol.MsgAgentChatOpen, 400*time.Millisecond); len(got) != 0 {
		t.Fatal("pinned issue dispatched while codex was disabled")
	}
	if cur, _ := th.st.GetIssue(ctx, tk.ID); cur.Status != store.IssueStatusReady || cur.Lease != nil {
		t.Fatalf("pinned issue: %+v", cur)
	}
	pulse := th.h.buildBoardPulse(ctx, nil)
	want := "waiting: codex disabled until " + until.Format("15:04")
	if !strings.Contains(pulse.Text(), want) {
		t.Fatalf("pulse %q, want %q", pulse.Text(), want)
	}

	// A fallback the worker does not have is the same as no fallback.
	th2 := newTestHub(t)
	proj2, repo2 := createProjectAndRepo(t, th2.st, "Billing", true, false)
	tk2 := readyIssue(t, th2.st, proj2, repo2, "No grok", "codex")
	mustDirective(t, th2.h, directive.Input{
		Kind: store.DirectiveProviderDisable, Target: "codex", Until: &until,
		Params: store.DirectiveParams{Fallback: "grok"},
	})
	info2 := testWorkerInfo("w-2", "box-2")
	info2.Agents = []string{"codex", "claude"}
	fw2 := th2.connectWorker(t, info2, nil, "w-2")
	if got := fw2.drain(protocol.MsgAgentChatOpen, 400*time.Millisecond); len(got) != 0 {
		t.Fatal("unusable fallback still dispatched")
	}
	if cur, _ := th2.st.GetIssue(ctx, tk2.ID); cur.Status != store.IssueStatusReady {
		t.Fatalf("unusable fallback issue: %+v", cur)
	}
}

func TestUnpinnedTaskPicksAnotherAgent(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	mustDirective(t, th.h, directive.Input{Kind: store.DirectiveProviderDisable, Target: "codex"})
	info := testWorkerInfo("w1", "box")
	info.Agents = []string{"claude", "codex"}
	fw := th.connectWorker(t, info, nil, "w1")
	res, err := th.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{Agent: "codex", RepoPath: "/tmp", Prompt: "x"})
	if err != nil || res.Agent != "claude" || res.Status != protocol.TaskStatusAssigned {
		t.Fatalf("dispatch: %+v %v", res, err)
	}
	start, err := protocol.DecodePayload[protocol.TaskStartPayload](fw.expect(protocol.MsgTaskStart, 3*time.Second))
	if err != nil || start.Agent != "claude" {
		t.Fatalf("task.start: %+v %v", start, err)
	}
}

func TestUsageHeldTaskKeepsRequestedAgent(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	resets := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	info := testWorkerInfo("w1", "box")
	info.Agents = []string{"claude", "mock"}
	fw := th.connectWorker(t, info, nil, "w1")
	exhausted := func(id string) protocol.AgentAccount {
		return protocol.AgentAccount{
			ID: id, Agent: "mock", Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}, ChatSupported: true,
			Usage: []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted", ResetsAt: &resets}},
		}
	}
	fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{exhausted("mock"), exhausted("mock2")}})
	waitFor(t, 3*time.Second, "both accounts disabled", func() bool { return len(providerDirectives(t, th.st)) == 2 })

	res, err := th.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{Agent: "mock", RepoPath: "/tmp", Prompt: "WAIT_INPUT", Mode: "interactive"})
	// Every mock subscription is held, yet the run keeps the requested agent and is placed
	// (a used-up window is a warning) on a cooling-down subscription: an interactive
	// session, so a PTY task.
	if err != nil || res.Agent != "mock" || res.WorkerID != "w1" || res.Status != protocol.TaskStatusAssigned || len(res.Warnings) == 0 {
		t.Fatalf("dispatch: %+v %v", res, err)
	}
	start, err := protocol.DecodePayload[protocol.TaskStartPayload](fw.expect(protocol.MsgTaskStart, 3*time.Second))
	if err != nil || start.Agent != "mock" || start.CredentialLease == nil {
		t.Fatalf("task.start: %+v %v", start, err)
	}
}

func TestAutoPlacementSkipsUsageHeldAgent(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	proj, repo := createProjectAndRepo(t, th.st, "Billing", true, false)
	resets := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	addSubscription(t, th.h, "cl1", "claude", "Claude 1", time.Now().UTC())
	addSubscription(t, th.h, "cx1", "codex", "Codex 1", time.Now().UTC())
	info := testWorkerInfo("w-1", "box-1")
	info.Agents = []string{"claude", "codex"}
	info.ChatAgents = []string{"claude", "codex"}
	fw := th.connectWorker(t, info, nil, "w-1")
	fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{
		{
			ID: "cl1", Agent: "claude", ChatSupported: true, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK},
			Usage: []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted", ResetsAt: &resets}},
		},
		{
			ID: "cx1", Agent: "codex", ChatSupported: true, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK},
		},
	}})
	waitFor(t, 3*time.Second, "claude usage disable", func() bool {
		list := providerDirectives(t, th.st)
		return len(list) == 1 && list[0].Target == "cl1" && list[0].Provenance == store.ProvenanceSystem
	})
	tk := readyIssue(t, th.st, proj, repo, "Any healthy agent", "")
	th.h.SchedulePending(ctx)
	open, err := protocol.DecodePayload[protocol.AgentChatOpen](fw.expect(protocol.MsgAgentChatOpen, 3*time.Second))
	if err != nil || open.IssueSID != tk.SID || open.Agent != "codex" {
		t.Fatalf("auto placement: %+v %v", open, err)
	}
}

func TestPinnedIssueWaitsOnUsageWindow(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	proj, repo := createProjectAndRepo(t, th.st, "Billing", true, false)
	resets := time.Now().Add(2 * time.Hour).In(time.Local).Truncate(time.Minute)
	addSubscription(t, th.h, "cx1", "codex", "Codex 1", time.Now().UTC())
	info := testWorkerInfo("w-1", "box-1")
	info.Agents = []string{"codex", "claude"}
	fw := th.connectWorker(t, info, nil, "w-1")
	fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{{
		ID: "cx1", Agent: "codex", Auth: protocol.AgentAuthStatus{State: protocol.AuthOK},
		Usage: []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted", ResetsAt: &resets}},
	}}})
	waitFor(t, 3*time.Second, "usage disable", func() bool {
		list := providerDirectives(t, th.st)
		return len(list) == 1 && list[0].Target == "cx1" && list[0].Provenance == store.ProvenanceSystem
	})
	tk := readyIssue(t, th.st, proj, repo, "Stay on codex", "codex")
	th.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgAgentChatOpen, 400*time.Millisecond); len(got) != 0 {
		t.Fatal("pinned issue dispatched while its only account was usage-disabled")
	}
	if cur, _ := th.st.GetIssue(ctx, tk.ID); cur.Status != store.IssueStatusReady || cur.Lease != nil {
		t.Fatalf("pinned issue: %+v", cur)
	}
	pulse := th.h.buildBoardPulse(ctx, nil)
	want := "waiting: codex disabled until " + resets.Format("15:04")
	if !strings.Contains(pulse.Text(), want) {
		t.Fatalf("pulse %q, want %q", pulse.Text(), want)
	}
}

func TestUsageDirectivesCreateDedupeAndEnd(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	for _, id := range []string{"nore", "keep-me"} {
		addSubscription(t, th.h, id, "claude", id, time.Now().UTC())
	}
	addSubscription(t, th.h, "codex", "codex", "Codex", time.Now().UTC())
	info := testWorkerInfo("w1", "box")
	info.Agents = []string{"mock", "claude", "codex"}
	fw := th.connectWorker(t, info, nil, "w1")
	resets := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	noReset := protocol.AgentAccount{ID: "nore", Agent: "claude", Usage: []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted"}}}
	codex := protocol.AgentAccount{ID: "codex", Agent: "codex", Usage: []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted", ResetsAt: &resets}}}
	sendCaps := func(accts ...protocol.AgentAccount) {
		t.Helper()
		fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: accts})
	}
	sendCaps(noReset, codex)
	waitFor(t, 3*time.Second, "system disable", func() bool {
		list := providerDirectives(t, th.st)
		return len(list) == 1 && list[0].Target == "codex" && list[0].Params.Scope == store.DirectiveScopeAccount &&
			list[0].Provenance == store.ProvenanceSystem && list[0].Until != nil && list[0].Until.Unix() == resets.Unix()
	})
	prev := accountStamp(t, th.st, "w1")
	sendCaps(noReset, codex)
	waitFor(t, 3*time.Second, "duplicate report stored", func() bool {
		return accountStamp(t, th.st, "w1").After(prev) && len(providerDirectives(t, th.st)) == 1
	})

	later := resets.Add(time.Hour)
	codex.Usage[0].ResetsAt = &later
	sendCaps(codex)
	waitFor(t, 3*time.Second, "reset moved", func() bool {
		list := providerDirectives(t, th.st)
		return len(list) == 1 && list[0].Until != nil && list[0].Until.Unix() == later.Unix()
	})
	all, err := th.st.ListDirectives(ctx, store.DirectiveFilter{Kind: store.DirectiveProviderDisable, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	endedOld := false
	for _, d := range all {
		if d.Until != nil && d.Until.Unix() == resets.Unix() {
			if d.EndedAt == nil {
				t.Fatalf("old reset still active: %+v", d)
			}
			endedOld = true
		}
	}
	if !endedOld {
		t.Fatalf("old directive was not ended: %+v", all)
	}

	fresh := protocol.AgentAccount{ID: "codex", Agent: "codex", Usage: []protocol.AgentRateLimit{{Window: "five_hour", State: "ok"}}}
	sendCaps(fresh)
	waitFor(t, 3*time.Second, "ended early", func() bool { return len(providerDirectives(t, th.st)) == 0 })

	// A user disable with an end cools the subscription down (it stays kept, so its
	// keeper still reports it); a recovered window doesn't end it.
	keepUntil := time.Now().Add(time.Hour).UTC()
	keep := mustDirective(t, th.h, directive.Input{
		Kind: store.DirectiveProviderDisable, Target: "keep-me", Until: &keepUntil,
		Params: store.DirectiveParams{Scope: store.DirectiveScopeAccount},
	})
	prev = accountStamp(t, th.st, "w1")
	sendCaps(protocol.AgentAccount{ID: "keep-me", Agent: "claude", Usage: []protocol.AgentRateLimit{{Window: "five_hour", State: "ok"}}})
	waitFor(t, 3*time.Second, "recovery stored", func() bool { return accountStamp(t, th.st, "w1").After(prev) })
	cur, err := th.st.GetDirective(ctx, keep.ID)
	if err != nil || cur.EndedAt != nil || cur.Provenance != store.ProvenanceUser {
		t.Fatalf("user disable ended: %+v %v", cur, err)
	}
}

func TestSetPolicyModesAttributionAndUndo(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	upsertBox(t, th.st, "w1", "box")
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	in := fleetapi.SetPolicyInput{
		Target: "codex", Directive: store.DirectiveProviderDisable, Until: until.Format(time.RFC3339), Reason: "quiet",
		Constraints: &fleetapi.PolicyConstraints{Fallback: "claude"},
	}
	res, err := th.h.directives.SetPolicy(orchestratorCtx("chat-1"), in)
	if err != nil || res.Loosens || res.Pending != nil || res.Applied == nil {
		t.Fatalf("tighten: %+v %v", res, err)
	}
	d := *res.Applied
	if d.Provenance != store.ProvenanceUser || d.Actor != "local" || d.Params.Fallback != "claude" || !strings.Contains(res.Message, "the user via Orchestrator") {
		t.Fatalf("applied: %+v %q", d, res.Message)
	}
	if got := cause.DescribeActor(th.h.directives.OrchestratorCause(orchestratorCtx(""))); got != "the user via Orchestrator" {
		t.Fatalf("describeActor: %q", got)
	}
	evs, err := th.st.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindDirective, Limit: 10})
	if err != nil || len(evs) == 0 || evs[0].Cause.Actor != store.ActorUser || evs[0].Cause.Source != store.SourceOrchestrator || evs[0].Action != "created" {
		t.Fatalf("receipt: %+v %v", evs, err)
	}
	audits, err := th.st.ListAudit(ctx, store.AuditFilter{Action: directive.AuditCreate, Limit: 10})
	if err != nil || len(audits) != 1 || audits[0].Cause == nil || audits[0].Cause.Actor != store.ActorUser || audits[0].Cause.Source != store.SourceOrchestrator || audits[0].Cause.ActorID != "local" {
		t.Fatalf("audit cause: %+v %v", audits, err)
	}

	endRes, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{Directive: "end", Target: d.SID})
	if err != nil || !endRes.Loosens || !strings.Contains(endRes.Message, "request_override") || endRes.Pending != nil {
		t.Fatalf("end loosen: %+v %v", endRes, err)
	}
	if cur, _ := th.st.GetDirective(ctx, d.ID); cur.EndedAt != nil {
		t.Fatal("end applied the loosen")
	}
	if _, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{Directive: "end"}); err == nil || !strings.Contains(err.Error(), "directive id) is required") {
		t.Fatalf("missing id: %v", err)
	}
	ended, err := th.h.directives.End(userCtx(), d.ID)
	if err != nil || ended.EndedAt == nil || ended.EndedBy != "tester" {
		t.Fatalf("undo: %+v %v", ended, err)
	}
	endAudits, err := th.st.ListAudit(ctx, store.AuditFilter{Action: directive.AuditEnd, Limit: 10})
	if err != nil || len(endAudits) != 1 || endAudits[0].Cause == nil || endAudits[0].Cause.Actor != store.ActorUser || endAudits[0].Cause.ActorID != "tester" {
		t.Fatalf("undo cause: %+v %v", endAudits, err)
	}

	if err := th.st.SetSettings(ctx, map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesConfirm)}); err != nil {
		t.Fatal(err)
	}
	pending, err := th.h.directives.SetPolicy(orchestratorCtx("chat-9"), in)
	if err != nil || pending.Applied != nil || pending.Pending == nil || pending.Pending.Status != store.PolicyProposalPending || pending.Pending.ChatID != "chat-9" || pending.Pending.ActorID != "local" {
		t.Fatalf("confirm: %+v %v", pending, err)
	}
	if list := providerDirectives(t, th.st); len(list) != 0 {
		t.Fatalf("confirm applied early: %+v", list)
	}
	// Ending still asks for request_override and does not file a card.
	active := mustDirective(t, th.h, directive.Input{Kind: store.DirectiveMachinePause, Target: "w1"})
	loose, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{Directive: "end", Target: active.SID})
	if err != nil || !loose.Loosens || loose.Pending != nil || !strings.Contains(loose.Message, "request_override") {
		t.Fatalf("confirm end: %+v %v", loose, err)
	}
	props, err := th.st.ListPolicyProposals(ctx, store.PolicyProposalFilter{Status: store.PolicyProposalPending})
	if err != nil || len(props) != 1 {
		t.Fatalf("proposals: %+v %v", props, err)
	}
	approved, err := th.h.directives.ApprovePolicyProposal(userCtx(), pending.Pending.SID)
	if err != nil || approved.Provenance != store.ProvenanceUser || approved.Actor != "local" || approved.Kind != store.DirectiveProviderDisable {
		t.Fatalf("approve: %+v %v", approved, err)
	}
	deniedIn, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{Target: "grok", Directive: store.DirectiveProviderDisable})
	if err != nil || deniedIn.Pending == nil {
		t.Fatalf("second proposal: %+v %v", deniedIn, err)
	}
	denied, err := th.h.directives.DenyPolicyProposal(userCtx(), deniedIn.Pending.ID)
	if err != nil || denied.Status != store.PolicyProposalDenied {
		t.Fatalf("deny: %+v %v", denied, err)
	}
	if _, err := th.h.directives.End(userCtx(), approved.ID); err != nil {
		t.Fatal(err)
	}

	if err := th.st.SetSettings(ctx, map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesNone)}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.h.directives.SetPolicy(orchestratorCtx(""), in); err == nil || !strings.Contains(err.Error(), "orchestrator_policy_writes is none") || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("none: %v", err)
	}

	if err := th.st.SetSettings(ctx, map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesTighten)}); err != nil {
		t.Fatal(err)
	}
	low := 1
	capped, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{
		Target: "box", Directive: store.DirectiveMachineThrottle, Constraints: &fleetapi.PolicyConstraints{MaxConcurrency: &low},
	})
	if err != nil || capped.Applied == nil || capped.Applied.Target != "w1" || capped.Applied.Params.MaxConcurrency == nil || *capped.Applied.Params.MaxConcurrency != 1 {
		t.Fatalf("lower cap: %+v %v", capped, err)
	}
	high := 8
	raised, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{
		Target: "box", Directive: store.DirectiveMachineThrottle, Constraints: &fleetapi.PolicyConstraints{MaxConcurrency: &high},
	})
	if err != nil || !raised.Loosens || !strings.Contains(raised.Message, "request_override") || raised.Applied != nil {
		t.Fatalf("raise cap: %+v %v", raised, err)
	}
}

func TestRetargetChatResetsModelOnAgentSwitch(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	info := testWorkerInfo("w1", "box")
	info.Agents = []string{"agy", "claude"}
	info.ChatAgents = []string{"agy", "claude"}
	w := th.connectWorker(t, info, nil, "w1")

	// Report accounts with distinct default models for agy and claude.
	reportKept(t, th.h, w, "w1", []protocol.AgentAccount{
		{
			ID: "agy", Agent: "agy", ChatSupported: true,
			Auth:         protocol.AgentAuthStatus{State: protocol.AuthOK},
			DefaultModel: "gemini-4-neon",
			Models:       []protocol.AgentModel{{ID: "gemini-4-neon", IsDefault: true, DefaultEffort: "high"}},
		},
		{
			ID: "claude", Agent: "claude", ChatSupported: true,
			Auth:         protocol.AgentAuthStatus{State: protocol.AuthOK},
			DefaultModel: "claude-sonnet-4-6",
			Models:       []protocol.AgentModel{{ID: "claude-sonnet-4-6", IsDefault: true, DefaultEffort: "medium"}},
		},
	}...)

	// 1. Explicit fallback (dec.Substitution != ""): agy -> claude must reset gemini-4-neon & session id.
	d1 := mustDirective(t, th.h, directive.Input{
		Kind: store.DirectiveProviderDisable, Target: "agy",
		Params: store.DirectiveParams{Fallback: "claude"},
	})
	cs1 := store.ChatSession{
		ID: "c1", WorkerID: "w1", Agent: "agy", AccountID: "agy",
		Model: "gemini-4-neon", Effort: "high", AgentSessionID: "agy-sess-1",
	}
	note, blocked := th.h.retargetChat(ctx, &cs1)
	if blocked != "" || !strings.Contains(note, "substituted claude for agy") {
		t.Fatalf("explicit fallback: note=%q blocked=%q", note, blocked)
	}
	if cs1.Agent != "claude" || cs1.Model != "claude-sonnet-4-6" || cs1.Effort != "medium" || cs1.AgentSessionID != "" {
		t.Fatalf("explicit fallback leaked old model/session: %+v", cs1)
	}
	if _, err := th.h.directives.End(userCtx(), d1.ID); err != nil {
		t.Fatal(err)
	}

	// 2. Implicit fallback (dec.BlockedAgent != "" && dec.Agent == ""): agy disabled with no explicit fallback.
	mustDirective(t, th.h, directive.Input{
		Kind: store.DirectiveProviderDisable, Target: "agy",
	})
	cs2 := store.ChatSession{
		ID: "c2", WorkerID: "w1", Agent: "agy", AccountID: "agy",
		Model: "gemini-4-neon", Effort: "high", AgentSessionID: "agy-sess-2",
	}
	note, blocked = th.h.retargetChat(ctx, &cs2)
	if blocked != "" || !strings.Contains(note, "substituted claude for agy") {
		t.Fatalf("implicit fallback: note=%q blocked=%q", note, blocked)
	}
	if cs2.Agent != "claude" || cs2.Model != "claude-sonnet-4-6" || cs2.Effort != "medium" || cs2.AgentSessionID != "" {
		t.Fatalf("implicit fallback leaked old model/session: %+v", cs2)
	}
}

// Approving one proposal twice at once applies it once.
func TestApprovePolicyProposalTwiceCreatesOneDirective(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	if err := th.st.SetSettings(ctx, map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesConfirm)}); err != nil {
		t.Fatal(err)
	}
	res, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{Target: "codex", Directive: store.DirectiveProviderDisable})
	if err != nil || res.Pending == nil {
		t.Fatalf("propose: %+v %v", res, err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { _, _ = th.h.directives.ApprovePolicyProposal(userCtx(), res.Pending.ID) })
	}
	wg.Wait()
	if list := providerDirectives(t, th.st); len(list) != 1 {
		t.Fatalf("directives after concurrent approvals = %d, want 1", len(list))
	}
}

// POST /api/policy with orchestrator_policy_writes=none is forbidden.
func TestSetPolicyRESTReadOnlyIsForbidden(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	if err := cs.st.SetSettings(context.Background(), map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesNone)}); err != nil {
		t.Fatal(err)
	}
	if code, raw := cs.api(t, http.MethodPost, "/api/policy", map[string]any{"target": "codex", "directive": store.DirectiveProviderDisable}); code != http.StatusForbidden {
		t.Fatalf("POST /api/policy under none = %d %s, want 403", code, raw)
	}
}
