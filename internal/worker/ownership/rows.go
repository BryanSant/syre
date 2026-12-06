package ownership

import (
	"slices"
	"strconv"
	"time"
)

// ProcRef identifies a process across snapshots: its pid and start time (unix ms; 0 when
// the OS didn't say). A reused pid is another process.
type ProcRef struct {
	PID   int
	Start int64
}

// Ref is the ProcRef of pid started at start.
func Ref(pid int, start time.Time) ProcRef {
	r := ProcRef{PID: pid}
	if !start.IsZero() {
		r.Start = start.UnixMilli()
	}
	return r
}

// Known reports whether r names a process.
func (r ProcRef) Known() bool { return r.PID > 0 }

// Conv is one conversation in an agent's store as syred sees it in one pass.
type Conv struct {
	// ID is the conversation's (session's) id in the agent's store.
	ID string
	// Live: a running agent process holds it. Holder is that process when known.
	Live   bool
	Holder ProcRef
	// Nested: Holder has another agent process among its ancestors, so it is not a row of
	// its own but a node of the root's tree. Root is that topmost agent process.
	Root ProcRef
	// At is its latest write; Content says it has a prompt or a step (a placeholder that
	// /clear or a launch opened has none).
	At      time.Time
	Content bool
}

// Role says where a conversation belongs after a pass.
type Role int

const (
	// RoleNone: it is no row's (an old file no seen process held, or its row ended).
	RoleNone Role = iota
	// RoleCurrent: the conversation its row shows now.
	RoleCurrent
	// RoleHistory: an earlier conversation of a live row.
	RoleHistory
	// RoleNested: a nested agent's; shown as an agent node in its root's tree.
	RoleNested
)

// Place is where one conversation belongs.
type Place struct {
	Role Role
	// Row is the key of the row it belongs to (RoleCurrent, RoleHistory).
	Row string
}

// Row is one live row: a root agent process (or a live conversation whose process isn't
// known: a row of its own, keyed by it).
type Row struct {
	// Key is the row's stable id for its whole life: the first conversation its process
	// was seen holding (the hub's external id).
	Key  string
	Proc ProcRef
	// Current is the conversation the row shows; Convs every conversation the process
	// held, oldest first (Current included).
	Current string
	Convs   []string
	// Title is the conversation the row is titled by: the latest one with content.
	Title string
}

// Rows keeps which row each conversation belongs to across passes. Not safe for
// concurrent use.
type Rows struct {
	procs map[ProcRef]*procRow
	// owner is the row a conversation last belonged to (kept after its process let go:
	// it is that row's history).
	owner map[string]string
	// content remembers conversations seen with content, for titles.
	content map[string]time.Time
}

type procRow struct {
	key     string
	current string
	convs   []string
}

// NewRows returns an empty resolver.
func NewRows() *Rows {
	return &Rows{procs: map[ProcRef]*procRow{}, owner: map[string]string{}, content: map[string]time.Time{}}
}

// maxOwners bounds the conversations remembered as some row's history.
const maxOwners = 4096

