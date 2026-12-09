package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Holds (PRD §5.8a): an intervention no agent asked for places a hold on its scope (a
// session, a machine, or a resource such as a service or port on a machine). While a
// hold is active nothing automatic happens there: the scheduler doesn't place work,
// requeue/orphan logic doesn't restart it, fan-out skips it, and the orchestrator's
// dispatch/steer tools refuse with an error that tells the agent to ask the user. The
// user releases a hold in the UI (or tells an agent to call release_hold). Holds never
// suspend anything by themselves.

// ResourceRestarts is the resource kind of a machine-scope hold that only blocks
// automatic restarts of tasks there (a terminal intervention whose target could not be
// derived from the command).
const ResourceRestarts = "restarts"

// AuditHoldRelease is the audit action for releasing a hold.
const AuditHoldRelease = "hold.release"

// holdCheck describes an automatic action to vet against active holds.
type holdCheck struct {
	workerID string
	taskID   string
	chatID   string
	issueID  string
	// text is the action's free text (a prompt, steer input): resource holds on the
	// machine block it when it names the resource.
	text string
	// restart marks an automatic restart (requeue after a lost worker): every hold on
	// the machine blocks it.
	restart bool
	// sessionOnly checks only session-scope holds (e.g. an orchestrator cancel).
	sessionOnly bool
}

// holdBlocking returns the first active hold that refuses the action described by c.
// A hold lifted by an approved override (overrides.go) does not refuse it, and the
// override is counted as used: callers proceed with the action when nothing blocks.
func (h *Hub) holdBlocking(ctx context.Context, c holdCheck) (store.Hold, bool) {
	hd, held, ov := h.holdVerdict(ctx, c)
	if !held && ov != nil {
		h.useOverride(ctx, *ov)
	}
	return hd, held
}

// holdVerdict is holdBlocking without counting the override: it also returns the
// override that lifted a covering hold, for callers that only later know whether the
// action happens there (placement across several machines).
func (h *Hub) holdVerdict(ctx context.Context, c holdCheck) (store.Hold, bool, *store.Override) {
	return h.holdVerdictIn(ctx, h.activeHolds(ctx), c)
}

// activeHolds is every active hold (none when the store cannot list them).
func (h *Hub) activeHolds(ctx context.Context) []store.Hold {
	holds, err := h.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true})
	if err != nil {
		return nil
	}
	return holds
}

// holdVerdictIn is holdVerdict over holds already listed, for callers that ask about
// many actions at once (a placement pass, the queue preview).
func (h *Hub) holdVerdictIn(ctx context.Context, holds []store.Hold, c holdCheck) (store.Hold, bool, *store.Override) {
	var (
		ovs    []store.Override
		loaded bool
		lifted *store.Override
	)
	for _, hd := range holds {
		if !holdCovers(hd, c) {
			continue
		}
		if !loaded {
			ovs, loaded = h.activeOverrides(ctx, time.Now().UTC()), true
		}
		var by *store.Override
		for i := range ovs {
			if overrideLifts(ovs[i], hd) {
				by = &ovs[i]
				break
			}
		}
		if by == nil {
			return hd, true, nil
		}
		if lifted == nil {
			lifted = by
		}
	}
	return store.Hold{}, false, lifted
}

// holdCovers reports whether hold hd refuses the action c.
func holdCovers(hd store.Hold, c holdCheck) bool {
	switch hd.ScopeKind {
	case store.HoldScopeSession:
		return (c.taskID != "" && hd.TaskID == c.taskID) || (c.chatID != "" && hd.ChatID == c.chatID)
	case store.HoldScopeIssue:
		return c.issueID != "" && hd.IssueID == c.issueID
	}
	if c.sessionOnly || c.workerID == "" || hd.WorkerID != c.workerID {
		return false
	}
	switch hd.ScopeKind {
	case store.HoldScopeMachine:
		if hd.Resource != nil && hd.Resource.Kind == ResourceRestarts {
			return c.restart
		}
		return true
	case store.HoldScopeResource:
		return textMentionsResource(c.text, hd.Resource)
	}
	return false
}

