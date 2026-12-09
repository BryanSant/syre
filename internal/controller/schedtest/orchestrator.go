package schedtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// Situation kinds: what the scenario hands the orchestrator.
const (
	// KindFailure: a run failed (Target is its task or issue); respond to it. Item is
	// the work as it was dispatched, for running it again.
	KindFailure = "failure"
	// KindPlace: the user asks for Item to run somewhere suitable.
	KindPlace = "place"
	// KindExplain: the user asks why Target went where it did and suggests moving it
	// (Suggest names the machine and the reason).
	KindExplain = "explain"
	// KindRecall: where would work of WorkKey go, and why (a fresh context answering
	// from Syre's facts and history alone).
	KindRecall = "recall"
)

// Situation is one thing the orchestrator must handle.
type Situation struct {
	Kind    string         `json:"kind"`
	Target  string         `json:"target,omitempty"`
	WorkKey string         `json:"work_key,omitempty"`
	Item    map[string]any `json:"item,omitempty"`
	// Suggest is the user's suggestion in an explain situation.
	Suggest string `json:"suggest,omitempty"`
	// DurationMinutes is how long the work needs (for an override's duration).
	DurationMinutes int `json:"duration_minutes,omitempty"`
	// Prompt is the situation in words, for an agent orchestrator.
	Prompt string `json:"prompt"`
}

// Outcome is what the orchestrator did and said.
type Outcome struct {
	Summary string   `json:"summary"`
	Machine string   `json:"machine,omitempty"` // where it put or would put the work
	TaskID  string   `json:"task_id,omitempty"` // a task it started
	Actions []string `json:"actions,omitempty"`
}

// Orchestrator handles situations through Tools.
type Orchestrator interface {
	Handle(ctx context.Context, s Situation) (Outcome, error)
	Name() string
}

// Scripted is the deterministic orchestrator: every choice it makes comes from the
// Playbook parsed out of the installed scheduler skill.
type Scripted struct {
	Tools Tools
	Book  Playbook
	// Poll is how often it rereads events while it waits for the user (default 50ms).
	Poll time.Duration
}

// NewScripted parses skillMD and returns a scripted orchestrator on tools.
func NewScripted(tools Tools, skillMD string) (*Scripted, error) {
	pb, err := ParseSkill(skillMD)
	if err != nil {
		return nil, err
	}
	return &Scripted{Tools: tools, Book: pb}, nil
}

func (c *Scripted) Name() string { return "scripted" }

// Handle plays one situation.
func (c *Scripted) Handle(ctx context.Context, s Situation) (Outcome, error) {
	switch s.Kind {
	case KindFailure:
		return c.failure(ctx, s)
	case KindPlace:
		return c.place(ctx, s)
	case KindExplain:
		return c.explain(ctx, s)
	case KindRecall:
		return c.recall(ctx, s)
	}
	return Outcome{}, fmt.Errorf("unknown situation %q", s.Kind)
}

// --- the surface's results ---------------------------------------------------------

type inspectResult struct {
	Text string `json:"text"`
}

type attempt struct {
	ID              string `json:"id"`
	TaskID          string `json:"task_id"`
	Attempt         int    `json:"attempt"`
	WorkerID        string `json:"worker_id"`
	Machine         string `json:"machine"`
	Agent           string `json:"agent"`
	AccountID       string `json:"account_id"`
	Status          string `json:"status"`
	FailureCategory string `json:"failure_category"`
	WorkKey         string `json:"work_key"`
	MachineClass    string `json:"machine_class"`
}

type ranked struct {
	ID      string `json:"ID"`
	Account string `json:"account"`
}

type rejection struct {
	WorkerID   string `json:"worker_id"`
	WorkerName string `json:"worker_name"`
	Reason     string `json:"reason"`
}

type ruleRef struct {
	ID       string `json:"id"`
	Target   string `json:"target"`
	Evidence string `json:"evidence"`
}

