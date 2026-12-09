package machineauth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
)

// Removing a machine uninstalls syred from it (SYR-AV0YT). Closing its link with
// 4001 only stops the daemon, and the OS service (launchd KeepAlive, systemd
// Restart=always, the Windows task's every-minute trigger) would start it again. So:
//
//   - A connected syred uninstalls itself when it gets 4001 (its service, the
//     hub's key grant, and the agent hooks if it was the account's last syred).
//   - The hub also runs `syred uninstall --worker <id>` itself, over the user's SSH
//     for an ssh machine and directly for its own machine (idempotent, so after a
//     self-removal it only confirms nothing is left), and records the result in the
//     audit log (worker.uninstall).
//   - An ssh machine the hub cannot reach is retried with backoff for 30 days.
//   - A manual (outbound) machine that was offline is told on its next connection: its
//     removed credential is remembered, and a connection presenting it gets 4001,
//     which makes it uninstall itself.
//
// Pending removals are kept in the settings table (removalsSetting).

const removalsSetting = "machine_removals"

// removalExpiry is how long the hub keeps trying to uninstall a removed machine.
const removalExpiry = 30 * 24 * time.Hour

// removalSettle is how long the hub waits after closing a connected daemon's link
// before running its own uninstall, so the daemon's self-removal usually goes first.
var removalSettle = 3 * time.Second

// removalRetryDelays is the backoff between attempts on an unreachable ssh machine; the
// last delay repeats.
var removalRetryDelays = []time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 6 * time.Hour}

// removalCheckEvery is how often the hub looks for removals due a retry.
var removalCheckEvery = time.Minute

// PendingRemoval is a removed machine syred is not yet uninstalled from.
type PendingRemoval struct {
	WorkerID  string        `json:"worker_id"`
	WorkerSID string        `json:"worker_sid,omitempty"`
	Name      string        `json:"name,omitempty"`
	Launch    string        `json:"launch,omitempty"`
	SSHTarget string        `json:"ssh_target,omitempty"`
	Creds     []RemovedCred `json:"creds,omitempty"`
	RemovedAt time.Time     `json:"removed_at"`
	NextAt    time.Time     `json:"next_at,omitzero"`
	Attempts  int           `json:"attempts,omitzero"`
	LastError string        `json:"last_error,omitempty"`
}

// RemovedCred is a removed manual machine's credential: its id and secret hash, so
// the hub can recognize (and only then answer with 4001) the machine reconnecting.
type RemovedCred struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
}

// Pending reads the pending removals. An error means the list is unknown (not
// empty), so a caller must not write back a list built from it.
func (s *Service) Pending(ctx context.Context) ([]PendingRemoval, error) {
	raw, _, err := s.store.GetSetting(ctx, removalsSetting)
	if err != nil || raw == "" {
		return nil, err
	}
	var out []PendingRemoval
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		s.logger.Warn("unreadable pending machine removals; dropping them", "err", err)
		return nil, nil
	}
	return out, nil
}

// saveRemovals writes the pending list.
func (s *Service) saveRemovals(ctx context.Context, list []PendingRemoval) {
	raw := ""
	if len(list) > 0 {
		b, err := json.Marshal(list)
		if err != nil {
			s.logger.Warn("save pending machine removals failed", "err", err)
			return
		}
		raw = string(b)
	}
	if err := s.store.SetSettings(context.WithoutCancel(ctx), map[string]string{removalsSetting: raw}); err != nil {
		s.logger.Warn("save pending machine removals failed", "err", err)
	}
}

// updateRemovals applies fn to the pending list under the lock and saves the result.
func (s *Service) updateRemovals(ctx context.Context, fn func([]PendingRemoval) []PendingRemoval) {
	s.removalMu.Lock()
	defer s.removalMu.Unlock()
	list, err := s.Pending(ctx)
	if err != nil {
		s.logger.Warn("read pending machine removals failed; leaving them as they are", "err", err)
		return
	}
	before, _ := json.Marshal(list)
	list = fn(slices.Clone(list))
	if after, _ := json.Marshal(list); string(after) == string(before) {
		return
	}
	s.saveRemovals(ctx, list)
}

// Forget drops workerID's pending removal (it was uninstalled, or added again).
func (s *Service) Forget(ctx context.Context, workerID string) {
	s.updateRemovals(ctx, func(list []PendingRemoval) []PendingRemoval {
		out := list[:0]
		for _, p := range list {
			if p.WorkerID != workerID {
				out = append(out, p)
			}
		}
		return out
	})
}

// putRemoval adds rec to the pending list, replacing its machine's earlier entry.
func (s *Service) putRemoval(ctx context.Context, rec PendingRemoval) {
	s.updateRemovals(ctx, func(list []PendingRemoval) []PendingRemoval {
		out := list[:0]
		for _, p := range list {
			if p.WorkerID != rec.WorkerID {
				out = append(out, p)
			}
		}
		return append(out, rec)
	})
}

