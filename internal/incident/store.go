package incident

import "context"

// Store persists incidents, the machines that reported each, their timelines and the
// merges that claim to fix them (incidentsql is the hub's). Its tables are the domain's
// own: other domains' records (projects, environments, deploys, issues, machines) are
// named by id only, never joined.
type Store interface {
	// Get returns an incident.
	Get(ctx context.Context, id string) (Incident, error)
	// Resolve returns the id of the incident ref names (its id or sid).
	Resolve(ctx context.Context, ref string) (string, error)
	// ByFingerprint returns the incident of a fingerprint (ErrNotFound: none yet).
	ByFingerprint(ctx context.Context, fingerprint string) (Incident, error)
	// ByIssue returns the incidents that filed issueID.
	ByIssue(ctx context.Context, issueID string) ([]Incident, error)
	// List returns incidents, newest opened first.
	List(ctx context.Context, f Filter) ([]Incident, error)
	// Create inserts an incident (id and sid minted) with its first machine report,
	// timeline entry and the events evs makes of it, in one transaction.
	Create(ctx context.Context, inc Incident, m MachineState, entry TimelineEntry, evs func(Incident) []Event) (Incident, error)
	// Update replaces an incident's row, records a machine's report (nil none), appends
	// entries to its timeline and records evs, in one transaction.
	Update(ctx context.Context, inc Incident, m *MachineState, entries []TimelineEntry, evs ...Event) error
	// Machines returns how each machine last reported an incident.
	Machines(ctx context.Context, id string) ([]MachineState, error)
	// Timeline returns an incident's latest entries (at most limit), oldest first.
	Timeline(ctx context.Context, id string, limit int) ([]TimelineEntry, error)
	// AddFix records a merge that delivered an incident's issue; false when it was
	// recorded already.
	AddFix(ctx context.Context, id string, f Fix) (bool, error)
	// Fixes returns the merges that claim to fix an incident.
	Fixes(ctx context.Context, id string) ([]Fix, error)
	// Delete deletes incidents (with their machines, timelines and fixes) by id and
	// returns how many went.
	Delete(ctx context.Context, ids []string) (int, error)
	// DeleteProject deletes a project's incidents.
	DeleteProject(ctx context.Context, projectID string) error
}
