package controller

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/textutil"
)

// batchBarrierRegistry tracks coalesced manage_work action=dispatch batches
// (batch_notify="on_all_done_or_failure"). Routine completions accumulate silently
// until every item in the batch settles, then emit ONE compact PulseTriggerBatchCompleted.
// Failures and attention-needed transitions are never suppressed.
type batchBarrierRegistry struct {
	mu          sync.Mutex
	batches     map[string]*dispatchBatch
	byTaskID    map[string]string
	byIssueID   map[string]string
}

type dispatchBatch struct {
	ID           string
	ParentChatID string
	Expected     map[string]struct{} // keys: "t:<taskID>" or "i:<issueID>"
	Done         map[string]string   // key -> compact 1-line label/summary
	Failed       map[string]struct{}
	Settled      bool
}

type batchCompletion struct {
	BatchID      string
	ParentChatID string
	Summary      string
}

// Register creates a new dispatch batch barrier for the given task/issue pairs and
// returns its batch ID (e.g. "b-a1b2c3d4"). Returns "" if nothing was registered.
func (r *batchBarrierRegistry) Register(parentChatID string, items []batchItemRef) string {
	if len(items) == 0 {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.batches == nil {
		r.batches = make(map[string]*dispatchBatch)
		r.byTaskID = make(map[string]string)
		r.byIssueID = make(map[string]string)
	}
	id := "b-" + ids.UUID()[:8]
	b := &dispatchBatch{
		ID:           id,
		ParentChatID: parentChatID,
		Expected:     make(map[string]struct{}, len(items)),
		Done:         make(map[string]string, len(items)),
		Failed:       make(map[string]struct{}),
	}
	for _, it := range items {
		key := batchItemKey(it.TaskID, it.IssueID)
		if key == "" {
			continue
		}
		b.Expected[key] = struct{}{}
		if it.TaskID != "" {
			r.byTaskID[it.TaskID] = id
		}
		if it.IssueID != "" {
			r.byIssueID[it.IssueID] = id
		}
	}
	if len(b.Expected) == 0 {
		return ""
	}
	r.batches[id] = b
	return id
}

type batchItemRef struct {
	TaskID  string
	IssueID string
}

func batchItemKey(taskID, issueID string) string {
	if issueID != "" {
		return "i:" + issueID
	}
	if taskID != "" {
		return "t:" + taskID
	}
	return ""
}

// OnItemDone records a routine completion (completed/review) for taskID/issueID.
// If the item belongs to an active barrier:
//   - suppressed=true means the caller should NOT emit an individual pulse;
//   - completion != nil means every item in the batch has now completed, so the caller
//     should emit ONE PulseTriggerBatchCompleted pulse using completion.Summary.
func (r *batchBarrierRegistry) OnItemDone(taskID, issueID, label, summary string) (suppressed bool, completion *batchCompletion) {
	r.mu.Lock()
	defer r.mu.Unlock()

	b, key := r.lookupLocked(taskID, issueID)
	if b == nil || b.Settled {
		return false, nil
	}

	line := strings.TrimSpace(label)
	if sum := textutil.Clip(strings.TrimSpace(summary), 48); sum != "" {
		line += " (" + sum + ")"
	}
	b.Done[key] = line

	if len(b.Done) < len(b.Expected) {
		return true, nil
	}

	b.Settled = true
	r.cleanupLocked(b)

	lines := make([]string, 0, len(b.Done))
	for _, v := range b.Done {
		lines = append(lines, v)
	}
	sort.Strings(lines)
	joined := strings.Join(lines, ", ")
	if len(lines) > 4 {
		joined = fmt.Sprintf("%s (+%d more)", strings.Join(lines[:4], ", "), len(lines)-4)
	}
	return true, &batchCompletion{
		BatchID:      b.ID,
		ParentChatID: b.ParentChatID,
		Summary:      fmt.Sprintf("%s (%d/%d done): %s", b.ID, len(b.Done), len(b.Expected), joined),
	}
}

// OnItemAttention records a failure or attention-needed transition for taskID/issueID.
// Failures are NEVER suppressed; returns a short batch progress note if the item belongs
// to an active batch.
func (r *batchBarrierRegistry) OnItemAttention(taskID, issueID string, failed bool) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	b, key := r.lookupLocked(taskID, issueID)
	if b == nil || b.Settled {
		return ""
	}
	if failed {
		b.Failed[key] = struct{}{}
	}
	return fmt.Sprintf("batch %s: %d/%d done, %d failed", b.ID, len(b.Done), len(b.Expected), len(b.Failed))
}

func (r *batchBarrierRegistry) lookupLocked(taskID, issueID string) (*dispatchBatch, string) {
	var batchID string
	if issueID != "" {
		batchID = r.byIssueID[issueID]
	}
	if batchID == "" && taskID != "" {
		batchID = r.byTaskID[taskID]
	}
	if batchID == "" {
		return nil, ""
	}
	b := r.batches[batchID]
	if b == nil {
		return nil, ""
	}
	key := batchItemKey(taskID, issueID)
	if _, ok := b.Expected[key]; !ok {
		// Fall back to whichever key was registered.
		if issueID != "" {
			if _, ok := b.Expected["i:"+issueID]; ok {
				key = "i:" + issueID
			}
		}
		if taskID != "" {
			if _, ok := b.Expected["t:"+taskID]; ok {
				key = "t:" + taskID
			}
		}
	}
	return b, key
}

func (r *batchBarrierRegistry) cleanupLocked(b *dispatchBatch) {
	delete(r.batches, b.ID)
	for tid, bid := range r.byTaskID {
		if bid == b.ID {
			delete(r.byTaskID, tid)
		}
	}
	for iid, bid := range r.byIssueID {
		if bid == b.ID {
			delete(r.byIssueID, iid)
		}
	}
}
