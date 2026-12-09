package ownership

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shellint"
)

// Proc is one process node with what the process tracker knows of it.
type Proc struct {
	ProcNode
	Start   time.Time
	Command string
	// Busy: a shell runs a command (a process under it, or CPU use).
	Busy bool
	// Since is when Busy last changed.
	Since time.Time
	// Dangling: it outlived its session (or the agent let go of it).
	Dangling bool
}

// Call is a shell tool call in flight: the main loop's (Owner "") or a sub-agent's (Owner
// is the sub-agent node's ID). The shell process running it nests under its owner.
type Call struct {
	Owner   string
	ID      string
	Command string
	At      time.Time
}

// AgentInfo describes a nested agent process from its own conversation.
type AgentInfo struct {
	Conversation string
	Title        string
	State        protocol.NodeState
	Label        string
}

// Input is what Build merges for one session.
type Input struct {
	// Reported are the nodes the agent itself reported: sub-agents and shells it started
	// (by tool call), in start order. A ParentID may name another reported node by its ID
	// or by its AgentTaskID (the agent's own id for it).
	Reported []protocol.ActivityNode
	// Calls are the shell tool calls in flight.
	Calls []Call
	// Procs are the session's processes (Walk, with the tracker's detail).
	Procs []Proc
	// Describe tells a nested agent process's conversation, when its store is read.
	Describe func(ProcRef) (AgentInfo, bool)
}

// callWindow bounds how far a shell's start may be from its call's for the call to claim
// it when their commands can't be compared (claude on Windows passes the command in an
// environment variable).
const (
	callEarly = 2 * time.Second
	callLate  = 15 * time.Second
)

// Build merges what the agent reported with what the process tree shows into one tree:
//
//   - a shell job the agent reported takes the process running its command (the same
//     command line, or the process's capped command a prefix of it, started no earlier
//     than the call), and the process's place in the tree;
//   - a shell directly under the agent that no job claims nests under the sub-agent whose
//     shell call it runs (same command, else the call in flight that started closest to
//     it), else under the session;
//   - every other process keeps its place from Walk.
//
// A node whose parent is not in the tree is held back (returned apart, never sent), with
// its own children. At most protocol.MaxNodes: finished leaves go first, then the newest
// leaves, so no node is ever cut from its parent.
func Build(in Input) (nodes, held []protocol.ActivityNode) {
	// The agent's own ids for its nodes, so a ParentID may name either.
	alias := map[string]string{}
	for _, n := range in.Reported {
		if n.AgentTaskID != "" {
			alias[n.AgentTaskID] = n.ID
		}
	}
	reported := slices.Clone(in.Reported)
	for i := range reported {
		if id, ok := alias[reported[i].ParentID]; ok {
			reported[i].ParentID = id
		}
		if reported[i].Source == "" {
			reported[i].Source = protocol.NodeSourceAgent
		}
	}
	procID := make(map[int]string, len(in.Procs))
	for _, p := range in.Procs {
		procID[p.PID] = protocol.ProcNodeID(p.PID, p.Start)
	}
	// A reported shell job takes its process.
	claimedBy := map[int]string{} // pid → the reported node that took it
	for i := range reported {
		j := &reported[i]
		if j.Kind != protocol.NodeShell || j.Finished() {
			continue
		}
		k := matchShell(*j, in.Procs, claimedBy)
		if k < 0 {
			continue
		}
		p := in.Procs[k]
		claimedBy[p.PID] = j.ID
		j.PID, j.ProcStartedAt, j.Dangling, j.Source = p.PID, p.Start.UTC(), p.Dangling, protocol.NodeSourceBoth
		j.Command = cmp.Or(j.Command, p.Command)
		st := protocol.NodeIdle
		if p.Busy {
			st = protocol.NodeRunning
		}
		if st != j.State {
			j.State, j.Since = st, p.Since.UTC()
		}
	}
	// Shells directly under the agent go to the sub-agent whose call runs them.
	owners := claimShells(in.Calls, in.Procs, claimedBy)
	reportedIDs := make(map[string]bool, len(reported))
	for _, n := range reported {
		reportedIDs[n.ID] = true
	}
	all := make([]protocol.ActivityNode, 0, len(reported)+len(in.Procs))
	all = append(all, reported...)
	for _, p := range in.Procs {
		if _, took := claimedBy[p.PID]; took {
			continue
		}
		n := protocol.ActivityNode{
			ID: procID[p.PID], Kind: p.Kind, Command: p.Command, PID: p.PID,
			StartedAt: p.Start.UTC(), ProcStartedAt: p.Start.UTC(), Since: p.Since.UTC(),
			Dangling: p.Dangling, Source: protocol.NodeSourceProcess, Agent: p.Agent,
		}
		if p.Start.IsZero() {
			n.StartedAt, n.ProcStartedAt = time.Time{}, time.Time{}
		}
		if p.Since.IsZero() {
			n.Since = time.Time{}
		}
		switch {
		case p.Parent == 0:
			if o := owners[p.PID]; o != "" && reportedIDs[o] {
				n.ParentID = o
			}
		case claimedBy[p.Parent] != "":
			n.ParentID = claimedBy[p.Parent]
		default:
			n.ParentID = procID[p.Parent]
		}
		switch p.Kind {
		case protocol.NodeShell:
			n.State = protocol.NodeIdle
			if p.Busy {
				n.State = protocol.NodeRunning
			}
		case protocol.NodeAgent:
			n.State = protocol.NodeRunning
			if in.Describe != nil {
				if info, ok := in.Describe(Ref(p.PID, p.Start)); ok {
					n.Title, n.Label, n.ConversationID = info.Title, info.Label, info.Conversation
					n.State = cmp.Or(info.State, n.State)
					n.HasOutput = info.Conversation != ""
				}
			}
		case protocol.NodeServer, protocol.NodeSubagent:
			n.State = protocol.NodeRunning
		}
		all = append(all, n)
	}
	nodes, held = keepRooted(all)
	return capNodes(nodes), held
}