// textMentionsResource reports whether free text names a resource (its name as a word,
// or its port).
func textMentionsResource(text string, r *store.Resource) bool {
	if r == nil || strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	isDigit := func(b byte) bool { return '0' <= b && b <= '9' }
	isNameByte := func(b byte) bool { return 'a' <= b && b <= 'z' || isDigit(b) || b == '_' || b == '-' }
	// A name stands alone when no name byte (or a dot) precedes it and no name byte
	// follows it: "postgres" in "stop postgres." but not in "postgresql" or "my.postgres".
	if r.Name != "" && containsBounded(lower, strings.ToLower(r.Name),
		func(b byte) bool { return isNameByte(b) || b == '.' }, isNameByte) {
		return true
	}
	return r.Port > 0 && containsBounded(lower, strconv.Itoa(r.Port), isDigit, isDigit)
}

// containsBounded reports whether word occurs in s with neither the byte before it
// matching joinsBefore nor the byte after it matching joinsAfter.
func containsBounded(s, word string, joinsBefore, joinsAfter func(byte) bool) bool {
	for from := 0; ; {
		i := strings.Index(s[from:], word)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(word)
		if (start == 0 || !joinsBefore(s[start-1])) && (end == len(s) || !joinsAfter(s[end])) {
			return true
		}
		from = start + 1
	}
}

// holdError is the error an automatic action gets on a held scope. It tells the agent
// what happened and that it must ask the user.
func holdError(hd store.Hold, where string) error {
	scope := where
	switch hd.ScopeKind {
	case store.HoldScopeSession:
		scope = "this session"
		if hd.TaskID != "" {
			scope = "task " + hd.TaskID
		}
	case store.HoldScopeIssue:
		scope = "issue " + hd.IssueID
	case store.HoldScopeResource:
		scope = describeResource(hd.Resource) + " on " + where
	}
	return fmt.Errorf("%s is on hold since %s: %s (hold %s). Nothing automatic may happen there until the user releases it: "+
		"do not retry, restart or work around it — ask the user (ask_user) what to do. They can release the hold in Syre, or tell you to call release_hold",
		scope, hd.CreatedAt.Local().Format("15:04"), hd.Summary, hd.SID)
}

// describeResource renders a resource: "service nginx", "port 80".
func describeResource(r *store.Resource) string {
	if r == nil {
		return "the machine"
	}
	switch {
	case r.Kind == ResourceRestarts:
		return "automatic restarts"
	case r.Port > 0 && r.Name == "":
		return "port " + strconv.Itoa(r.Port)
	case r.Name != "" && r.Kind == "":
		return r.Name
	case r.Name != "":
		return r.Kind + " " + r.Name
	}
	return r.Kind
}

// holdSpec describes a hold to place after an intervention.
type holdSpec struct {
	scope    string
	workerID string
	taskID   string
	chatID   string
	issueID  string
	resource *store.Resource
	summary  string
}

