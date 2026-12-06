package ownership

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// world is a machine whose agents start, nest, /clear, resume, start sub-agents and
// shells, and exit, with pids reused. Each step is resolved the way syred does and
// checked against what the process table says must be true.
type world struct {
	rng   *rand.Rand
	tree  fakeTree
	next  int
	now   time.Time
	dead  []int
	holds map[int]string // agent pid → the conversation it holds
	convs map[string]*worldConv
	nConv int
	// subs are the sub-agents each conversation reported.
	subs map[string][]protocol.ActivityNode
}

type worldConv struct {
	content bool
	at      time.Time
}

var agentNames = []string{"claude", "agy", "codex", "grok", "copilot"}

func newWorld(seed uint64) *world {
	w := &world{
		rng:   rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		tree:  fakeTree{},
		next:  100,
		now:   time.Unix(1_800_000_000, 0),
		holds: map[int]string{},
		convs: map[string]*worldConv{},
		subs:  map[string][]protocol.ActivityNode{},
	}
	w.tree[1] = fakeProc{PID: 1, Start: w.now.Add(-time.Hour), Name: "terminal"}
	return w
}

func (w *world) pid() int {
	if len(w.dead) > 0 && w.rng.IntN(3) == 0 {
		i := w.rng.IntN(len(w.dead))
		p := w.dead[i]
		w.dead = slices.Delete(w.dead, i, i+1)
		return p // a reused pid: a new process
	}
	w.next++
	return w.next
}

func (w *world) newConv(content bool) string {
	w.nConv++
	id := "conv-" + strconv.Itoa(w.nConv)
	w.convs[id] = &worldConv{content: content, at: w.now}
	return id
}

func (w *world) spawn(ppid int, name string, argv ...string) int {
	p := w.pid()
	w.tree[p] = fakeProc{PID: p, PPID: ppid, Start: w.now, Name: name, Argv: append([]string{name}, argv...)}
	if w.isAgent(p) {
		w.holds[p] = w.newConv(w.rng.IntN(2) == 0)
	}
	return p
}