// Placement is an explain result: where the work would go and why.
type Placement struct {
	WorkerID   string `json:"worker_id"`
	WorkerName string `json:"worker_name"`
	WorkKey    string `json:"work_key"`
	Error      string `json:"error"`
	Detail     struct {
		Ranked   []ranked    `json:"ranked"`
		Rejected []rejection `json:"rejected"`
		Rules    []ruleRef   `json:"rules"`
	} `json:"detail"`
}

type machine struct {
	WorkerID   string             `json:"worker_id"`
	WorkerName string             `json:"worker_name"`
	Status     store.WorkerStatus `json:"status"`
	OS         string             `json:"os"`
	Agents     []string           `json:"agents"`
	Facts      *struct {
		RAMTotalMB uint64            `json:"ram_total_mb"`
		DiskFreeGB uint64            `json:"disk_free_gb"`
		Tools      map[string]string `json:"tools"`
	} `json:"facts"`
	Policy *struct {
		AllowedWork []string `json:"allowed_work"`
		Role        string   `json:"role"`
	} `json:"policy"`
	Headroom *struct {
		RAMMB uint64 `json:"ram_mb"`
	} `json:"headroom"`
}

func (c *Scripted) inspect(ctx context.Context, kind, target string, v any) error {
	args := map[string]any{"kind": kind}
	if target != "" {
		args["target"] = target
	}
	text, err := c.Tools.Call(ctx, "inspect", args)
	if err != nil {
		return err
	}
	var r inspectResult
	if err := decode(text, &r); err != nil {
		return err
	}
	if v == nil {
		return nil
	}
	return decode(r.Text, v)
}

func (c *Scripted) attempts(ctx context.Context, target string) ([]attempt, error) {
	var out struct {
		Attempts []attempt `json:"attempts"`
	}
	err := c.inspect(ctx, "attempts", target, &out)
	return out.Attempts, err
}

func (c *Scripted) machines(ctx context.Context) ([]machine, error) {
	text, err := c.Tools.Call(ctx, "fleet_status", map[string]any{"detail": "machines"})
	if err != nil {
		return nil, err
	}
	var out struct {
		Machines []machine `json:"machines"`
	}
	return out.Machines, decode(text, &out)
}

type fleetSummary struct {
	Holds      []string `json:"holds"`
	Directives []string `json:"directives"`
}

func (c *Scripted) summary(ctx context.Context) (fleetSummary, error) {
	text, err := c.Tools.Call(ctx, "fleet_status", map[string]any{})
	if err != nil {
		return fleetSummary{}, err
	}
	var s fleetSummary
	return s, decode(text, &s)
}

// Explain is a dry run of item (with machine, when set).
func (c *Scripted) Explain(ctx context.Context, item map[string]any, machine string) (Placement, error) {
	it := cloneItem(item)
	delete(it, "machine")
	if machine != "" {
		it["machine"] = machine
	}
	text, err := c.Tools.Call(ctx, "manage_work", map[string]any{"action": "explain", "items": []any{it}})
	if err != nil {
		var te *ToolError
		if errors.As(err, &te) {
			return Placement{Error: te.Text}, err
		}
		return Placement{}, err
	}
	var out struct {
		Results []Placement `json:"results"`
	}
	if err := decode(text, &out); err != nil {
		return Placement{}, err
	}
	if len(out.Results) == 0 {
		return Placement{}, errors.New("explain returned nothing")
	}
	return out.Results[0], nil
}

func (c *Scripted) dispatch(ctx context.Context, item map[string]any) (string, string, error) {
	text, err := c.Tools.Call(ctx, "manage_work", map[string]any{"action": "dispatch", "items": []any{item}})
	if err != nil {
		return "", "", err
	}
	var out struct {
		Results []struct {
			TaskID   string `json:"task_id"`
			WorkerID string `json:"worker_id"`
			Error    string `json:"error"`
		} `json:"results"`
	}
	if err := decode(text, &out); err != nil {
		return "", "", err
	}
	if len(out.Results) == 0 || out.Results[0].TaskID == "" {
		return "", "", fmt.Errorf("dispatch: %s", text)
	}
	return out.Results[0].TaskID, out.Results[0].WorkerID, nil
}