// holdAfterIntervention places a hold for an unrequested user intervention (cause is a
// user action without a request correlation). An equal active hold is reused. It
// returns the hold and whether one is in place.
func (h *Hub) holdAfterIntervention(ctx context.Context, causedBy store.Cause, spec holdSpec) (store.Hold, bool) {
	if !cause.IsUser(causedBy) || causedBy.RequestID != "" {
		return store.Hold{}, false
	}
	ctx = context.WithoutCancel(ctx)
	if existing, ok := h.findEqualHold(ctx, spec); ok {
		return existing, true
	}
	hd, err := h.store.CreateHold(ctx, store.Hold{
		ScopeKind: spec.scope, WorkerID: spec.workerID, TaskID: spec.taskID, ChatID: spec.chatID, IssueID: spec.issueID,
		Resource: spec.resource, Summary: spec.summary, Cause: causedBy,
	})
	if err != nil {
		h.logger.Warn("create hold failed", "err", err)
		return store.Hold{}, false
	}
	h.broadcastFleetUpdate(protocol.FleetKindHold, hd)
	ec := causedBy
	ec.HoldID = hd.ID
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindHold, Action: "created", Cause: ec,
		WorkerID: hd.WorkerID, TaskID: hd.TaskID, ChatID: hd.ChatID,
		Summary:  fmt.Sprintf("Hold %s placed on %s: %s. Nothing automatic happens there until the user releases it.", hd.SID, h.holdScopeLabel(ctx, hd), hd.Summary),
		MetaJSON: audit.Meta(map[string]any{"hold_sid": hd.SID, "scope": hd.ScopeKind, "resource": hd.Resource}),
	})
	return hd, true
}

func (h *Hub) findEqualHold(ctx context.Context, spec holdSpec) (store.Hold, bool) {
	holds, err := h.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true, WorkerID: spec.workerID, IssueID: spec.issueID})
	if err != nil {
		return store.Hold{}, false
	}
	for _, hd := range holds {
		if hd.ScopeKind != spec.scope || hd.TaskID != spec.taskID || hd.ChatID != spec.chatID || hd.IssueID != spec.issueID {
			continue
		}
		if describeResource(hd.Resource) == describeResource(spec.resource) {
			return hd, true
		}
	}
	return store.Hold{}, false
}

// holdScopeLabel renders a hold's scope for people: "task t7qk3m on host-1",
// "service nginx on host-1", "host-1".
func (h *Hub) holdScopeLabel(ctx context.Context, hd store.Hold) string {
	where := h.workerLabel(ctx, hd.WorkerID)
	switch hd.ScopeKind {
	case store.HoldScopeSession:
		if hd.TaskID != "" {
			if t, err := h.store.GetTask(ctx, hd.TaskID); err == nil {
				return "task " + t.SID + " on " + where
			}
			return "task " + hd.TaskID
		}
		if cs, err := h.store.GetChatSession(ctx, hd.ChatID); err == nil {
			return "chat " + cs.SID + " (" + cs.Title + ")"
		}
		return "chat " + hd.ChatID
	case store.HoldScopeIssue:
		if tk, err := h.store.GetIssue(ctx, hd.IssueID); err == nil {
			return "issue " + tk.SID + " (" + tk.Title + ")"
		}
		return "issue " + hd.IssueID
	case store.HoldScopeResource:
		return describeResource(hd.Resource) + " on " + where
	}
	if hd.Resource != nil && hd.Resource.Kind == ResourceRestarts {
		return "automatic restarts on " + where
	}
	return where
}

// releaseHold releases an active hold with the cause in ctx.
func (h *Hub) releaseHold(ctx context.Context, id, note string) (store.Hold, error) {
	hd, err := h.store.GetHold(ctx, id)
	if err != nil {
		return hd, err
	}
	if !hd.Active() {
		return hd, nil
	}
	causedBy := cause.From(ctx)
	by := cause.DescribeActor(causedBy)
	if causedBy.ActorID != "" && cause.IsUser(causedBy) {
		by = causedBy.ActorID
	}
	ok, err := h.store.ReleaseHold(context.WithoutCancel(ctx), hd.ID, by, strings.TrimSpace(note), time.Now().UTC())
	if err != nil {
		return hd, err
	}
	if updated, err := h.store.GetHold(ctx, hd.ID); err == nil {
		hd = updated
	}
	if !ok {
		return hd, nil
	}
	h.broadcastFleetUpdate(protocol.FleetKindHold, hd)
	ec := causedBy
	ec.HoldID = hd.ID
	msg := fmt.Sprintf("Hold %s on %s released by %s", hd.SID, h.holdScopeLabel(ctx, hd), cause.DescribeActor(causedBy))
	if n := strings.TrimSpace(note); n != "" {
		msg += ": " + n
	}
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindHold, Action: "released", Cause: ec,
		WorkerID: hd.WorkerID, TaskID: hd.TaskID, ChatID: hd.ChatID, Summary: msg,
		MetaJSON: audit.Meta(map[string]any{"hold_sid": hd.SID}),
	})
	h.recordAudit(ctx, store.AuditEvent{
		Action: AuditHoldRelease, WorkerID: hd.WorkerID, TaskID: hd.TaskID, Message: msg,
		MetaJSON: audit.Meta(map[string]any{"hold_id": hd.ID, "hold_sid": hd.SID}),
	})
	// Work that waited for the scope may run now.
	h.kickScheduler()
	return hd, nil
}

