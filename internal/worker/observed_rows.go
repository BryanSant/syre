package worker

import (
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// rowSet is what observedSessions knows of its rows (o.mu held for all of it).
type rowSet struct {
	rows *ownership.Rows
	// out are the rows reported, by key: what was sent last and what the row is now.
	out map[string]*rowState
	// convRow maps each conversation of a live row to the row's key.
	convRow map[string]string
	// before are the agent processes that ran when syred first looked: their rows were
	// there before syred, the hub may know them.
	before    map[ownership.ProcRef]bool
	firstPass bool
	// nested are nested agents' conversations by their process, for their nodes; and
	// since when one has been waiting for its root's row.
	nested     map[ownership.ProcRef]ownership.AgentInfo
	nestedWait map[string]time.Time
	nestedLog  map[string]bool
}

// rowState is one reported row.
type rowState struct {
	sent    protocol.ExternalSessionPayload
	proc    ownership.ProcRef
	current string
	convs   []string
}

// resumed reports events that start new work in a conversation: a prompt, or the agent
// working again.
func resumed(evs []protocol.AgentChatEvent) bool {
	for _, ev := range evs {
		if ev.Kind == protocol.EventUserMessage || ev.Kind == protocol.EventStatus && ev.Status == protocol.ChatStatusWorking {
			return true
		}
	}
	return false
}

// resolveRows places this pass's conversations in rows (ownership.Rows) and reports each
// row that changed, and done for each row that ended.
func (o *observedSessions) resolveRows() {
	table := o.procTable()
	o.mu.Lock()
	if o.rows == nil {
		o.rows = ownership.NewRows()
		o.out, o.convRow = map[string]*rowState{}, map[string]string{}
		o.nested, o.nestedWait, o.nestedLog = map[ownership.ProcRef]ownership.AgentInfo{}, map[string]time.Time{}, map[string]bool{}
	}
	pass := &rowPass{o: o, table: table, now: o.now(), stOf: map[string]*observedState{}, alive: map[ownership.ProcRef]bool{}}
	pass.gather()
	pass.rows, pass.place = o.rows.Resolve(slices.Collect(mapKeys(pass.alive)), pass.convs)
	pass.placeNested()
	emit := pass.report()
	o.mu.Unlock()
	for _, p := range emit {
		o.emit(p)
	}
}

// rowPass is one resolveRows pass (o.mu held throughout): the process table, this
// pass's conversations and their states, the live processes, and the resolved rows.
type rowPass struct {
	o     *observedSessions
	table map[int]shells.Proc
	now   time.Time
	stOf  map[string]*observedState
	convs []ownership.Conv
	alive map[ownership.ProcRef]bool
	rows  []ownership.Row
	place map[string]ownership.Place
}

// ref is pid's process reference, with its start when the process table has it.
func (r *rowPass) ref(pid int) ownership.ProcRef {
	if p, ok := r.table[pid]; ok {
		return ownership.Ref(pid, p.Start)
	}
	return ownership.ProcRef{PID: pid}
}

// gather lists this pass's conversations with their holders and roots, the processes
// still alive (including those of rows already reported), and on the first pass the
// processes that ran before syred looked.
func (r *rowPass) gather() {
	o, table := r.o, r.table
	for _, st := range o.st {
		r.stOf[st.conv] = st
		c := ownership.Conv{ID: st.conv, Live: st.live, At: st.lastWrite}
		if st.live && st.pid > 0 && (table == nil || table[st.pid].PID == st.pid) {
			c.Holder = r.ref(st.pid)
			r.alive[c.Holder] = true
			if table != nil {
				c.Root = topAgent(table, st.pid, r.ref, o.procs.Argv)
			}
		}
		r.convs = append(r.convs, c)
	}
	// A row whose process still runs stays, even when no conversation names it this pass.
	for _, rs := range o.out {
		if rs.proc.Known() && (table == nil || r.ref(rs.proc.PID) == rs.proc) {
			r.alive[rs.proc] = true
		}
	}
	if !o.firstPass {
		o.firstPass, o.before = true, map[ownership.ProcRef]bool{}
		for p := range r.alive {
			o.before[p] = true
		}
	}
}

// placeNested records nested agents' conversations as nodes of their root's tree; one
// whose root has no row is held back, and logged once if it never gets one.
func (r *rowPass) placeNested() {
	o, now := r.o, r.now
	rootRow := map[ownership.ProcRef]bool{}
	for _, row := range r.rows {
		rootRow[row.Proc] = true
	}
	clear(o.nested)
	waiting := map[string]bool{}
	for _, c := range r.convs {
		if r.place[c.ID].Role != ownership.RoleNested {
			continue
		}
		st := r.stOf[c.ID]
		o.nested[c.Holder] = ownership.AgentInfo{Conversation: c.ID, Title: st.p.Title, State: nodeStateOf(st.p.Status), Label: st.p.Tool}
		if rootRow[c.Root] {
			continue
		}
		waiting[c.ID] = true
		since, ok := o.nestedWait[c.ID]
		if !ok {
			o.nestedWait[c.ID] = now
		} else if now.Sub(since) >= ownership.HoldFor && !o.nestedLog[c.ID] {
			o.nestedLog[c.ID] = true
			o.logger.Error("a nested agent's root agent has no row: not shown", "conversation", c.ID, "agent", st.p.Agent, "pid", c.Holder.PID, "root_pid", c.Root.PID)
		}
	}
	for id := range o.nestedWait {
		if !waiting[id] {
			delete(o.nestedWait, id)
			delete(o.nestedLog, id)
		}
	}
}

// report works out the payloads to send: each live row that changed since it was last
// sent, then done for each reported row that ended.
func (r *rowPass) report() []protocol.ExternalSessionPayload {
	o := r.o
	// A conversation that went on in another is linked to that one's row once the hub
	// has it: a row reported in an earlier pass.
	reported := map[string]string{}
	for _, row := range r.rows {
		if rs := o.out[row.Key]; rs != nil && rs.sent.ExternalID != "" {
			for _, c := range row.Convs {
				reported[c] = row.Key
			}
		}
	}
	var emit []protocol.ExternalSessionPayload
	live := map[string]bool{}
	clear(o.convRow)
	for _, row := range r.rows {
		st := r.stOf[row.Current]
		if st == nil {
			continue // its conversation ended or turned out to be Syre's: the row ends
		}
		live[row.Key] = true
		for _, c := range row.Convs {
			o.convRow[c] = row.Key
		}
		if out, changed := o.rowReport(row, st, reported); changed {
			emit = append(emit, out)
		}
	}
	for key, rs := range o.out {
		if live[key] {
			continue
		}
		delete(o.out, key)
		p := rs.sent
		p.Status, p.Tool, p.ChangedFiles, p.Activity, p.Waiting, p.LastReplyTail = protocol.ChatStatusDone, "", nil, protocol.ActivityNone, "", ""
		p.PendingCall = nil
		emit = append(emit, p)
	}
	return emit
}

// rowReport updates live row r's reported state from its current conversation's st and
// returns its payload, with changed false when it shows what was sent last.
func (o *observedSessions) rowReport(r ownership.Row, st *observedState, reported map[string]string) (protocol.ExternalSessionPayload, bool) {
	rs := o.out[r.Key]
	fresh := rs == nil
	if fresh {
		rs = &rowState{}
		o.out[r.Key] = rs
	}
	switched := rs.current != r.Current
	rs.proc, rs.current, rs.convs = r.Proc, r.Current, r.Convs
	out := st.p
	out.ExternalID = r.Key
	if key := reported[st.continuedIn]; key != r.Key {
		out.ContinuedIn = key
	}
	out.ChangedFiles = st.changed
	out.LastWrite = st.lastWrite
	out.Activity = protocol.ActivityNone
	if switched && !fresh {
		out.Reset = true
	}
	if st.activityNew || switched && !fresh || fresh && r.Proc.Known() && !o.before[r.Proc] {
		out.Activity = protocol.ActivityNew
	}
	if !fresh && !switched && !st.activityNew && sameRow(rs.sent, out) {
		return out, false
	}
	st.activityNew, st.changed = false, nil
	rs.sent = out
	rs.sent.ChangedFiles = nil
	rs.sent.Reset = false
	return out, true
}

// sameRow reports whether a row's report shows what was sent.
func sameRow(a, b protocol.ExternalSessionPayload) bool {
	return a.Status == b.Status && a.Tool == b.Tool && a.Title == b.Title && a.Waiting == b.Waiting && a.PendingCall.Equal(b.PendingCall) && a.Model == b.Model &&
		a.Cwd == b.Cwd && a.Branch == b.Branch && a.Settlement == b.Settlement && a.LastReplyTail == b.LastReplyTail &&
		a.ContinuedIn == b.ContinuedIn && len(b.ChangedFiles) == 0
}

func mapKeys[K comparable, V any](m map[K]V) func(func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// procTable reads the process table by pid (nil without one), with each process's start.
func (o *observedSessions) procTable() map[int]shells.Proc {
	if o.procs == nil {
		return nil
	}
	list, err := o.procs.Snapshot()
	if err != nil {
		return nil
	}
	out := make(map[int]shells.Proc, len(list))
	for _, p := range list {
		if !p.Zombie {
			out[p.PID] = p
		}
	}
	return out
}

// topAgent is pid's topmost agent-process ancestor (zero when pid is a root agent),
// following only parent links whose parent started no later than its child.
func topAgent(table map[int]shells.Proc, pid int, ref func(int) ownership.ProcRef, argv func(int) []string) ownership.ProcRef {
	var top ownership.ProcRef
	cur, ok := table[pid]
	if !ok {
		return top
	}
	for range 64 {
		par, ok := table[cur.PPID]
		if !ok || cur.PPID == cur.PID || !par.Start.IsZero() && !cur.Start.IsZero() && cur.Start.Before(par.Start) {
			break
		}
		if ownership.AgentOf(par.Name, func() []string { return argv(par.PID) }) != "" {
			top = ref(par.PID)
		}
		cur = par
	}
	return top
}

// nodeStateOf is a nested agent's node state from its conversation's status.
func nodeStateOf(status protocol.ChatStatus) protocol.NodeState {
	switch status {
	case protocol.ChatStatusWorking:
		return protocol.NodeWorking
	case protocol.ChatStatusAwaitingDecision:
		return protocol.NodeAsking
	case protocol.ChatStatusDone, protocol.ChatStatusReleased, protocol.ChatStatusDormant:
		return protocol.NodeDone
	case protocol.ChatStatusFailed:
		return protocol.NodeFailed
	case protocol.ChatStatusCanceled:
		return protocol.NodeKilled
	case protocol.ChatStatusStarting:
		return protocol.NodeThinking
	case protocol.ChatStatusReady, protocol.ChatStatusIdle, protocol.ChatStatusSuspended:
	}
	return protocol.NodeIdle
}

// describe tells a nested agent process's conversation (ownership.Input.Describe).
func (o *observedSessions) describe(p ownership.ProcRef) (ownership.AgentInfo, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.describeLocked(p)
}

func (o *observedSessions) describeLocked(p ownership.ProcRef) (ownership.AgentInfo, bool) {
	info, ok := o.nested[p]
	return info, ok
}

// pids maps each live row with a known process to it (row key → PID).
func (o *observedSessions) pids() map[string]int {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := map[string]int{}
	for key, rs := range o.out {
		if rs.proc.Known() {
			out[key] = rs.proc.PID
		}
	}
	return out
}

// activeIDs returns the row keys of observed sessions currently working, awaiting a
// decision, or waiting on active background sub-agents.
func (o *observedSessions) activeIDs() map[string]bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := map[string]bool{}
	for key, rs := range o.out {
		if rs.sent.Status == protocol.ChatStatusWorking || rs.sent.Status == protocol.ChatStatusAwaitingDecision {
			out[key] = true
			continue
		}
		if rj := o.rowJobs[key]; rj != nil {
			for _, n := range rj.sent.Nodes {
				if n.IsAgent() && !n.Finished() {
					out[key] = true
					break
				}
			}
		}
	}
	return out
}

// conversation is the conversation extID names: a row's current one, else the
// conversation with that id.
func (o *observedSessions) conversation(extID string) (observe.Session, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.conversationLocked(extID)
}

func (o *observedSessions) conversationLocked(extID string) (observe.Session, bool) {
	if rs := o.out[extID]; rs != nil {
		if s, ok := o.known[rs.current]; ok {
			return s, true
		}
	}
	s, ok := o.known[extID]
	return s, ok
}

// rowConvs lists the conversations of row extID, newest first (just extID when it is no
// row).
func (o *observedSessions) rowConvs(extID string) []string {
	if rs := o.out[extID]; rs != nil {
		out := slices.Clone(rs.convs)
		slices.Reverse(out)
		return out
	}
	return []string{extID}
}

// rowStateOf is the live conversation state row extID shows (o.mu held; nil if none).
func (o *observedSessions) rowStateOf(extID string) *observedState {
	conv := extID
	if rs := o.out[extID]; rs != nil {
		conv = rs.current
	}
	for _, st := range o.st {
		if st.conv == conv {
			return st
		}
	}
	return nil
}