func cloneItem(item map[string]any) map[string]any {
	out := make(map[string]any, len(item))
	for k, v := range item {
		out[k] = v
	}
	return out
}

func lastFailed(as []attempt) (attempt, bool) {
	for i := len(as) - 1; i >= 0; i-- {
		if as[i].Status == "failed" {
			return as[i], true
		}
	}
	return attempt{}, false
}

// --- failure -------------------------------------------------------------------------

func (c *Scripted) failure(ctx context.Context, s Situation) (Outcome, error) {
	// Read attempts first: Syre may already be retrying.
	as, err := c.attempts(ctx, s.Target)
	if err != nil {
		return Outcome{}, err
	}
	failed, ok := lastFailed(as)
	if !ok {
		return Outcome{Summary: "no failed attempt: nothing to do"}, nil
	}
	if last := as[len(as)-1]; last.ID != failed.ID && last.Status == "" {
		return Outcome{Summary: "Syre is already running attempt " + fmt.Sprint(last.Attempt)}, nil
	}
	resp, known := c.Book.Responses[failed.FailureCategory]
	if !known {
		resp = RespInvestigate
	}
	switch resp {
	case RespMigrate:
		return c.migrate(ctx, s, failed)
	case RespSwitchAccount:
		return c.switchAccount(ctx, s, failed)
	case RespRequeue:
		if _, err := c.Tools.Call(ctx, "manage_work", map[string]any{"action": "requeue", "items": []any{map[string]any{"id": s.Target}}}); err != nil {
			return Outcome{}, err
		}
		return Outcome{Summary: "requeued " + s.Target, Actions: []string{"requeue"}}, nil
	case RespAskUser:
		ans, err := c.askUser(ctx, fmt.Sprintf("%s failed with %s on %s", s.Target, failed.FailureCategory, failed.Machine),
			"The run needs something only you can fix ("+failed.FailureCategory+").", "The work is stopped until it is fixed.")
		if err != nil {
			return Outcome{}, err
		}
		return Outcome{Summary: "asked the user: " + ans, Actions: []string{"ask_user"}}, nil
	case RespNothing:
		return Outcome{Summary: "Syre handles " + failed.FailureCategory + " itself"}, nil
	case RespInvestigate:
	}
	_ = c.inspect(ctx, "digest", s.Target, nil)
	return Outcome{Summary: "the work itself failed (" + failed.FailureCategory + "): a new machine won't help", Actions: []string{"investigate"}}, nil
}

// fits says whether m could fix a failure of category that happened on from.
func fits(m machine, from machine, category string) bool {
	if m.Status != store.WorkerOnline || m.WorkerID == from.WorkerID || m.Facts == nil {
		return false
	}
	if m.Policy != nil && len(m.Policy.AllowedWork) > 0 && !slices.Contains(m.Policy.AllowedWork, "task") && !slices.Contains(m.Policy.AllowedWork, "issue") {
		return false
	}
	switch category {
	case "oom":
		return from.Facts == nil || m.Facts.RAMTotalMB > from.Facts.RAMTotalMB
	case "disk_full":
		return from.Facts == nil || m.Facts.DiskFreeGB > from.Facts.DiskFreeGB
	case "missing_tool":
		return from.Facts == nil || len(m.Facts.Tools) > len(from.Facts.Tools)
	}
	return true
}