// releaseSessionHolds releases the active session holds on a task or chat (resume,
// hand back after Take control).
func (h *Hub) releaseSessionHolds(ctx context.Context, taskID, chatID, note string) []store.Hold {
	holds, err := h.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true, TaskID: taskID, ChatID: chatID})
	if err != nil {
		return nil
	}
	var out []store.Hold
	for _, hd := range holds {
		if hd.ScopeKind != store.HoldScopeSession {
			continue
		}
		if r, err := h.releaseHold(ctx, hd.ID, note); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// holdLabelsFor lists active holds covering a task's session or machine as "h… summary".
func (h *Hub) holdLabelsFor(ctx context.Context, workerID, taskID, chatID string) []string {
	holds, err := h.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true})
	if err != nil {
		return nil
	}
	var out []string
	for _, hd := range holds {
		session := hd.ScopeKind == store.HoldScopeSession && ((taskID != "" && hd.TaskID == taskID) || (chatID != "" && hd.ChatID == chatID))
		machine := hd.ScopeKind != store.HoldScopeSession && workerID != "" && hd.WorkerID == workerID
		if session || machine {
			out = append(out, hd.SID+" "+h.holdScopeLabel(ctx, hd)+": "+hd.Summary)
		}
	}
	return out
}

// --- terminal command heuristics ---------------------------------------------------------

// commandEffect is what a (redacted) terminal command does to the machine, as far as a
// heuristic can tell.
type commandEffect struct {
	// intervention: the command acts on something an agent may depend on (stops, kills,
	// restarts, reconfigures), as opposed to reading or editing files.
	intervention bool
	verb         string // stop, start, restart, kill, reload, ...
	resource     *store.Resource
}

var envAssign = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// commandWords splits a redacted command into words, dropping sudo/doas, env
// assignments and quotes; only the first pipeline/sequence segment is considered.
func commandWords(cmd string) []string {
	for _, sep := range []string{"&&", "||", ";", "|"} {
		if i := strings.Index(cmd, sep); i >= 0 {
			cmd = cmd[:i]
		}
	}
	var out []string
	skipValue := false
	for _, f := range strings.Fields(cmd) {
		f = strings.Trim(f, `"'`)
		if f == "" {
			continue
		}
		if skipValue {
			skipValue = false
			continue
		}
		if len(out) == 0 && (f == "sudo" || f == "doas" || f == "env" || f == "nohup" || f == "time" || envAssign.MatchString(f)) {
			continue
		}
		if len(out) == 0 && strings.HasPrefix(f, "-") {
			// A sudo/doas/env flag; one that takes a value takes the next word with it.
			skipValue = prefixFlagTakesValue[f]
			continue
		}
		out = append(out, f)
	}
	return out
}

// prefixFlagTakesValue lists the sudo, doas and env flags whose value is the next word
// (sudo -u postgres pg_ctl stop runs pg_ctl, not postgres).
var prefixFlagTakesValue = map[string]bool{
	"-u": true, "--user": true, "-g": true, "--group": true, "-U": true, "--other-user": true,
	"-C": true, "--close-from": true, "--chdir": true, "-D": true, "-R": true, "--chroot": true,
	"-p": true, "--prompt": true, "-r": true, "--role": true, "-t": true, "--type": true,
	"-T": true, "--command-timeout": true, "--unset": true,
}