// keepRooted splits nodes into those whose parent chain reaches the session and those
// that don't (held back), keeping their order. The first of two nodes with one ID wins.
func keepRooted(all []protocol.ActivityNode) (kept, held []protocol.ActivityNode) {
	byID := make(map[string]int, len(all))
	var uniq []protocol.ActivityNode
	for _, n := range all {
		if _, dup := byID[n.ID]; dup || n.ID == "" {
			continue
		}
		byID[n.ID] = len(uniq)
		uniq = append(uniq, n)
	}
	rooted := make([]int8, len(uniq)) // 0 unknown, 1 rooted, -1 not
	var resolve func(i, depth int) bool
	resolve = func(i, depth int) bool {
		if rooted[i] != 0 {
			return rooted[i] > 0
		}
		ok := false
		switch p := uniq[i].ParentID; {
		case p == "":
			ok = true
		case depth > len(uniq):
			ok = false // a cycle
		default:
			if j, found := byID[p]; found && j != i {
				ok = resolve(j, depth+1)
			}
		}
		if ok {
			rooted[i] = 1
		} else {
			rooted[i] = -1
		}
		return ok
	}
	for i := range uniq {
		if resolve(i, 0) {
			kept = append(kept, uniq[i])
		} else {
			held = append(held, uniq[i])
		}
	}
	return kept, held
}

// capNodes drops leaves until at most protocol.MaxNodes remain: finished ones first (the
// earliest ended), then the newest.
func capNodes(nodes []protocol.ActivityNode) []protocol.ActivityNode {
	for len(nodes) > protocol.MaxNodes {
		parents := map[string]bool{}
		for _, n := range nodes {
			parents[n.ParentID] = true
		}
		drop := -1
		for i, n := range nodes {
			if parents[n.ID] || !n.Finished() {
				continue
			}
			if drop < 0 || n.EndedAt.Before(nodes[drop].EndedAt) {
				drop = i
			}
		}
		if drop < 0 {
			for i := len(nodes) - 1; i >= 0; i-- {
				if !parents[nodes[i].ID] {
					drop = i
					break
				}
			}
		}
		if drop < 0 {
			return nodes[:protocol.MaxNodes] // unreachable: a finite tree has a leaf
		}
		nodes = append(nodes[:drop:drop], nodes[drop+1:]...)
	}
	return nodes
}

// matchShell finds the unclaimed shell directly under the agent running j: the process
// the agent named (j.PID), else the one running j's command, the oldest that started no
// earlier than the job (less a second of clock skew).
func matchShell(j protocol.ActivityNode, procs []Proc, claimed map[int]string) int {
	if j.PID > 0 {
		for i, p := range procs {
			if _, took := claimed[p.PID]; !took && p.PID == j.PID && p.Kind == protocol.NodeShell {
				return i
			}
		}
	}
	want := wantCommand(j.Command)
	if want.plain == "" {
		return -1
	}
	best := -1
	for i, p := range procs {
		if _, took := claimed[p.PID]; took || p.Kind != protocol.NodeShell || p.Parent != 0 || !want.matches(p.Command) {
			continue
		}
		if !j.StartedAt.IsZero() && !p.Start.IsZero() && p.Start.Before(j.StartedAt.Add(-time.Second)) {
			continue // older than the call: another run of the same command
		}
		if best < 0 || p.Start.Before(procs[best].Start) {
			best = i
		}
	}
	return best
}

