package controller

import (
	"context"
	"encoding/json/v2"
	"maps"
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Work keys and declared requirements (SYR-2BE8M; docs/prd.md §5.4). A task's work
// key is set at dispatch: project / epic or issue / repo, plus "/<kind>" when the
// dispatcher names one (build, test, ml-train, review, …), or the dispatcher's own key.
// Requirements are hard constraints on the machine; declared for a work key, they are
// remembered and inherited by later work of that key that declares none.

var workKindRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// normalizeWorkKind is kind lower-cased; ok is false for one that can't be a key part.
func normalizeWorkKind(kind string) (string, bool) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		return "", true
	}
	return k, workKindRe.MatchString(k)
}

// taskWorkKey is the work key of a task about to be created: override when the
// dispatcher gave one, else the derived key with the kind appended.
func (h *Hub) taskWorkKey(ctx context.Context, issueID string, task store.Task, kind, override string) string {
	if k := strings.TrimSpace(override); k != "" {
		return k
	}
	key := h.workKeyFor(ctx, store.Attempt{IssueID: issueID}, task)
	if kind != "" {
		key += "/" + kind
	}
	return key
}

// workRequirements resolves the requirements of work with key: the declared ones
// (remembered for the key), else those remembered for it. inherited reports the latter.
func (h *Hub) workRequirements(ctx context.Context, key string, declared *fleetapi.WorkRequirements, setBy string) (req fleetapi.WorkRequirements, inherited bool) {
	if declared != nil && !declared.Empty() {
		r := *declared
		r.Tools = maps.Clone(r.Tools)
		if raw, err := json.Marshal(r, protocol.JSONOptions); err == nil && key != "" && !isDryRun(ctx) {
			if err := h.store.SetWorkRequirements(ctx, key, string(raw), setBy); err != nil {
				h.logger.Warn("work requirements not stored", "work_key", key, "err", err)
			}
		}
		return r, false
	}
	if key == "" {
		return fleetapi.WorkRequirements{}, false
	}
	raw, err := h.store.GetWorkRequirements(ctx, key)
	if err != nil {
		return fleetapi.WorkRequirements{}, false
	}
	if json.Unmarshal([]byte(raw), &req, protocol.JSONOptions) != nil || req.Empty() {
		return fleetapi.WorkRequirements{}, false
	}
	return req, true
}