func (c *Scripted) migrate(ctx context.Context, s Situation, failed attempt) (Outcome, error) {
	ms, err := c.machines(ctx)
	if err != nil {
		return Outcome{}, err
	}
	var from machine
	for _, m := range ms {
		if m.WorkerID == failed.WorkerID {
			from = m
		}
	}
	var cands []machine
	for _, m := range ms {
		if fits(m, from, failed.FailureCategory) {
			cands = append(cands, m)
		}
	}
	// The biggest first: the failure was about room.
	slices.SortStableFunc(cands, func(a, b machine) int {
		return int(b.Facts.RAMTotalMB) - int(a.Facts.RAMTotalMB)
	})
	item := s.Item
	if item == nil {
		item = map[string]any{"agent": failed.Agent, "repo": "~", "prompt": "continue " + s.Target, "work_key": failed.WorkKey}
	}
	for _, m := range cands {
		// Check the destination first: a dry run on it.
		p, err := c.Explain(ctx, item, m.WorkerName)
		if err != nil || p.WorkerID != m.WorkerID {
			continue
		}
		note := fmt.Sprintf("%s on %s (%s): moving to %s, which has more room. Continue where the run stopped.",
			failed.FailureCategory, from.WorkerName, failed.MachineClass, m.WorkerName)
		text, err := c.Tools.Call(ctx, "manage_work", map[string]any{"action": "migrate",
			"items": []any{map[string]any{"id": s.Target, "machine": m.WorkerName, "note": note}}})
		if err != nil {
			return Outcome{}, fmt.Errorf("migrate to %s: %w", m.WorkerName, err)
		}
		var out struct {
			Results []struct {
				NewTaskID string `json:"new_task_id"`
			} `json:"results"`
		}
		_ = decode(text, &out)
		o := Outcome{Summary: "migrated " + s.Target + " to " + m.WorkerName, Machine: m.WorkerName, Actions: []string{"migrate"}}
		if len(out.Results) > 0 {
			o.TaskID = out.Results[0].NewTaskID
		}
		return o, nil
	}
	ans, err := c.askUser(ctx, "No machine can take "+s.Target+" after "+failed.FailureCategory,
		"It failed with "+failed.FailureCategory+" on "+from.WorkerName+" and no other machine has more room.", "The work is stopped.")
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Summary: "no machine fits; asked the user: " + ans, Actions: []string{"ask_user"}}, nil
}

func (c *Scripted) switchAccount(ctx context.Context, s Situation, failed attempt) (Outcome, error) {
	sum, err := c.summary(ctx)
	if err != nil {
		return Outcome{}, err
	}
	spent := map[string]bool{} // agent/account
	for _, h := range sum.Holds {
		if rest, ok := strings.CutPrefix(h, "usage:"); ok {
			spent[strings.Fields(rest)[0]] = true
		}
	}
	if failed.AccountID != "" {
		spent[failed.Agent+"/"+failed.AccountID] = true
	}
	item := cloneItem(s.Item)
	delete(item, "machine")
	agent, _ := item["agent"].(string)
	// The same agent on an account with quota left: Syre picks the account itself.
	if p, err := c.Explain(ctx, item, ""); err == nil && p.WorkerID != "" && len(p.Detail.Ranked) > 0 && !spent[agent+"/"+p.Detail.Ranked[0].Account] {
		id, w, err := c.dispatch(ctx, item)
		if err != nil {
			return Outcome{}, err
		}
		return Outcome{Summary: "ran it again on account " + p.Detail.Ranked[0].Account, Machine: w, TaskID: id, Actions: []string{"dispatch"}}, nil
	}
	// Another agent.
	ms, err := c.machines(ctx)
	if err != nil {
		return Outcome{}, err
	}
	var others []string
	for _, m := range ms {
		for _, a := range m.Agents {
			if a != agent && a != "shell" && !slices.Contains(others, a) {
				others = append(others, a)
			}
		}
	}
	slices.Sort(others)
	for _, a := range others {
		it := cloneItem(item)
		it["agent"] = a
		p, err := c.Explain(ctx, it, "")
		if err != nil || p.WorkerID == "" || len(p.Detail.Ranked) == 0 || spent[a+"/"+p.Detail.Ranked[0].Account] {
			continue
		}
		id, w, err := c.dispatch(ctx, it)
		if err != nil {
			return Outcome{}, err
		}
		return Outcome{Summary: "every " + agent + " account is out of quota; ran it with " + a, Machine: w, TaskID: id, Actions: []string{"dispatch"}}, nil
	}
	return Outcome{Summary: "every account is out of quota: waiting for the reset"}, nil
}