// positional returns the non-flag words of args.
func positional(args []string) []string {
	var out []string
	skipNext := false
	for _, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") {
			// Flags that take a value.
			switch a {
			case "-u", "--user", "-H", "--host", "-s", "--signal", "-n", "--namespace":
				skipNext = true
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

var serviceVerbs = map[string]bool{
	"stop": true, "start": true, "restart": true, "reload": true, "kill": true, "disable": true,
	"enable": true, "mask": true, "unmask": true, "try-restart": true, "reload-or-restart": true, "condrestart": true,
}

// analyzeCommand derives the effect of a redacted terminal command.
func analyzeCommand(cmd string) commandEffect {
	w := commandWords(cmd)
	if len(w) == 0 {
		return commandEffect{}
	}
	head := strings.ToLower(w[0])
	if i := strings.LastIndexAny(head, `/\`); i >= 0 {
		head = head[i+1:]
	}
	head = strings.TrimSuffix(head, ".exe")
	c := commandLine{head: head, args: w[1:], pos: positional(w[1:])}
	switch head {
	case "systemctl":
		return c.systemctl()
	case "service":
		return c.service()
	case "launchctl":
		return c.launchctl()
	case "brew":
		return c.brewServices()
	case "sc", "net":
		return c.windowsService()
	case "stop-service", "start-service", "restart-service", "suspend-service":
		return c.serviceCmdlet()
	case "stop-process", "taskkill":
		return c.stopProcess()
	case "pkill", "killall":
		return c.killByName()
	case "kill":
		return c.killPID()
	case "fuser":
		return c.fuser()
	case "docker", "podman", "nerdctl":
		return c.container()
	case "docker-compose":
		return composeEffect(c.pos)
	case "nginx", "apachectl", "httpd", "caddy":
		return c.webServer()
	case "pg_ctl", "pg_ctlcluster":
		return c.postgres()
	case "shutdown", "reboot", "halt", "poweroff":
		return commandEffect{intervention: true, verb: head}
	}
	return commandEffect{}
}

// commandLine is a terminal command as analyzeCommand reads it: the program name
// (lowercased, without path or .exe), its arguments, and their non-flag words.
type commandLine struct {
	head string
	args []string
	pos  []string
}

// serviceEffect is an intervention of verb on the named service; on no service when
// the name is empty or redacted.
func serviceEffect(verb, name string) commandEffect {
	name = strings.TrimSuffix(strings.Trim(name, `"'`), ".service")
	if name == "" || name == "…" {
		return commandEffect{intervention: true, verb: verb}
	}
	return commandEffect{intervention: true, verb: verb, resource: &store.Resource{Kind: "service", Name: name}}
}

// systemctl is a systemctl service verb on a unit, or a power verb.
func (c commandLine) systemctl() commandEffect {
	pos := c.pos
	if len(pos) >= 1 && serviceVerbs[strings.ToLower(pos[0])] {
		if len(pos) >= 2 {
			return serviceEffect(strings.ToLower(pos[0]), pos[1])
		}
		return commandEffect{intervention: true, verb: strings.ToLower(pos[0])}
	}
	if len(pos) >= 1 && (pos[0] == "reboot" || pos[0] == "poweroff" || pos[0] == "halt" || pos[0] == "suspend") {
		return commandEffect{intervention: true, verb: pos[0]}
	}
	return commandEffect{}
}

// service is `service <name> <verb>`.
func (c commandLine) service() commandEffect {
	if len(c.pos) >= 2 && serviceVerbs[strings.ToLower(c.pos[1])] {
		return serviceEffect(strings.ToLower(c.pos[1]), c.pos[0])
	}
	return commandEffect{}
}

// launchctl is a launchctl verb on a launchd job, named by its label or plist.
func (c commandLine) launchctl() commandEffect {
	pos := c.pos
	if len(pos) == 0 {
		return commandEffect{}
	}
	switch v := strings.ToLower(pos[0]); v {
	case "stop", "start", "kickstart", "bootout", "unload", "load", "kill", "bootstrap", "disable", "enable":
		if len(pos) >= 2 {
			name := pos[len(pos)-1]
			if i := strings.LastIndex(name, "/"); i >= 0 {
				name = name[i+1:]
			}
			name = strings.TrimSuffix(name, ".plist")
			return commandEffect{intervention: true, verb: v, resource: &store.Resource{Kind: "service", Name: name}}
		}
		return commandEffect{intervention: true, verb: v}
	}
	return commandEffect{}
}

// brewServices is `brew services <verb> <name>`.
func (c commandLine) brewServices() commandEffect {
	pos := c.pos
	if len(pos) >= 2 && pos[0] == "services" && serviceVerbs[strings.ToLower(pos[1])] {
		if len(pos) >= 3 {
			return serviceEffect(strings.ToLower(pos[1]), pos[2])
		}
		return commandEffect{intervention: true, verb: strings.ToLower(pos[1])}
	}
	return commandEffect{}
}

// windowsService is `sc` or `net` stop, start, pause or continue on a service.
func (c commandLine) windowsService() commandEffect {
	if len(c.pos) >= 2 {
		switch v := strings.ToLower(c.pos[0]); v {
		case "stop", "start", "pause", "continue":
			return serviceEffect(v, c.pos[1])
		}
	}
	return commandEffect{}
}

// serviceCmdlet is a PowerShell *-Service cmdlet on the service its -Name or first
// word names.
func (c commandLine) serviceCmdlet() commandEffect {
	verb := strings.TrimSuffix(c.head, "-service")
	name := ""
	for i := 0; i < len(c.args); i++ {
		if strings.EqualFold(c.args[i], "-name") && i+1 < len(c.args) {
			name = c.args[i+1]
			break
		}
	}
	if name == "" && len(c.pos) > 0 {
		name = c.pos[0]
	}
	return serviceEffect(verb, name)
}

// stopProcess is Stop-Process or taskkill on the process its -Name or /IM names.
func (c commandLine) stopProcess() commandEffect {
	name := ""
	for i := 0; i < len(c.args); i++ {
		if (strings.EqualFold(c.args[i], "-name") || strings.EqualFold(c.args[i], "/im")) && i+1 < len(c.args) {
			name = strings.TrimSuffix(c.args[i+1], ".exe")
			break
		}
	}
	if name != "" {
		return commandEffect{intervention: true, verb: "kill", resource: &store.Resource{Kind: "process", Name: name}}
	}
	return commandEffect{intervention: true, verb: "kill"}
}

// killByName is pkill or killall on the process its last word names.
func (c commandLine) killByName() commandEffect {
	if len(c.pos) >= 1 {
		return commandEffect{intervention: true, verb: "kill", resource: &store.Resource{Kind: "process", Name: c.pos[len(c.pos)-1]}}
	}
	return commandEffect{intervention: true, verb: "kill"}
}

// killPID is kill on the pid its first word names.
func (c commandLine) killPID() commandEffect {
	if len(c.pos) >= 1 {
		if _, err := strconv.Atoi(c.pos[0]); err == nil {
			return commandEffect{intervention: true, verb: "kill", resource: &store.Resource{Kind: "process", Name: "pid " + c.pos[0]}}
		}
	}
	return commandEffect{intervention: true, verb: "kill"}
}

// fuser is fuser on the first port it names (`8080/tcp`).
func (c commandLine) fuser() commandEffect {
	for _, a := range c.pos {
		p, _, _ := strings.Cut(a, "/")
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return commandEffect{intervention: true, verb: "kill", resource: &store.Resource{Kind: "port", Port: n}}
		}
	}
	return commandEffect{}
}

// container is a docker, podman or nerdctl container verb (with or without
// `container`), or their compose subcommand.
func (c commandLine) container() commandEffect {
	pos := c.pos
	if len(pos) == 0 {
		return commandEffect{}
	}
	v := strings.ToLower(pos[0])
	if v == "container" && len(pos) >= 2 {
		v, pos = strings.ToLower(pos[1]), pos[1:]
	}
	switch v {
	case "stop", "kill", "restart", "rm", "start", "pause", "unpause":
		if len(pos) >= 2 {
			return commandEffect{intervention: true, verb: v, resource: &store.Resource{Kind: "container", Name: pos[1]}}
		}
		return commandEffect{intervention: true, verb: v}
	case "compose":
		return composeEffect(pos[1:])
	}
	return commandEffect{}
}

// composeEffect is a compose verb (pos[0]) on the service pos[1] names.
func composeEffect(pos []string) commandEffect {
	if len(pos) == 0 {
		return commandEffect{}
	}
	switch cv := strings.ToLower(pos[0]); cv {
	case "down", "stop", "restart", "up", "kill", "rm":
		if len(pos) >= 2 {
			return commandEffect{intervention: true, verb: cv, resource: &store.Resource{Kind: "container", Name: pos[1]}}
		}
		return commandEffect{intervention: true, verb: cv}
	}
	return commandEffect{}
}

// webServer is a web server's -s/-k signal or stop, reload, restart or graceful verb,
// on the server itself.
func (c commandLine) webServer() commandEffect {
	for i, a := range c.args {
		if (a == "-s" || a == "-k") && i+1 < len(c.args) {
			return commandEffect{intervention: true, verb: c.args[i+1], resource: &store.Resource{Kind: "service", Name: c.head}}
		}
	}
	if len(c.pos) >= 1 && (c.pos[0] == "stop" || c.pos[0] == "reload" || c.pos[0] == "restart" || c.pos[0] == "graceful") {
		return commandEffect{intervention: true, verb: c.pos[0], resource: &store.Resource{Kind: "service", Name: c.head}}
	}
	return commandEffect{}
}

// postgres is pg_ctl or pg_ctlcluster stop, start, restart or reload.
func (c commandLine) postgres() commandEffect {
	for _, a := range c.pos {
		switch a {
		case "stop", "start", "restart", "reload":
			return commandEffect{intervention: true, verb: a, resource: &store.Resource{Kind: "service", Name: "postgres"}}
		}
	}
	return commandEffect{}
}

// sameResource reports whether two resources name the same thing (case-insensitive
// names; ports by number). Services and processes of the same name match each other.
func sameResource(a, b *store.Resource) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Port > 0 && a.Port == b.Port {
		return true
	}
	if a.Name == "" || b.Name == "" {
		return false
	}
	an, bn := strings.ToLower(a.Name), strings.ToLower(b.Name)
	if an != bn && strings.TrimSuffix(an, "d") != strings.TrimSuffix(bn, "d") {
		return false
	}
	kinds := func(k string) string {
		switch k {
		case "service", "process", "daemon":
			return "service"
		}
		return k
	}
	return kinds(a.Kind) == kinds(b.Kind) || a.Kind == "" || b.Kind == ""
}

// --- REST --------------------------------------------------------------------------------

func (s *Server) handleListHolds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.HoldFilter{
		ActiveOnly: q.Get("active") == "1" || q.Get("active") == "true",
		WorkerID:   ids.Resolve(r.Context(), s.store, ids.Machine, strings.TrimSpace(q.Get("worker_id"))),
		TaskID:     ids.Resolve(r.Context(), s.store, ids.Task, strings.TrimSpace(q.Get("task_id"))),
		ChatID:     ids.Resolve(r.Context(), s.store, ids.Chat, strings.TrimSpace(q.Get("chat_id"))),
		IssueID:    ids.Resolve(r.Context(), s.store, ids.Issue, strings.TrimSpace(q.Get("issue_id"))),
	}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		f.Limit = n
	}
	holds, err := s.store.ListHolds(r.Context(), f)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if holds == nil {
		holds = []store.Hold{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"holds": holds})
}

