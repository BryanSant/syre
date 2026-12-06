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
	argvOf := func(pid int) func() []string { return func() []string { return t.Argv(pid) } }
	type item struct {
		pid   int    // the process whose children are looked at
		owner int    // the node they hang under (0: root)
		agent string // the owning agent's CLI
		top   bool   // pid is the owning agent process itself
	}
	var out []ProcNode
	seen := map[int]bool{root: true}
	markSubtree := func(pid int) {
		stack := []int{pid}
		for len(stack) > 0 {
			p := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			seen[p] = true
			for _, c := range t.Children(p) {
				if !seen[c] {
					stack = append(stack, c)
				}
			}
		}
	}
	queue := []item{{pid: root, agent: AgentOf(t.Name(root), argvOf(root)), top: true}}
	addAgent := func(pid, owner int, agent string) {
		n := ProcNode{PID: pid, Parent: owner, Kind: protocol.NodeAgent, Agent: agent}
		if isRoot != nil && isRoot(pid) {
			n.Link = true
			out = append(out, n)
			markSubtree(pid)
			return
		}
		out = append(out, n)
		queue = append(queue, item{pid: pid, owner: pid, agent: agent, top: true})
	}
	// agentsUnder finds the agent CLIs in a shell's subtree: nodes under the shell.
	agentsUnder := func(shell int) {
		stack := t.Children(shell)
		for len(stack) > 0 {
			p := stack[0]
			stack = stack[1:]
			if seen[p] {
				continue
			}
			seen[p] = true
			if agent := AgentOf(t.Name(p), argvOf(p)); agent != "" {
				addAgent(p, shell, agent)
				continue
			}
			stack = append(stack, t.Children(p)...)
		}
	}
	var walkChildren func(it item)
	drain := func() {
		for len(queue) > 0 {
			it := queue[0]
			queue = queue[1:]
			walkChildren(it)
		}
	}
	walkChildren = func(it item) {
		for _, c := range t.Children(it.pid) {
			if seen[c] {
				continue
			}
			seen[c] = true
			name := t.Name(c)
			if agent := AgentOf(name, argvOf(c)); agent != "" {
				if it.top && agent == it.agent {
					// The agent's own helper (its sandbox, a worker): looked through.
					queue = append(queue, item{pid: c, owner: it.owner, agent: it.agent})
					continue
				}
				addAgent(c, it.owner, agent)
				continue
			}
			if IsShell(name) {
				argv := t.Argv(c)
				switch {
				case agentPlumbing(argv):
					// grok's supervisor script: its watcher subshells are plumbing too; the
					// agent host's process under it is searched.
					for _, gc := range t.Children(c) {
						if IsShell(t.Name(gc)) {
							markSubtree(gc)
						}
					}
					queue = append(queue, item{pid: c, owner: it.owner, agent: it.agent})
				case IsServerArgv(argv):
					out = append(out, ProcNode{PID: c, Parent: it.owner, Kind: protocol.NodeServer})
					agentsUnder(c)
				default:
					out = append(out, ProcNode{PID: c, Parent: it.owner, Kind: protocol.NodeShell})
					agentsUnder(c)
				}
				continue
			}
			if IsServerArgv(t.Argv(c)) {
				out = append(out, ProcNode{PID: c, Parent: it.owner, Kind: protocol.NodeServer})
				agentsUnder(c)
				continue
			}
			queue = append(queue, item{pid: c, owner: it.owner, agent: it.agent})
		}
	}
	drain()
	group := t.Group(root)
	inGroup := make(map[int]bool, len(group))
	for _, pid := range group {
		inGroup[pid] = true
	}
	for _, pid := range group {
		if seen[pid] || inGroup[t.Parent(pid)] {
			continue // walked already, or reached from its orphaned parent
		}
		out = append(out, ProcNode{PID: pid, Kind: protocol.NodeShell, Orphan: true})
		agentsUnder(pid)
	}
	drain() // the agents found under orphans
	return out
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