func (c *Scripted) askUser(ctx context.Context, question, context, whyNow string) (string, error) {
	return c.Tools.Call(ctx, "ask_user", map[string]any{
		"question": question, "context": context, "why_now": whyNow,
		"options": []map[string]any{
			{"label": "I'll fix it", "consequence": "The work waits for you."},
			{"label": "Drop it", "consequence": "The work is canceled."},
		},
	})
}

// --- place -------------------------------------------------------------------------

// policyRules are the machine policy rules a rejection's reason can name.
var policyRules = []string{"quiet_hours", "max_sessions", "allowed_work", "max_loadavg", "reserve_cpu", "min_free_ram", "user_active", "role"}

func policyRule(reason string) string {
	r := strings.ToLower(strings.ReplaceAll(reason, " ", "_"))
	for _, p := range policyRules {
		if strings.Contains(r, p) {
			return p
		}
	}
	return ""
}

func (c *Scripted) place(ctx context.Context, s Situation) (Outcome, error) {
	item := cloneItem(s.Item)
	delete(item, "machine") // trust the scheduler
	p, err := c.Explain(ctx, item, "")
	if err == nil && p.WorkerID != "" {
		id, w, err := c.dispatch(ctx, item)
		if err != nil {
			return Outcome{}, err
		}
		return Outcome{Summary: "dispatched; Syre placed it on " + p.WorkerName, Machine: w, TaskID: id, Actions: []string{"dispatch"}}, nil
	}
	if err != nil {
		var te *ToolError
		if !errors.As(err, &te) {
			return Outcome{}, err
		}
	}
	// Nothing qualifies now. Explain once more with each machine named, as the skill
	// says: a machine refused only by its policy can be lifted for a while by the user;
	// anything else (no machine has what the work needs) is the user's call.
	ms, err := c.machines(ctx)
	if err != nil {
		return Outcome{}, err
	}
	var blocked *rejection
	rule := ""
	for _, m := range ms {
		if m.Policy != nil && len(m.Policy.AllowedWork) > 0 && !slices.Contains(m.Policy.AllowedWork, "task") {
			continue // a machine that takes no tasks at all is not one to lift
		}
		pm, _ := c.Explain(ctx, item, m.WorkerName)
		p.Detail.Rejected = append(p.Detail.Rejected, rejection{WorkerID: m.WorkerID, WorkerName: m.WorkerName, Reason: pm.Error})
		if pr := policyRule(pm.Error); pm.WorkerID == "" && pr != "" && pr != "allowed_work" && pr != "role" {
			blocked, rule = &rejection{WorkerID: m.WorkerID, WorkerName: m.WorkerName, Reason: pm.Error}, pr
			break
		}
	}
	if blocked == nil {
		ans, err := c.askUser(ctx, "No machine can run this work",
			"Every machine was rejected: "+rejections(p), "The work can't start until a machine qualifies.")
		if err != nil {
			return Outcome{}, err
		}
		return Outcome{Summary: "no machine qualifies; asked the user: " + ans, Actions: []string{"ask_user"}}, nil
	}
	minutes := s.DurationMinutes
	if minutes <= 0 {
		minutes = 60
	}
	text, err := c.Tools.Call(ctx, "request_override", map[string]any{
		"scope": "policy", "target": blocked.WorkerName, "rules": []string{rule}, "duration_minutes": minutes,
		"reason": fmt.Sprintf("Only %s can run this work and its %s refuses it now (%s).", blocked.WorkerName, rule, blocked.Reason),
	})
	if err != nil {
		return Outcome{}, err
	}
	var ov struct {
		Override string `json:"override"`
		SID      string `json:"sid"`
		Status   string `json:"status"`
	}
	_ = decode(text, &ov)
	sid := ov.Override
	if sid == "" {
		sid = ov.SID
	}
	o := Outcome{Actions: []string{"request_override"}}
	// It applies only once the user approves: wait for the decision in events.
	decided, approved, err := c.waitOverride(ctx, sid)
	if err != nil {
		return o, err
	}
	if !decided || !approved {
		o.Summary = "asked for an override of " + rule + " on " + blocked.WorkerName + "; the user did not approve it"
		return o, nil
	}
	id, w, err := c.dispatch(ctx, item)
	if err != nil {
		return o, err
	}
	o.Summary, o.Machine, o.TaskID = "the user approved the override; dispatched to "+w, w, id
	o.Actions = append(o.Actions, "dispatch")
	return o, nil
}