// Resolve places every conversation of one pass. alive lists the agent processes running
// now; a row whose process is not among them has ended. It returns the live rows, by key
// order, and where each conversation belongs.
func (r *Rows) Resolve(alive []ProcRef, convs []Conv) ([]Row, map[string]Place) {
	running := make(map[ProcRef]bool, len(alive))
	for _, p := range alive {
		running[p] = true
	}
	for ref, pr := range r.procs {
		if !running[ref] {
			// The row ended: its conversations are no row's (a later row may reuse its key).
			delete(r.procs, ref)
			for _, c := range pr.convs {
				if r.owner[c] == pr.key {
					delete(r.owner, c)
				}
			}
		}
	}
	for _, c := range convs {
		if c.Content {
			if at, ok := r.content[c.ID]; !ok || c.At.After(at) {
				r.content[c.ID] = c.At
			}
		}
	}
	place := make(map[string]Place, len(convs))
	// Rows of root processes: the conversation each holds now, the newest if several.
	sorted := slices.Clone(convs)
	slices.SortStableFunc(sorted, func(a, b Conv) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	used := map[string]bool{}
	for _, pr := range r.procs {
		used[pr.key] = true
	}
	for _, c := range sorted {
		if !c.Live || !c.Holder.Known() {
			continue
		}
		if c.Root.Known() {
			place[c.ID] = Place{Role: RoleNested}
			continue
		}
		pr := r.procs[c.Holder]
		if pr == nil {
			if !running[c.Holder] {
				continue // the process is already gone: not a row
			}
			pr = &procRow{key: r.newKey(c.ID, c.Holder, used)}
			used[pr.key] = true
			r.procs[c.Holder] = pr
		}
		if pr.current != "" && pr.current != c.ID {
			// It held another one before (/clear, /resume): that one is its history now.
			place[pr.current] = Place{Role: RoleHistory, Row: pr.key}
		}
		pr.current = c.ID
		if !slices.Contains(pr.convs, c.ID) {
			pr.convs = append(pr.convs, c.ID)
			// Taken over from another row (a resume in another process): it is this
			// row's now, no longer that one's history.
			for ref, other := range r.procs {
				if ref != c.Holder {
					other.convs = slices.DeleteFunc(other.convs, func(id string) bool { return id == c.ID && id != other.current })
				}
			}
		}
		r.setOwner(c.ID, pr.key)
		place[c.ID] = Place{Role: RoleCurrent, Row: pr.key}
	}
	byKey := make(map[string]*procRow, len(r.procs))
	refOf := make(map[string]ProcRef, len(r.procs))
	for ref, pr := range r.procs {
		byKey[pr.key] = pr
		refOf[pr.key] = ref
	}
	// A live conversation whose process isn't known: a row of its own, unless a live
	// row already owns it.
	var loose []Row
	for _, c := range sorted {
		if _, done := place[c.ID]; done {
			continue
		}
		owner := r.owner[c.ID]
		if pr := byKey[owner]; pr != nil {
			if pr.current == c.ID {
				// Its process wasn't matched this pass, but still runs: still its current one.
				place[c.ID] = Place{Role: RoleCurrent, Row: owner}
			} else {
				place[c.ID] = Place{Role: RoleHistory, Row: owner}
			}
			continue
		}
		if c.Live && !c.Holder.Known() && !c.Root.Known() && !used[c.ID] {
			used[c.ID] = true
			place[c.ID] = Place{Role: RoleCurrent, Row: c.ID}
			loose = append(loose, Row{Key: c.ID, Current: c.ID, Convs: []string{c.ID}, Title: r.titleOf([]string{c.ID})})
			continue
		}
		place[c.ID] = Place{Role: RoleNone}
	}
	rows := make([]Row, 0, len(r.procs)+len(loose))
	for key, pr := range byKey {
		if pr.current == "" {
			continue
		}
		rows = append(rows, Row{Key: key, Proc: refOf[key], Current: pr.current, Convs: slices.Clone(pr.convs), Title: r.titleOf(pr.convs)})
	}
	rows = append(rows, loose...)
	slices.SortFunc(rows, func(a, b Row) int {
		switch {
		case a.Key < b.Key:
			return -1
		case a.Key > b.Key:
			return 1
		}
		return 0
	})
	return rows, place
}

// newKey is a new row's key: its first conversation, unless a live row uses that already
// (two processes resumed the same conversation), then made unique by the process.
func (r *Rows) newKey(conv string, p ProcRef, used map[string]bool) string {
	if !used[conv] {
		return conv
	}
	return conv + "@" + strconv.Itoa(p.PID)
}

func (r *Rows) setOwner(conv, key string) {
	if len(r.owner) >= maxOwners {
		live := map[string]bool{}
		for _, pr := range r.procs {
			live[pr.key] = true
		}
		for c, k := range r.owner {
			if !live[k] {
				delete(r.owner, c)
				delete(r.content, c)
			}
		}
	}
	r.owner[conv] = key
}

// titleOf is the conversation a row is titled by: the latest one with content, else the
// newest.
func (r *Rows) titleOf(convs []string) string {
	best, bestAt := "", time.Time{}
	for _, c := range convs {
		if at, ok := r.content[c]; ok && (best == "" || !at.Before(bestAt)) {
			best, bestAt = c, at
		}
	}
	if best == "" && len(convs) > 0 {
		return convs[len(convs)-1]
	}
	return best
}
