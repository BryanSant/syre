/**
 * Incidents (docs/design/factory.md, "Checks and incidents"): a deployed service's failing
 * check, deduplicated by its fingerprint (project, environment, service, check kind, log
 * signature), rolled back when it opens in a deploy's watch window, and filed as one bug
 * issue. Mirrors internal/incident (Incident, IncidentView, TimelineEntry, MachineState,
 * Fix). Pushed to every client as fleet.update kind "incident" (the Incident, without the
 * project's name).
 */

export type IncidentState = 'open' | 'resolved';

/** What a check looks at (protocol.CheckKind). */
export type CheckKind = 'health' | 'unit' | 'log' | 'alert';

/** A check's state as a machine reports it (protocol.CheckState). */
export type CheckState = 'ok' | 'failing';

/**
 * What an incident waits for a person to decide: nothing; its issue was not filed because
 * the project is at its cap of open incident issues; or it reopened on a release that claims
 * to fix it and its issue is held from Autopilot (the loop guard).
 */
export type IncidentDecision = '' | 'capped' | 'loop_guard';

export type TimelineKind =
  | 'opened'
  | 'reopened'
  | 'rolled_back'
  | 'no_rollback'
  | 'filed'
  | 'capped'
  | 'commented'
  | 'issue_reopened'
  | 'held'
  | 'fix_landed'
  | 'resolved';

export interface Incident {
  id: string;
  sid: string;
  fingerprint: string;
  project_id: string;
  environment_id: string;
  /** The environment's name. */
  environment: string;
  service: string;
  repo_id?: string;
  kind: CheckKind;
  /** A log check's normalized matching line (absent for health and unit checks). */
  signature?: string;
  state: IncidentState;
  /** Failing reports (every opening and every repeat). */
  count: number;
  opens: number;
  /** The latest failing report's detail and log tail (redacted). */
  detail?: string;
  log_tail?: string;
  interval_ms: number;
  flapping?: boolean;
  release_id?: string;
  release_sid?: string;
  machine_id?: string;
  issue_id?: string;
  /** How people name its issue (I7QK3M, or an external ID). */
  issue_ref?: string;
  decision?: IncidentDecision;
  /** The deploy its watch window rolled back, and the deploy that rolled it back. */
  rolled_back_id?: string;
  rolled_back_sid?: string;
  rollback_id?: string;
  rollback_sid?: string;
  first_seen: string;
  last_seen: string;
  opened_at: string;
  green_since?: string;
  resolved_at?: string;
  updated_at: string;
}

export interface TimelineEntry {
  at: string;
  kind: TimelineKind;
  note?: string;
}

export interface MachineState {
  machine_id: string;
  state: CheckState;
  at: string;
}

/** A machine's last report with its name. */
export interface MachineView extends MachineState {
  machine: string;
}

/** A merge that delivered an incident's issue: the commit that claims to fix it. */
export interface Fix {
  repo_id: string;
  sha?: string;
  landed_at: string;
}

/** An incident as the REST API shows it (GET /api/incidents; detail on GET /api/incidents/{id}). */
export interface IncidentView extends Incident {
  /** The project's name ('' when only a fleet.update frame was seen). */
  project: string;
  machines?: MachineView[];
  timeline?: TimelineEntry[];
  fixes?: Fix[];
}

/** A check's kind in words. */
export function checkKindLabel(kind: CheckKind): string {
  switch (kind) {
    case 'health':
      return 'health check';
    case 'unit':
      return 'unit';
    case 'log':
      return 'log';
    case 'alert':
      return 'alert';
  }
}

/** "api health check in staging". */
export function incidentTitle(inc: Pick<Incident, 'service' | 'kind' | 'environment'>): string {
  return `${inc.service} ${checkKindLabel(inc.kind)} in ${inc.environment}`;
}

/** What an incident waits for a person to decide, in words ('' when nothing waits). */
export function incidentDecisionLabel(decision: IncidentDecision | undefined): string {
  const d: IncidentDecision = decision ?? '';
  switch (d) {
    case '':
      return '';
    case 'capped':
      return 'Not filed: the project is at its cap of open incident issues';
    case 'loop_guard':
      return 'Reopened on a release that claims to fix it: its issue is held from Autopilot';
  }
}