func (w *world) live() []int {
	var out []int
	for pid := range w.tree {
		if pid != 1 {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

func (w *world) agents() []int {
	var out []int
	for _, pid := range w.live() {
		if w.isAgent(pid) {
			out = append(out, pid)
		}
	}
	return out
}

// isAgent reports an agent process: an agent CLI that is not the helper of its parent
// running the same agent (its sandbox, a worker), which is part of that agent.
func (w *world) isAgent(pid int) bool {
	agent := w.agentOf(pid)
	if agent == "" {
		return false
	}
	p := w.tree[pid]
	if par, ok := w.tree[p.PPID]; ok && !p.Start.Before(par.Start) && w.agentOf(par.PID) == agent && w.isAgent(par.PID) {
		return false
	}
	return true
}

func (w *world) agentOf(pid int) string {
	p := w.tree[pid]
	return AgentOf(p.Name, func() []string { return p.Argv })
}

func (w *world) pick(list []int) (int, bool) {
	if len(list) == 0 {
		return 0, false
	}
	return list[w.rng.IntN(len(list))], true
}

// step does one random thing.
func (w *world) step() {
	w.now = w.now.Add(time.Duration(1+w.rng.IntN(20)) * time.Second)
	switch w.rng.IntN(10) {
	case 0: // a user starts an agent
		w.spawn(1, agentNames[w.rng.IntN(len(agentNames))])
	case 1: // a prompt
		if a, ok := w.pick(w.agents()); ok {
			if c := w.holds[a]; c != "" {
				w.convs[c].content, w.convs[c].at = true, w.now
			}
		}
	case 2: // /clear: a new, empty conversation
		if a, ok := w.pick(w.agents()); ok {
			w.holds[a] = w.newConv(false)
		}
	case 3: // /resume an older conversation nobody holds
		if a, ok := w.pick(w.agents()); ok {
			var free []string
			held := map[string]bool{}
			for _, c := range w.holds {
				held[c] = true
			}
			for id := range w.convs {
				if !held[id] {
					free = append(free, id)
				}
			}
			slices.Sort(free)
			if len(free) > 0 {
				c := free[w.rng.IntN(len(free))]
				w.holds[a] = c
				w.convs[c].at = w.now
			}
		}
	case 4, 5: // something starts under a process
		parent, ok := w.pick(w.live())
		if !ok {
			return
		}
		switch w.rng.IntN(5) {
		case 0:
			w.spawn(parent, "bash", "-c", "go test ./...")
		case 1:
			w.spawn(parent, "cmd.exe", "/d", "/s", "/c", "npx ^@playwright/mcp@latest^")
		case 2:
			w.spawn(parent, "node", "helper.js")
		case 3:
			w.spawn(parent, agentNames[w.rng.IntN(len(agentNames))], "-p", "hi")
		case 4:
			w.spawn(parent, "sleep", "300")
		}
	case 6, 7: // something exits; its children keep their (now stale) parent pid
		if p, ok := w.pick(w.live()); ok {
			delete(w.tree, p)
			delete(w.holds, p)
			w.dead = append(w.dead, p)
		}
	case 8: // a sub-agent starts, under the session, another sub-agent, or one never seen
		if a, ok := w.pick(w.agents()); ok {
			c := w.holds[a]
			subs := w.subs[c]
			n := protocol.ActivityNode{ID: fmt.Sprintf("tool-%s-%d", c, len(subs)), Kind: protocol.NodeSubagent,
				AgentTaskID: fmt.Sprintf("agent-%s-%d", c, len(subs)), State: protocol.NodeThinking, StartedAt: w.now}
			switch r := w.rng.IntN(4); {
			case r == 0 && len(subs) > 0:
				n.ParentID = subs[w.rng.IntN(len(subs))].AgentTaskID
			case r == 1:
				n.ParentID = "agent-never-seen"
			}
			w.subs[c] = append(subs, n)
		}
	case 9: // nothing new
	}
}

func (w *world) dump() string {
	var b []byte
	for _, pid := range w.live() {
		p := w.tree[pid]
		b = fmt.Appendf(b, "%d ppid=%d start=%d %s %q holds=%q\n", p.PID, p.PPID, p.Start.Unix()-1_800_000_000, p.Name, p.Argv, w.holds[pid])
	}
	return string(b)
}

// ancestorsOf walks valid parent links (a parent that started no later than its child).
func (w *world) ancestorsOf(pid int) []int {
	var out []int
	cur := w.tree[pid]
	for range 64 {
		par, ok := w.tree[cur.PPID]
		if !ok || cur.PPID == cur.PID || cur.Start.Before(par.Start) {
			break
		}
		out = append(out, par.PID)
		cur = par
	}
	return out
}

// topAgent is pid's topmost agent ancestor (0: none: pid is a root agent).
func (w *world) topAgent(pid int) int {
	top := 0
	for _, a := range w.ancestorsOf(pid) {
		if w.isAgent(a) {
			top = a
		}
	}
	return top
}

func TestPropertyOwnership(t *testing.T) {
	seeds := 300
	if testing.Short() {
		seeds = 40
	}
	if n, err := strconv.Atoi(os.Getenv("OWNERSHIP_SEEDS")); err == nil && n > 0 {
		seeds = n // a longer run: OWNERSHIP_SEEDS=20000 go test -run Property
	}
	for seed := range uint64(seeds) {
		w := newWorld(seed)
		rows := NewRows()
		keyOf := map[ProcRef]string{}
		for step := range 60 {
			w.step()
			if t.Failed() {
				return
			}
			checkWorld(t, fmt.Sprintf("seed %d step %d", seed, step), w, rows, keyOf)
		}
	}
}

func checkWorld(t *testing.T, at string, w *world, r *Rows, keyOf map[ProcRef]string) {
	t.Helper()
	ref := func(pid int) ProcRef { return Ref(pid, w.tree[pid].Start) }
	var alive []ProcRef
	for _, a := range w.agents() {
		alive = append(alive, ref(a))
	}
	holder := map[string]int{}
	for pid, c := range w.holds {
		holder[c] = pid
	}
	var convs []Conv
	for id, c := range w.convs {
		cv := Conv{ID: id, Content: c.content, At: c.at}
		if pid, ok := holder[id]; ok {
			cv.Live, cv.Holder = true, ref(pid)
			if top := w.topAgent(pid); top != 0 {
				cv.Root = ref(top)
			}
		}
		convs = append(convs, cv)
	}
	got, place := r.Resolve(alive, convs)

	// The only rows are root agent processes holding a conversation, each once, keyed
	// the same for its whole life.
	wantRoots := map[ProcRef]bool{}
	for _, a := range w.agents() {
		if w.topAgent(a) == 0 && w.holds[a] != "" {
			wantRoots[ref(a)] = true
		}
	}
	gotRoots := map[ProcRef]bool{}
	inRow := map[string]string{}
	for _, row := range got {
		if !row.Proc.Known() {
			t.Fatalf("%s: a row without a process: %+v", at, row)
		}
		if gotRoots[row.Proc] {
			t.Fatalf("%s: process %v is two rows", at, row.Proc)
		}
		gotRoots[row.Proc] = true
		if !wantRoots[row.Proc] {
			t.Fatalf("%s: row %+v is not a root agent process", at, row)
		}
		if k, ok := keyOf[row.Proc]; ok && k != row.Key {
			t.Fatalf("%s: process %v changed rows %s → %s", at, row.Proc, k, row.Key)
		}
		keyOf[row.Proc] = row.Key
		for _, c := range row.Convs {
			if other, dup := inRow[c]; dup {
				t.Fatalf("%s: conversation %s in rows %s and %s", at, c, other, row.Key)
			}
			inRow[c] = row.Key
		}
		if !slices.Contains(row.Convs, row.Current) {
			t.Fatalf("%s: row %s shows %s, not one of its own", at, row.Key, row.Current)
		}
	}
	for p := range wantRoots {
		if !gotRoots[p] {
			t.Fatalf("%s: root agent process %v has no row", at, p)
		}
	}
	rowByKey := map[string]Row{}
	for _, row := range got {
		rowByKey[row.Key] = row
	}
	// Every conversation is placed once, where its holder says.
	for _, c := range convs {
		p, ok := place[c.ID]
		if !ok {
			t.Fatalf("%s: conversation %s not placed", at, c.ID)
		}
		switch {
		case c.Live && c.Root.Known():
			if p.Role != RoleNested {
				t.Fatalf("%s: nested agent's conversation %s placed %+v", at, c.ID, p)
			}
		case c.Live:
			row := rowByKey[p.Row]
			if p.Role != RoleCurrent || row.Proc != c.Holder || row.Current != c.ID {
				t.Fatalf("%s: held conversation %s placed %+v (row %+v)", at, c.ID, p, row)
			}
		default:
			switch p.Role {
			case RoleHistory:
				if !slices.Contains(rowByKey[p.Row].Convs, c.ID) {
					t.Fatalf("%s: %s history of %s, which doesn't list it\nrows %+v\n%s", at, c.ID, p.Row, got, w.dump())
				}
			case RoleNone:
			case RoleCurrent, RoleNested:
				t.Fatalf("%s: conversation %s nobody holds placed %+v", at, c.ID, p)
			}
		}
	}
	// Every agent process is a row, or a node in exactly one row's tree, or (under a root
	// with no conversation yet) nowhere; never two of them. No process is in two trees.
	where := map[int]string{}
	for _, row := range got {
		where[row.Proc.PID] = "row " + row.Key
	}
	isRoot := func(pid int) bool { return gotRoots[ref(pid)] }
	for _, row := range got {
		nodes := Walk(w.tree, row.Proc.PID, isRoot)
		var procs []Proc
		for _, n := range nodes {
			if prev, dup := where[n.PID]; dup {
				t.Fatalf("%s: process %d in %s and in row %s's tree", at, n.PID, prev, row.Key)
			}
			where[n.PID] = "tree " + row.Key
			if n.Kind == protocol.NodeAgent && !w.isAgent(n.PID) {
				t.Fatalf("%s: %d is no agent", at, n.PID)
			}
			if n.Kind == protocol.NodeAgent && w.topAgent(n.PID) != row.Proc.PID {
				t.Fatalf("%s: agent %d in row %s's tree, its root is %d", at, n.PID, row.Key, w.topAgent(n.PID))
			}
			procs = append(procs, Proc{ProcNode: n, Start: w.tree[n.PID].Start})
		}
		built, held := Build(Input{Reported: w.subs[row.Current], Procs: procs})
		if err := Check(built); err != nil {
			t.Fatalf("%s: row %s: %v", at, row.Key, err)
		}
		for _, h := range held {
			if !heldRightly(h, w.subs[row.Current]) {
				t.Fatalf("%s: row %s held %+v, whose parent is known", at, row.Key, h)
			}
		}
		if want := min(protocol.MaxNodes, len(w.subs[row.Current])+len(procs)-len(held)); len(built) != want {
			t.Fatalf("%s: row %s: %d nodes, want %d", at, row.Key, len(built), want)
		}
	}
	for _, a := range w.agents() {
		top := w.topAgent(a)
		if top == 0 {
			continue
		}
		if gotRoots[ref(top)] {
			if where[a] != "tree "+keyOf[ref(top)] {
				t.Fatalf("%s: nested agent %d (root %d) is %q\n%s", at, a, top, where[a], w.dump())
			}
		} else if where[a] != "" {
			t.Fatalf("%s: nested agent %d under a root with no row is %q", at, a, where[a])
		}
	}
}

// heldRightly: a held sub-agent's parent chain leads to an id no reported node has.
func heldRightly(n protocol.ActivityNode, reported []protocol.ActivityNode) bool {
	byAlias := map[string]protocol.ActivityNode{}
	for _, r := range reported {
		byAlias[r.ID], byAlias[r.AgentTaskID] = r, r
	}
	for range len(reported) + 1 {
		if n.ParentID == "" {
			return false
		}
		p, ok := byAlias[n.ParentID]
		if !ok {
			return true
		}
		n = p
	}
	return true // a cycle
}