func (s *Server) handleReleaseHold(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Note string `json:"note"`
	}
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	hd, err := s.hub.releaseHold(r.Context(), r.PathValue("id"), body.Note)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "hold not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, hd)
}

// handleCreateHold places a hold the user asked for directly (the Hold button on a
// session or machine): a session hold for a task or chat, else a machine hold. A hold
// never suspends anything; it stops automatic actions there until it is released.
func (s *Server) handleCreateHold(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TaskID   string `json:"task_id"`
		ChatID   string `json:"chat_id"`
		WorkerID string `json:"worker_id"`
		IssueID  string `json:"issue_id"`
		Note     string `json:"note"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	ctx := r.Context()
	causedBy := cause.From(ctx)
	if !cause.IsUser(causedBy) {
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "only a user can place a hold"})
		return
	}
	note := strings.TrimSpace(body.Note)
	summary := func(label string) string {
		if note != "" {
			return "The user held " + label + ": " + note
		}
		return "The user held " + label
	}
	var spec holdSpec
	var label string
	switch {
	case strings.TrimSpace(body.TaskID) != "":
		t, err := s.store.GetTask(ctx, ids.Resolve(ctx, s.store, ids.Task, strings.TrimSpace(body.TaskID)))
		if err != nil {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		label = fmt.Sprintf("task %s on %s", t.SID, s.hub.workerLabel(ctx, t.WorkerID))
		spec = holdSpec{scope: store.HoldScopeSession, workerID: t.WorkerID, taskID: t.ID, summary: summary(label)}
	case strings.TrimSpace(body.ChatID) != "":
		cs, err := s.store.GetChatSession(ctx, ids.Resolve(ctx, s.store, ids.Chat, strings.TrimSpace(body.ChatID)))
		if err != nil {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "chat not found"})
			return
		}
		label = fmt.Sprintf("chat %s (%s)", cs.SID, cs.Title)
		spec = holdSpec{scope: store.HoldScopeSession, workerID: cs.WorkerID, chatID: cs.ID, summary: summary(label)}
	case strings.TrimSpace(body.WorkerID) != "":
		wk, err := s.store.GetWorker(ctx, ids.Resolve(ctx, s.store, ids.Machine, strings.TrimSpace(body.WorkerID)))
		if err != nil {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "machine not found"})
			return
		}
		label = wk.Name
		spec = holdSpec{scope: store.HoldScopeMachine, workerID: wk.ID, summary: summary(wk.Name)}
	case strings.TrimSpace(body.IssueID) != "":
		tk, err := s.store.GetIssue(ctx, ids.Resolve(ctx, s.store, ids.Issue, strings.TrimSpace(body.IssueID)))
		if err != nil {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "issue not found"})
			return
		}
		label = fmt.Sprintf("issue %s (%s)", tk.SID, tk.Title)
		spec = holdSpec{scope: store.HoldScopeIssue, issueID: tk.ID, summary: summary(label)}
	default:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "task_id, chat_id, worker_id or issue_id is required"})
		return
	}
	hd, ok := s.hub.holdAfterIntervention(ctx, causedBy, spec)
	if !ok {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not place the hold"})
		return
	}
	s.hub.recordIntervention(ctx, causedBy, "hold", spec.workerID, spec.taskID, spec.chatID,
		fmt.Sprintf("%s held %s", textutil.Capitalize(cause.DescribeActor(causedBy)), label))
	hubapi.WriteJSON(w, http.StatusOK, hd)
}
