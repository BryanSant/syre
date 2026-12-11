package controller

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/textutil"
)

// A dispatch batch (manage_work action=dispatch, batch_notify=on_all_done_or_failure)
// tells the Orchestrator once, when every item it dispatched has settled, instead of
// once per item: one turn of the Orchestrator's model in place of one per item. A
// failure, a question and followups to triage are never held back.
//
// The record is in memory and fails open: without it (a hub restart, a batch older
// than batchKeepFor) each item is told on its own, as with no batch. What a lost batch
// had held back stays untold; it is on the board, and the idle-board pulse follows it.
const (
	batchKeepFor = 48 * time.Hour
	batchEchoFor = 10 * time.Minute
)

// batchOutcome is how a batch's item settled.
type batchOutcome string

const (
	batchDone   batchOutcome = "done"   // completed, or in review
	batchFailed batchOutcome = "failed" // failed: told at once, and counted
	batchGone   batchOutcome = "gone"   // canceled or taken off the board: nothing more comes
)

type batchBarrierRegistry struct {
	mu      sync.Mutex
	batches map[string]*dispatchBatch
	byKey   map[string]string // item key -> "<batch id>|<member key>"
	// told holds the keys of a batch just told, for batchEchoFor: an item's end is
	// reported twice (its issue's transition and its task's), and the second report of
	// the batch's last item must not be told on its own.
	told map[string]time.Time
}

type dispatchBatch struct {
	id           string
	parentChatID string
	createdAt    time.Time
	settled      map[string]batchSettled // item key -> how it settled
	expected     map[string]bool
}

type batchSettled struct {
	outcome batchOutcome
	line    string
}

// batchItemRef is one dispatched item: an issue's run (both ids) or an ad-hoc task.
type batchItemRef struct {
	TaskID  string
	IssueID string
}

// batchCompletion is a batch whose every item has settled.
type batchCompletion struct {
	BatchID      string
	ParentChatID string
	Summary      string
}

// keys are the names an item's transitions come under: its issue's, its task's, or both
// (an issue's run is reported by the issue and by its task).
func (it batchItemRef) keys() []string {
	var out []string
	if it.IssueID != "" {
		out = append(out, "i:"+it.IssueID)
	}
	if it.TaskID != "" {
		out = append(out, "t:"+it.TaskID)
	}
	return out
}

// Register starts a batch of items for the chat that dispatched them and returns its id
// ("b-a1b2c3d4"); "" when there is nothing to wait for.
func (r *batchBarrierRegistry) Register(parentChatID string, items []batchItemRef) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for id, b := range r.batches {
		if now.Sub(b.createdAt) > batchKeepFor {
			r.dropLocked(id)
		}
	}
	b := &dispatchBatch{
		id: "b-" + ids.Token(), parentChatID: parentChatID, createdAt: now,
		settled: map[string]batchSettled{}, expected: map[string]bool{},
	}
	if r.batches == nil {
		r.batches, r.byKey = map[string]*dispatchBatch{}, map[string]string{}
	}
	for _, it := range items {
		ks := it.keys()
		if len(ks) == 0 {
			continue
		}
		// An item is one member under its first key; its other key is an alias.
		b.expected[ks[0]] = true
		for _, k := range ks {
			// An item dispatched again belongs to its newest batch.
			if oldID, member, ok := strings.Cut(r.byKey[k], "|"); ok && r.batches[oldID] != nil {
				delete(r.batches[oldID].expected, member)
				delete(r.batches[oldID].settled, member)
			}
			r.byKey[k] = b.id + "|" + ks[0]
		}
	}
	if len(b.expected) == 0 {
		return ""
	}
	r.batches[b.id] = b
	return b.id
}

// Settle records that the item settled with outcome (line names it: "SYR-AB12 (title)").
// member reports that it belongs to a batch still waiting, so its own routine "done"
// need not be told; completion is set when it was the last one out.
func (r *batchBarrierRegistry) Settle(it batchItemRef, outcome batchOutcome, line string) (member bool, completion *batchCompletion) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b *dispatchBatch
	var key string
	for _, k := range it.keys() {
		if id, member, ok := strings.Cut(r.byKey[k], "|"); ok && r.batches[id] != nil {
			b, key = r.batches[id], member
			break
		}
	}
	if b != nil && time.Since(b.createdAt) > batchKeepFor {
		r.dropLocked(b.id)
		b = nil
	}
	if b == nil || !b.expected[key] {
		for _, k := range it.keys() {
			if at, ok := r.told[k]; ok && time.Since(at) < batchEchoFor && outcome == batchDone {
				return true, nil
			}
		}
		return false, nil
	}
	b.settled[key] = batchSettled{outcome: outcome, line: strings.TrimSpace(line)}
	if len(b.settled) < len(b.expected) {
		return true, nil
	}
	comp := &batchCompletion{BatchID: b.id, ParentChatID: b.parentChatID, Summary: b.summary()}
	now := time.Now()
	if r.told == nil {
		r.told = map[string]time.Time{}
	}
	for k, at := range r.told {
		if now.Sub(at) > batchEchoFor {
			delete(r.told, k)
		}
	}
	for k, v := range r.byKey {
		// Only an item told as done: one told as failed and then retried is news.
		if _, member, _ := strings.Cut(v, "|"); strings.HasPrefix(v, b.id+"|") && b.settled[member].outcome == batchDone {
			r.told[k] = now
		}
	}
	r.dropLocked(b.id)
	return true, comp
}

// Progress is "batch b-…: 2/5 settled, 1 failed" for an item of a waiting batch, to add
// to a pulse about it; "" for any other item.
func (r *batchBarrierRegistry) Progress(it batchItemRef) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range it.keys() {
		id, _, ok := strings.Cut(r.byKey[k], "|")
		b := r.batches[id]
		if !ok || b == nil {
			continue
		}
		failed := 0
		for _, s := range b.settled {
			if s.outcome == batchFailed {
				failed++
			}
		}
		note := fmt.Sprintf("batch %s: %d/%d settled", b.id, len(b.settled), len(b.expected))
		if failed > 0 {
			note += fmt.Sprintf(", %d failed", failed)
		}
		return note
	}
	return ""
}

// summary is the batch's one line: counts by outcome, then the items that did not
// complete (all of them matter) and the first few that did.
func (b *dispatchBatch) summary() string {
	by := map[batchOutcome][]string{}
	for _, s := range b.settled {
		by[s.outcome] = append(by[s.outcome], s.line)
	}
	var counts, detail []string
	for _, o := range []batchOutcome{batchFailed, batchGone, batchDone} {
		lines := by[o]
		if len(lines) == 0 {
			continue
		}
		sort.Strings(lines)
		counts = append(counts, fmt.Sprintf("%d %s", len(lines), map[batchOutcome]string{batchDone: "done", batchFailed: "failed", batchGone: "canceled"}[o]))
		shown := lines
		if o == batchDone && len(shown) > 4 {
			shown = append(append([]string(nil), shown[:4]...), fmt.Sprintf("+%d more", len(lines)-4))
		}
		detail = append(detail, string(o)+": "+strings.Join(shown, ", "))
	}
	return textutil.EllipsizeRunes(fmt.Sprintf("%s settled (%s) — %s", b.id, strings.Join(counts, ", "), strings.Join(detail, "; ")), 400)
}

func (r *batchBarrierRegistry) dropLocked(id string) {
	delete(r.batches, id)
	for k, v := range r.byKey {
		if strings.HasPrefix(v, id+"|") {
			delete(r.byKey, k)
		}
	}
}