// claimShells pairs the shells directly under the agent with the calls in flight: by
// command first, then by the closest start within the window. Each call runs at most one
// shell. It returns the owner of each claimed shell's call by pid ("" for the main loop).
func claimShells(calls []Call, procs []Proc, taken map[int]string) map[int]string {
	out := map[int]string{}
	if len(calls) == 0 {
		return out
	}
	free := func(p Proc) bool {
		_, took := taken[p.PID]
		_, owned := out[p.PID]
		return !took && !owned && p.Kind == protocol.NodeShell && p.Parent == 0 && !p.Orphan
	}
	used := make([]bool, len(calls))
	for ci, c := range calls {
		want := wantCommand(c.Command)
		if want.plain == "" {
			continue
		}
		for _, p := range procs {
			if free(p) && want.matches(p.Command) && inWindow(c.At, p.Start) {
				out[p.PID], used[ci] = c.Owner, true
				break
			}
		}
	}
	type pair struct {
		call, proc int
		d          time.Duration
	}
	var pairs []pair
	for ci, c := range calls {
		if used[ci] || c.At.IsZero() {
			continue
		}
		for pi, p := range procs {
			if free(p) && !p.Start.IsZero() && inWindow(c.At, p.Start) {
				pairs = append(pairs, pair{ci, pi, absDur(p.Start.Sub(c.At))})
			}
		}
	}
	slices.SortStableFunc(pairs, func(a, b pair) int { return cmp.Compare(a.d, b.d) })
	for _, pr := range pairs {
		p := procs[pr.proc]
		if used[pr.call] || !free(p) {
			continue
		}
		out[p.PID], used[pr.call] = calls[pr.call].Owner, true
	}
	return out
}

func inWindow(call, start time.Time) bool {
	if call.IsZero() || start.IsZero() {
		return true
	}
	return !start.Before(call.Add(-callEarly)) && !start.After(call.Add(callLate))
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func normCommand(s string) string { return strings.Join(strings.Fields(s), " ") }

// commandWant is a call's command as a process's may read: as written, and redacted
// (the shell tracker redacts process command lines; a call's command may not be).
type commandWant struct{ plain, redacted string }

func wantCommand(cmd string) commandWant {
	plain := normCommand(cmd)
	return commandWant{plain: plain, redacted: normCommand(shellint.Redact(plain))}
}

func (w commandWant) matches(procCommand string) bool {
	got := normCommand(procCommand)
	return sameCommand(w.plain, got) || (w.redacted != w.plain && sameCommand(w.redacted, got))
}

// sameCommand: equal, or got is want cut short ("…" at the end, as the tracker caps it).
func sameCommand(want, got string) bool {
	if got == "" {
		return false
	}
	if want == got {
		return true
	}
	if cut, ok := strings.CutSuffix(got, "…"); ok && utf8.RuneCountInString(cut) >= 20 {
		return strings.HasPrefix(want, cut)
	}
	return false
}

// ErrTree is wrapped by Check's errors.
var ErrTree = errors.New("ownership tree broken")

// Check reports whether nodes form a tree hanging under the session: every ID once, every
// ParentID "" or another node's ID, no cycle. It is the invariant every sent tree keeps.
func Check(nodes []protocol.ActivityNode) error {
	byID := make(map[string]protocol.ActivityNode, len(nodes))
	for _, n := range nodes {
		if n.ID == "" {
			return fmt.Errorf("%w: a node has no id", ErrTree)
		}
		if _, dup := byID[n.ID]; dup {
			return fmt.Errorf("%w: node %s appears twice", ErrTree, n.ID)
		}
		byID[n.ID] = n
	}
	for _, n := range nodes {
		seen := map[string]bool{n.ID: true}
		for p := n.ParentID; p != ""; p = byID[p].ParentID {
			if _, ok := byID[p]; !ok {
				return fmt.Errorf("%w: node %s hangs under %s, which is not in the tree", ErrTree, n.ID, p)
			}
			if seen[p] {
				return fmt.Errorf("%w: node %s is in a cycle", ErrTree, n.ID)
			}
			seen[p] = true
		}
	}
	return nil
}

// Holdback remembers nodes held back for want of their parent, so one whose parent never
// comes is reported once as overdue (an error to log) instead of being shown at the top.
type Holdback struct {
	first  map[string]time.Time
	logged map[string]bool
}

// HoldFor is how long a node may wait for its parent before it is overdue.
const HoldFor = 5 * time.Second

// Note records this pass's held nodes of session key and returns those held longer
// than HoldFor that were not returned before.
func (h *Holdback) Note(key string, held []protocol.ActivityNode, now time.Time) []protocol.ActivityNode {
	if h.first == nil {
		h.first, h.logged = map[string]time.Time{}, map[string]bool{}
	}
	prefix := key + "\x00"
	still := map[string]bool{}
	var overdue []protocol.ActivityNode
	for _, n := range held {
		k := prefix + n.ID
		still[k] = true
		at, ok := h.first[k]
		if !ok {
			h.first[k] = now
			continue
		}
		if now.Sub(at) >= HoldFor && !h.logged[k] {
			h.logged[k] = true
			overdue = append(overdue, n)
		}
	}
	for k := range h.first {
		if strings.HasPrefix(k, prefix) && !still[k] {
			delete(h.first, k)
			delete(h.logged, k)
		}
	}
	return overdue
}

// Forget drops session key's held nodes.
func (h *Holdback) Forget(key string) {
	prefix := key + "\x00"
	for k := range h.first {
		if strings.HasPrefix(k, prefix) {
			delete(h.first, k)
			delete(h.logged, k)
		}
	}
}