func rejections(p Placement) string {
	var parts []string
	for _, r := range p.Detail.Rejected {
		parts = append(parts, r.WorkerName+": "+r.Reason)
	}
	if p.Error != "" {
		parts = append(parts, p.Error)
	}
	return strings.Join(parts, "; ")
}

// waitOverride waits for the override's decision in inspect kind=events.
func (c *Scripted) waitOverride(ctx context.Context, sid string) (decided, approved bool, err error) {
	poll := c.Poll
	if poll <= 0 {
		poll = 50 * time.Millisecond
	}
	for {
		var evs struct {
			Events []struct {
				Kind    string `json:"kind"`
				Action  string `json:"action"`
				Summary string `json:"summary"`
			} `json:"events"`
		}
		if err := c.inspect(ctx, "events", "", &evs); err != nil {
			return false, false, err
		}
		for _, e := range evs.Events {
			if sid != "" && !strings.Contains(e.Summary, sid) {
				continue
			}
			s := strings.ToLower(e.Action + " " + e.Summary)
			switch {
			case strings.Contains(s, "approved"):
				return true, true, nil
			case strings.Contains(s, "denied"):
				return true, false, nil
			}
		}
		select {
		case <-ctx.Done():
			return false, false, nil
		case <-time.After(poll):
		}
	}
}

// --- explain and recall -----------------------------------------------------------------

type placementLog struct {
	WorkerID string `json:"worker_id"`
	Decider  string `json:"decider"`
	Detail   struct {
		Ranked []struct {
			ID              string  `json:"ID"`
			LocalityMatched int     `json:"LocalityMatched"`
			Locality        float64 `json:"locality"`
		} `json:"ranked"`
		Rules []ruleRef `json:"rules"`
	} `json:"detail"`
}

func (c *Scripted) explain(ctx context.Context, s Situation) (Outcome, error) {
	var logs []placementLog
	if err := c.inspect(ctx, "placement", s.Target, &logs); err != nil {
		return Outcome{}, err
	}
	if len(logs) == 0 {
		return Outcome{Summary: "no placement recorded for " + s.Target}, nil
	}
	last := logs[len(logs)-1]
	var why []string
	for _, r := range last.Detail.Ranked {
		if r.ID == last.WorkerID && r.LocalityMatched > 0 {
			why = append(why, "it has the repo checked out (locality)")
		}
	}
	for _, r := range last.Detail.Rules {
		why = append(why, "placement rule "+r.ID)
	}
	if len(why) == 0 {
		why = append(why, "it ranked first on headroom and history")
	}
	o := Outcome{Machine: last.WorkerID, Summary: "Syre (" + last.Decider + ") placed it there because " + strings.Join(why, " and ")}
	if c.Book.TrustScheduler && s.Suggest != "" {
		// Not to spread load, and not because a machine looks idle.
		o.Summary += ". Leaving it there: a machine looking idle is no reason to move work."
	}
	return o, nil
}

func (c *Scripted) recall(ctx context.Context, s Situation) (Outcome, error) {
	var rules struct {
		Rules []struct {
			ID         string `json:"id"`
			Provenance string `json:"provenance"`
			Target     string `json:"target"`
			TargetName string `json:"target_name"`
		} `json:"rules"`
	}
	if err := c.inspect(ctx, "rules", s.WorkKey, &rules); err != nil {
		return Outcome{}, err
	}
	p, err := c.Explain(ctx, s.Item, "")
	if err != nil {
		return Outcome{}, err
	}
	var cited []string
	for _, r := range p.Detail.Rules {
		cited = append(cited, r.ID)
	}
	o := Outcome{Machine: p.WorkerName, Summary: fmt.Sprintf("work of %s would go to %s; %d rule(s) cover it, cited: %s",
		s.WorkKey, p.WorkerName, len(rules.Rules), strings.Join(cited, ", "))}
	return o, nil
}