// RemovedCreds snapshots a manual machine's credentials before its record (and them)
// is deleted.
func (s *Service) RemovedCreds(ctx context.Context, workerID string) []RemovedCred {
	list, err := s.store.ListMachineCredentials(ctx, workerID)
	if err != nil {
		return nil
	}
	var out []RemovedCred
	for _, c := range list {
		if c.RevokedAt != nil {
			continue
		}
		if _, hash, err := s.store.GetMachineCredential(ctx, c.ID); err == nil && hash != "" {
			out = append(out, RemovedCred{ID: c.ID, Hash: hash})
		}
	}
	return out
}

// Uninstall starts uninstalling syred from w, just removed. connected says whether
// its daemon was connected (and so got 4001 and removes itself too); creds are its
// credentials (RemovedCreds) taken before the removal.
func (s *Service) Uninstall(ctx context.Context, w store.Worker, connected bool, creds []RemovedCred) {
	rec := PendingRemoval{
		WorkerID: w.ID, WorkerSID: w.SID, Name: w.Name, Launch: w.Launch, SSHTarget: w.SSHTarget,
		RemovedAt: s.clock(),
	}
	actor := audit.ActorFrom(ctx)
	actx := audit.WithActor(context.WithoutCancel(ctx), actor.User, actor.Source)
	switch w.Launch {
	case store.LaunchLocal, store.LaunchSSH:
		// A hub that stops before the uninstall runs keeps it pending, due when it next
		// starts (RunRemovals).
		stopped := func() {
			rec.NextAt = rec.RemovedAt
			s.putRemoval(actx, rec)
			s.auditUninstall(actx, rec, false, "The hub stopped before it could uninstall syred from "+machineLabel(rec)+"; it tries again when it next starts", "")
		}
		started := s.background.Go(func(hctx context.Context) {
			if connected {
				select {
				case <-hctx.Done():
					stopped()
					return
				case <-time.After(removalSettle):
				}
			}
			s.attemptUninstall(audit.WithActor(hctx, actor.User, actor.Source), rec)
		})
		if !started {
			stopped()
		}
	default:
		if connected {
			s.auditUninstall(actx, rec, true, "syred on "+machineLabel(rec)+" uninstalls itself (the hub closed its connection with code 4001)", "")
			return
		}
		if len(creds) == 0 {
			s.auditUninstall(actx, rec, false, "syred on "+machineLabel(rec)+" was not connected and has no credential to recognize it by; uninstall it there with `syred uninstall`", "")
			return
		}
		rec.Creds = creds
		s.putRemoval(actx, rec)
		s.auditUninstall(actx, rec, false, "syred on "+machineLabel(rec)+" is offline; it uninstalls itself when it next connects", "")
	}
}

// RemovedReconnected records that rec's machine, removed while offline, reconnected
// with its old credential and is being told (4001) to uninstall itself; its pending
// removal is done.
func (s *Service) RemovedReconnected(ctx context.Context, rec PendingRemoval) {
	s.Forget(ctx, rec.WorkerID)
	s.auditUninstall(audit.WithActor(ctx, "system", ""), rec, true,
		"syred on "+machineLabel(rec)+" reconnected after its removal and was told to uninstall itself (close code 4001)", "")
}

// machineLabel names rec's machine in an audit message.
func machineLabel(rec PendingRemoval) string {
	if rec.Name != "" {
		return rec.Name
	}
	if rec.SSHTarget != "" {
		return rec.SSHTarget
	}
	return rec.WorkerID
}

// attemptUninstall runs one uninstall of a removed local or ssh machine, and records
// the outcome or schedules a retry.
func (s *Service) attemptUninstall(ctx context.Context, rec PendingRemoval) {
	if _, err := s.store.GetWorker(ctx, rec.WorkerID); !errors.Is(err, store.ErrNotFound) {
		// Added again since (or the store failed): never uninstall a machine in use.
		if err == nil {
			s.Forget(ctx, rec.WorkerID)
		}
		return
	}
	out, err := s.runUninstall(ctx, rec)
	rec.Attempts++
	if err == nil {
		s.Forget(ctx, rec.WorkerID)
		s.auditUninstall(ctx, rec, true, uninstalledMessage(rec, out), out)
		return
	}
	now := s.clock()
	if rec.Launch == store.LaunchSSH && now.Sub(rec.RemovedAt) < removalExpiry {
		s.scheduleRetry(ctx, rec, now, err, out)
		return
	}
	s.Forget(ctx, rec.WorkerID)
	msg := fmt.Sprintf("Could not uninstall syred from %s: %v", machineLabel(rec), err)
	if rec.Launch == store.LaunchSSH {
		msg = fmt.Sprintf("Gave up uninstalling syred from %s after 30 days: %v", machineLabel(rec), err)
	}
	s.auditUninstall(ctx, rec, false, msg, out)
}

// uninstalledMessage is the audit message of a successful uninstall with output out.
func uninstalledMessage(rec PendingRemoval, out string) string {
	msg := "Uninstalled syred from " + machineLabel(rec)
	switch sum := summarizeUninstall(out); {
	case strings.Contains(out, "Nothing installed"):
		// The daemon got 4001 and removed itself first; the hub's run confirms it.
		msg = "syred on " + machineLabel(rec) + " uninstalled itself; nothing of it is left"
	case !strings.Contains(out, "Removed the ") && strings.Contains(out, "Removed /"):
		// Only state the stopping daemon wrote on its way out.
		msg = "syred on " + machineLabel(rec) + " was already uninstalled; removed its leftover state"
	case out != "":
		msg += ": " + sum
	}
	return msg
}

