package ownership

import "github.com/BryanSant/syre/internal/protocol"

// Tree is one process-table snapshot as Walk reads it.
type Tree interface {
	// Children lists pid's live children, oldest pid first, without zombies and without
	// stale parent links (a child that started before its parent: the parent's pid was
	// reused).
	Children(pid int) []int
	// Name is pid's executable name ("bash", "cmd.exe").
	Name(pid int) string
	// Argv is pid's command line (nil when unknown).
	Argv(pid int) []string
	// Parent is pid's parent pid (0 when unknown).
	Parent(pid int) int
	// Group lists the live members of root's process group when root leads one (nil
	// where the OS has no process groups).
	Group(root int) []int
}

// ProcNode is one process Walk makes a node of.
type ProcNode struct {
	PID int
	// Parent is the PID of the node it hangs under, 0 for the walk's root.
	Parent int
	// Kind is protocol.NodeShell, NodeServer or NodeAgent.
	Kind protocol.NodeKind
	// Agent names a NodeAgent's CLI.
	Agent string
	// Link: a nested agent that is the root of a session of its own (Walk's isRoot): its
	// subtree is that session's, not walked here.
	Link bool
	// Orphan: a member of the root's process group whose parent left (a background job
	// whose shell exited), counted as a shell.
	Orphan bool
}

// Walk lists the nodes under root, the session's agent process. Walking down from it:
//
//   - an agent CLI is an agent node; its own subtree hangs under it (a direct child
//     running the same agent is its helper and is looked through);
//   - the first shell on each path is a shell node, and its subtree belongs to it, except
//     agent CLIs in it, which are nodes under the shell;
//   - a shell or process running an MCP or language server is a server node;
//   - anything else is looked through.
//
// isRoot reports a nested agent that is a session root of its own: it is a link node and
// its subtree is not walked (nil: none). Members of root's process group that lost their
// parent are shell nodes too, since nothing else would show them. Every process appears
// at most once.
func Walk(t Tree, root int, isRoot func(pid int) bool) []ProcNode {
	w := &walker{t: t, isRoot: isRoot, seen: map[int]bool{root: true}}
	w.queue = []walkItem{{pid: root, agent: AgentOf(t.Name(root), w.argvOf(root)), top: true}}
	w.drain()
	w.orphans(root)
	w.drain() // the agents found under orphans
	return w.out
}

// walkItem is a process whose children Walk is yet to look at.
type walkItem struct {
	pid   int    // the process whose children are looked at
	owner int    // the node they hang under (0: root)
	agent string // the owning agent's CLI
	top   bool   // pid is the owning agent process itself
}

// walker is one Walk: the nodes listed so far, the processes seen and the queue of
// processes whose children are still to be looked at.
type walker struct {
	t      Tree
	isRoot func(pid int) bool
	out    []ProcNode
	seen   map[int]bool
	queue  []walkItem
}

// argvOf returns a function reading pid's command line when asked.
func (w *walker) argvOf(pid int) func() []string {
	return func() []string { return w.t.Argv(pid) }
}

// markSubtree marks pid and every process under it seen.
func (w *walker) markSubtree(pid int) {
	stack := []int{pid}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		w.seen[p] = true
		for _, c := range w.t.Children(p) {
			if !w.seen[c] {
				stack = append(stack, c)
			}
		}
	}
}

// addAgent lists an agent node under owner: a link (its subtree marked seen) when it is
// a session root, else one whose children are queued.
func (w *walker) addAgent(pid, owner int, agent string) {
	n := ProcNode{PID: pid, Parent: owner, Kind: protocol.NodeAgent, Agent: agent}
	if w.isRoot != nil && w.isRoot(pid) {
		n.Link = true
		w.out = append(w.out, n)
		w.markSubtree(pid)
		return
	}
	w.out = append(w.out, n)
	w.queue = append(w.queue, walkItem{pid: pid, owner: pid, agent: agent, top: true})
}

// agentsUnder finds the agent CLIs in a shell's subtree: nodes under the shell.
func (w *walker) agentsUnder(shell int) {
	stack := w.t.Children(shell)
	for len(stack) > 0 {
		p := stack[0]
		stack = stack[1:]
		if w.seen[p] {
			continue
		}
		w.seen[p] = true
		if agent := AgentOf(w.t.Name(p), w.argvOf(p)); agent != "" {
			w.addAgent(p, shell, agent)
			continue
		}
		stack = append(stack, w.t.Children(p)...)
	}
}

// drain looks at the children of every queued process, in order, until none is left.
func (w *walker) drain() {
	for len(w.queue) > 0 {
		it := w.queue[0]
		w.queue = w.queue[1:]
		w.walkChildren(it)
	}
}

// walkChildren makes a node of, or queues, each unseen child of it.pid.
func (w *walker) walkChildren(it walkItem) {
	t := w.t
	for _, c := range t.Children(it.pid) {
		if w.seen[c] {
			continue
		}
		w.seen[c] = true
		name := t.Name(c)
		if agent := AgentOf(name, w.argvOf(c)); agent != "" {
			if it.top && agent == it.agent {
				// The agent's own helper (its sandbox, a worker): looked through.
				w.queue = append(w.queue, walkItem{pid: c, owner: it.owner, agent: it.agent})
				continue
			}
			w.addAgent(c, it.owner, agent)
			continue
		}
		if IsShell(name) {
			w.shellChild(it, c)
			continue
		}
		if IsServerArgv(t.Argv(c)) {
			w.out = append(w.out, ProcNode{PID: c, Parent: it.owner, Kind: protocol.NodeServer})
			w.agentsUnder(c)
			continue
		}
		w.queue = append(w.queue, walkItem{pid: c, owner: it.owner, agent: it.agent})
	}
}

// shellChild handles a shell child c of it.pid: agent plumbing is looked through, a
// shell running a server is a server node, any other is a shell node.
func (w *walker) shellChild(it walkItem, c int) {
	t := w.t
	argv := t.Argv(c)
	switch {
	case agentPlumbing(argv):
		// grok's supervisor script: its watcher subshells are plumbing too; the
		// agent host's process under it is searched.
		for _, gc := range t.Children(c) {
			if IsShell(t.Name(gc)) {
				w.markSubtree(gc)
			}
		}
		w.queue = append(w.queue, walkItem{pid: c, owner: it.owner, agent: it.agent})
	case IsServerArgv(argv):
		w.out = append(w.out, ProcNode{PID: c, Parent: it.owner, Kind: protocol.NodeServer})
		w.agentsUnder(c)
	default:
		w.out = append(w.out, ProcNode{PID: c, Parent: it.owner, Kind: protocol.NodeShell})
		w.agentsUnder(c)
	}
}

// orphans lists the members of root's process group that lost their parent as shell
// nodes, finding the agents under each.
func (w *walker) orphans(root int) {
	group := w.t.Group(root)
	inGroup := make(map[int]bool, len(group))
	for _, pid := range group {
		inGroup[pid] = true
	}
	for _, pid := range group {
		if w.seen[pid] || inGroup[w.t.Parent(pid)] {
			continue // walked already, or reached from its orphaned parent
		}
		w.out = append(w.out, ProcNode{PID: pid, Kind: protocol.NodeShell, Orphan: true})
		w.agentsUnder(pid)
	}
}

// agentPlumbing reports a shell an agent runs as its own machinery, not a command: grok
// 2.0 starts its agent host under a /bin/sh -c supervisor script ($0
// "grok-agent-host-supervisor").
func agentPlumbing(argv []string) bool {
	for _, a := range argv {
		if a == "grok-agent-host-supervisor" {
			return true
		}
	}
	return false
}