// scheduleRetry keeps a failed ssh uninstall pending until its next backoff delay,
// auditing only the first failure.
func (s *Service) scheduleRetry(ctx context.Context, rec PendingRemoval, now time.Time, err error, out string) {
	delay := removalRetryDelays[min(rec.Attempts-1, len(removalRetryDelays)-1)]
	rec.NextAt = now.Add(delay)
	first := rec.LastError == ""
	rec.LastError = err.Error()
	s.putRemoval(ctx, rec)
	if first {
		why := "could not uninstall"
		if errors.Is(err, sshutil.ErrUnreachable) {
			why = "could not reach it to uninstall"
		}
		s.auditUninstall(ctx, rec, false, fmt.Sprintf("Removed %s, but %s syred (%v); retrying for 30 days", machineLabel(rec), why, err), out)
	}
}

// runUninstall runs `syred uninstall --worker <id>` for rec: over the user's SSH for
// an ssh machine, locally for the hub's own.
func (s *Service) runUninstall(ctx context.Context, rec PendingRemoval) (string, error) {
	switch rec.Launch {
	case store.LaunchSSH:
		return s.uninstaller.UninstallSSH(ctx, rec.SSHTarget, rec.WorkerID)
	case store.LaunchLocal:
		return s.uninstaller.UninstallLocal(ctx, rec.WorkerID)
	}
	return "", fmt.Errorf("machine %s is not hub-installed", rec.WorkerID)
}

// summarizeUninstall keeps the report lines of `syred uninstall` output ("Removed
// ...", "Kept ...", "Nothing installed ...") for the audit message.
func summarizeUninstall(out string) string {
	var keep []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "Removed the ") || strings.HasPrefix(l, "Kept ") || strings.HasPrefix(l, "Nothing installed") || strings.HasPrefix(l, "syred is not installed") {
			keep = append(keep, strings.TrimSuffix(l, "."))
		}
	}
	if len(keep) == 0 {
		return "done"
	}
	return strings.Join(keep, "; ")
}

// auditUninstall records an uninstall outcome for rec's machine.
func (s *Service) auditUninstall(ctx context.Context, rec PendingRemoval, ok bool, msg, output string) {
	meta := map[string]any{"name": rec.Name, "launch": rec.Launch, "ok": ok}
	if rec.SSHTarget != "" {
		meta["target"] = rec.SSHTarget
	}
	if output != "" {
		meta["output"] = output
	}
	if rec.Attempts > 0 {
		meta["attempts"] = rec.Attempts
	}
	s.audit.Record(ctx, store.AuditEvent{
		Action:    AuditUninstall,
		WorkerID:  rec.WorkerID,
		WorkerSID: rec.WorkerSID,
		Message:   msg,
		MetaJSON:  audit.Meta(meta),
	})
}

// retryRemovals runs the due ssh and local removals and expires old manual ones.
func (s *Service) retryRemovals(ctx context.Context) {
	now := s.clock()
	var due []PendingRemoval
	var expired []PendingRemoval
	s.updateRemovals(ctx, func(list []PendingRemoval) []PendingRemoval {
		out := list[:0]
		for _, p := range list {
			hubInstalled := p.Launch == store.LaunchSSH || p.Launch == store.LaunchLocal
			switch {
			case !hubInstalled && now.Sub(p.RemovedAt) >= removalExpiry:
				expired = append(expired, p)
				continue
			case hubInstalled && !now.Before(p.NextAt):
				due = append(due, p)
			}
			out = append(out, p)
		}
		return out
	})
	for _, p := range expired {
		s.auditUninstall(ctx, p, false, "Gave up waiting for syred on "+machineLabel(p)+" to reconnect and uninstall itself (30 days)", "")
	}
	for _, p := range due {
		if ctx.Err() != nil {
			return
		}
		s.attemptUninstall(ctx, p)
	}
}

// RunRemovals retries pending removals until ctx ends (the hub stops).
func (s *Service) RunRemovals(ctx context.Context) {
	ctx = audit.WithActor(ctx, "system", "")
	t := time.NewTicker(removalCheckEvery)
	defer t.Stop()
	for {
		s.retryRemovals(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// removedMachineCred matches a credential the hub no longer has against the removed
// manual machines: the pending removal of the machine it belonged to, if any.
func (s *Service) removedMachineCred(ctx context.Context, credID, secret string) (PendingRemoval, bool) {
	s.removalMu.Lock()
	defer s.removalMu.Unlock()
	list, err := s.Pending(ctx)
	if err != nil {
		s.logger.Warn("read pending machine removals failed", "err", err)
		return PendingRemoval{}, false
	}
	for _, p := range list {
		for _, c := range p.Creds {
			if c.ID == credID && auth.VerifyMachineSecret(secret, c.Hash) {
				return p, true
			}
		}
	}
	return PendingRemoval{}, false
}
