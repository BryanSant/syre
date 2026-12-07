/**
 * Scheduled maintenance (docs/design/maintenance.md): deterministic checks of a closed set
 * of kinds with warn and fail thresholds, run on an interval by the hub's timers on the hub
 * or a machine; a schedule that trips files one issue. Mirrors internal/maintenance
 * (Schedule, ScheduleView, Result, Params) and protocol's measures. Pushed to every client as
 * fleet.update kind "maintenance": {schedule} | {deleted: id}.
 */

import type { StepReport } from '../runbook/runbook.models';
import type { DeployTone } from '../deploy/deploy.models';

/** What a check measures (protocol.MaintenanceKind). */
export type MaintenanceKind = 'disk' | 'tls' | 'backup' | 'updates' | 'drift';

export const MAINTENANCE_KINDS: readonly MaintenanceKind[] = ['disk', 'tls', 'backup', 'updates', 'drift'];

/** How a measurement compares with its thresholds (maintenance.Verdict). */
export type Verdict = 'ok' | 'warn' | 'fail' | 'error';

/** Where a run is (maintenance.RunState). */
export type RunState = 'pending' | 'done';

/** What a tripped schedule waits for a person to decide (maintenance.Decision). */
export type MaintenanceDecision = '' | 'capped';

export interface DiskParams {
  path?: string;
  warn_percent: number;
  fail_percent: number;
  warn_free_gib?: number;
  fail_free_gib?: number;
}

export interface TLSParams {
  address: string;
  server_name?: string;
  warn_days: number;
  fail_days: number;
}

export interface BackupParams {
  dir?: string;
  repo?: string;
  warn_hours: number;
  fail_hours: number;
}

export interface UpdatesParams {
  warn_count: number;
  fail_count: number;
}

export interface DriftParams {
  repo: string;
  environment: string;
}

/** A schedule's kind's parameters: exactly the field of its kind is set. */
export interface MaintenanceParams {
  disk?: DiskParams;
  tls?: TLSParams;
  backup?: BackupParams;
  updates?: UpdatesParams;
  drift?: DriftParams;
}

export interface DiskMeasure {
  path: string;
  total_bytes: number;
  free_bytes: number;
}

export interface TLSMeasure {
  address: string;
  subject: string;
  issuer: string;
  not_after: string;
}

export interface BackupMeasure {
  dir?: string;
  newest?: string;
  archives?: number;
  repo?: string;
  machine?: string;
  in_sync?: boolean;
  mirror_error?: string;
  behind_since?: string;
  at?: string;
}

export interface UpdatesMeasure {
  security: number;
  total: number;
  source: string;
}

export interface DriftMeasure {
  repo: string;
  sha: string;
  digest: string;
  environment: string;
  steps: StepReport[];
}

export interface MaintenanceMeasure {
  disk?: DiskMeasure;
  tls?: TLSMeasure;
  backup?: BackupMeasure;
  updates?: UpdatesMeasure;
  drift?: DriftMeasure;
}

/** One run of a schedule (maintenance.Result). */
export interface MaintenanceResult {
  id: string;
  schedule_id: string;
  project_id: string;
  kind: MaintenanceKind;
  machine_id?: string;
  state: RunState;
  verdict?: Verdict;
  summary?: string;
  measure?: MaintenanceMeasure;
  error?: string;
  created_at: string;
  observed_at?: string;
  finished_at?: string;
}

/** A schedule as the REST API shows it (maintenance.ScheduleView). */
export interface ScheduleView extends MaintenanceParams {
  id: string;
  sid: string;
  project_id: string;
  project: string;
  kind: MaintenanceKind;
  /** The machine it runs on (absent: the hub). */
  machine_id?: string;
  machine?: string;
  subject: string;
  interval_ms: number;
  /** As written: "90m", "6h", "7d". */
  interval: string;
  enabled: boolean;
  next_due: string;
  verdict?: Verdict;
  summary?: string;
  last_run_at?: string;
  tripped_at?: string;
  level?: Verdict;
  count: number;
  trips: number;
  issue_id?: string;
  issue_ref?: string;
  decision?: MaintenanceDecision;
  created_by: string;
  created_at: string;
  updated_at: string;
  /** What it checks and where, in words ("disk / on vps"). */
  what: string;
  /** In detail: its recent results, newest first. */
  recent?: MaintenanceResult[];
}

/** The payload of a fleet.update of kind "maintenance". */
export interface MaintenanceUpdate {
  schedule?: ScheduleView;
  deleted?: string;
}

/** POST /api/maintenance. */
export interface ScheduleRequest extends MaintenanceParams {
  project: string;
  kind: MaintenanceKind;
  /** A machine's id, sid or name; absent or "hub": the hub. */
  machine?: string;
  interval?: string;
  enabled?: boolean;
}

/** PATCH /api/maintenance/{id}: what is set changes. */
export interface ScheduleChange extends MaintenanceParams {
  machine?: string;
  interval?: string;
  enabled?: boolean;
}

export function kindLabel(kind: MaintenanceKind): string {
  switch (kind) {
    case 'disk':
      return 'Disk space';
    case 'tls':
      return 'TLS certificate';
    case 'backup':
      return 'Backup age';
    case 'updates':
      return 'Security updates';
    case 'drift':
      return 'Runbook drift';
  }
}

export function kindHint(kind: MaintenanceKind): string {
  switch (kind) {
    case 'disk':
      return 'How full a filesystem is, on the hub (its data directory) or a machine.';
    case 'tls':
      return 'Days left on the certificate a TLS server presents.';
    case 'backup':
      return 'The age of the newest `syre backup` archive in a directory on the hub, or how long a hosted repo’s mirror has lagged.';
    case 'updates':
      return 'Security updates a Linux machine’s package manager has pending.';
    case 'drift':
      return 'Whether every step of the runbook last applied to an environment still holds on a machine.';
  }
}

/** Where a kind may run: the hub, a machine, or both (maintenance's runsOn). */
export function runsOn(kind: MaintenanceKind): { hub: boolean; machine: boolean } {
  switch (kind) {
    case 'disk':
    case 'tls':
      return { hub: true, machine: true };
    case 'backup':
      return { hub: true, machine: false };
    case 'updates':
    case 'drift':
      return { hub: false, machine: true };
  }
}

/** The kind's interval when a schedule names none (maintenance.DefaultInterval). */
export function defaultInterval(kind: MaintenanceKind): string {
  switch (kind) {
    case 'disk':
    case 'backup':
      return '1h';
    case 'tls':
    case 'updates':
      return '12h';
    case 'drift':
      return '6h';
  }
}

/** The thresholds the hub fills in for a threshold left empty. */
export const DEFAULTS = {
  disk: { warn_percent: 85, fail_percent: 95 },
  tls: { warn_days: 21, fail_days: 7 },
  backup: { warn_hours: 26, fail_hours: 50 },
  updates: { warn_count: 1, fail_count: 20 },
} as const;

const MINUTE = 60_000;
const MIN_INTERVAL = MINUTE;
const MAX_INTERVAL = 30 * 24 * 60 * MINUTE;

/** Go's time.ParseDuration for the units an interval uses (h, m, s), in ms; NaN when it is not one. */
function parseGoDuration(s: string): number {
  if (!/^(\d+(\.\d+)?(h|m|s|ms))+$/.test(s)) return Number.NaN;
  let total = 0;
  for (const m of s.matchAll(/(\d+(?:\.\d+)?)(ms|h|m|s)/g)) {
    const n = Number(m[1]);
    total += m[2] === 'h' ? n * 60 * MINUTE : m[2] === 'm' ? n * MINUTE : m[2] === 's' ? n * 1000 : n;
  }
  return total;
}

/** Reads an interval as the hub does (maintenance.ParseInterval): "90m", "6h", "7d"; ms, or an error. */
export function parseInterval(raw: string): { ms: number } | { error: string } {
  const s = raw.trim();
  let ms: number;
  const days = /^(\d+)d$/.exec(s);
  if (days) ms = Number(days[1]) * 24 * 60 * MINUTE;
  else if (s.endsWith('d')) return { error: 'Whole days ("7d") or a duration ("6h", "90m").' };
  else ms = parseGoDuration(s);
  if (!Number.isFinite(ms)) return { error: 'Whole days ("7d") or a duration ("6h", "90m").' };
  if (ms < MIN_INTERVAL || ms > MAX_INTERVAL) return { error: 'Between 1m and 30d.' };
  return { ms };
}

/** Writes an interval as the hub does (maintenance.FormatInterval): "7d", "6h", "90m", "1h30m". */
export function formatInterval(ms: number): string {
  if (ms > 0 && ms % (24 * 60 * MINUTE) === 0) return `${ms / (24 * 60 * MINUTE)}d`;
  if (ms <= 0 || ms % MINUTE !== 0) return `${ms / 1000}s`;
  const h = Math.floor(ms / (60 * MINUTE));
  const m = (ms % (60 * MINUTE)) / MINUTE;
  if (h === 0) return `${m}m`;
  if (m === 0) return `${h}h`;
  return `${h}h${m}m`;
}

export function verdictLabel(v: Verdict | undefined): string {
  if (!v) return 'not run yet';
  switch (v) {
    case 'ok':
      return 'ok';
    case 'warn':
      return 'warning';
    case 'fail':
      return 'failing';
    case 'error':
      return 'could not measure';
  }
}

export function verdictTone(v: Verdict | undefined): DeployTone {
  if (!v) return 'muted';
  switch (v) {
    case 'ok':
      return 'ok';
    case 'warn':
      return 'waiting';
    case 'fail':
      return 'bad';
    case 'error':
      return 'muted';
  }
}

/** The form a person fills in, every field as typed (numbers as text: empty means the default). */
export interface ScheduleForm {
  kind: MaintenanceKind;
  /** "hub" or a machine's id. */
  machine: string;
  interval: string;
  enabled: boolean;
  path: string;
  warnPercent: string;
  failPercent: string;
  warnFreeGiB: string;
  failFreeGiB: string;
  address: string;
  serverName: string;
  warnDays: string;
  failDays: string;
  backupFrom: 'dir' | 'repo';
  dir: string;
  repo: string;
  warnHours: string;
  failHours: string;
  warnCount: string;
  failCount: string;
  driftRepo: string;
  driftEnvironment: string;
}

export function emptyForm(kind: MaintenanceKind = 'disk'): ScheduleForm {
  return {
    kind,
    machine: runsOn(kind).hub ? 'hub' : '',
    interval: '',
    enabled: true,
    path: '',
    warnPercent: '',
    failPercent: '',
    warnFreeGiB: '',
    failFreeGiB: '',
    address: '',
    serverName: '',
    warnDays: '',
    failDays: '',
    backupFrom: 'dir',
    dir: '',
    repo: '',
    warnHours: '',
    failHours: '',
    warnCount: '',
    failCount: '',
    driftRepo: '',
    driftEnvironment: '',
  };
}

const str = (n: number | undefined) => (n === undefined || n === 0 ? '' : String(n));

/** A schedule's form to edit it. */
export function formOf(s: ScheduleView): ScheduleForm {
  const f = emptyForm(s.kind);
  f.machine = s.machine_id || 'hub';
  f.interval = s.interval;
  f.enabled = s.enabled;
  if (s.disk) {
    f.path = s.disk.path ?? '';
    f.warnPercent = str(s.disk.warn_percent);
    f.failPercent = str(s.disk.fail_percent);
    f.warnFreeGiB = str(s.disk.warn_free_gib);
    f.failFreeGiB = str(s.disk.fail_free_gib);
  }
  if (s.tls) {
    f.address = s.tls.address;
    f.serverName = s.tls.server_name ?? '';
    f.warnDays = str(s.tls.warn_days);
    f.failDays = str(s.tls.fail_days);
  }
  if (s.backup) {
    f.backupFrom = s.backup.repo ? 'repo' : 'dir';
    f.dir = s.backup.dir ?? '';
    f.repo = s.backup.repo ?? '';
    f.warnHours = str(s.backup.warn_hours);
    f.failHours = str(s.backup.fail_hours);
  }
  if (s.updates) {
    f.warnCount = str(s.updates.warn_count);
    f.failCount = str(s.updates.fail_count);
  }
  if (s.drift) {
    f.driftRepo = s.drift.repo;
    f.driftEnvironment = s.drift.environment;
  }
  return f;
}

export type FormErrors = Partial<Record<keyof ScheduleForm, string>>;

function num(raw: string, fallback: number): number {
  const t = raw.trim();
  return t === '' ? fallback : Number(t);
}

function isAbsolute(p: string): boolean {
  return p.startsWith('/') || /^[A-Za-z]:[\\/]/.test(p);
}

/** Checks a form as the hub will (maintenance's normalize), so a person sees why before saving. */
export function validateForm(f: ScheduleForm): FormErrors {
  const e: FormErrors = {};
  const where = runsOn(f.kind);
  if (f.machine === 'hub' ? !where.hub : !f.machine ? true : !where.machine) {
    e.machine = where.hub && !where.machine ? 'This check runs on the hub.' : where.machine && !where.hub ? 'Pick a machine (a Linux machine).' : 'Pick where it runs.';
  }
  if (f.interval.trim()) {
    const iv = parseInterval(f.interval);
    if ('error' in iv) e.interval = iv.error;
  }
  const whole = (raw: string, key: keyof ScheduleForm, label: string) => {
    if (raw.trim() && (!Number.isInteger(Number(raw)) || Number(raw) < 0)) e[key] = `${label} is a whole number, 0 or more.`;
  };
  switch (f.kind) {
    case 'disk': {
      const w = num(f.warnPercent, DEFAULTS.disk.warn_percent);
      const x = num(f.failPercent, DEFAULTS.disk.fail_percent);
      if (!Number.isFinite(w) || w < 0 || w > 100) e.warnPercent = 'A percentage between 0 and 100.';
      if (!Number.isFinite(x) || x < 0 || x > 100) e.failPercent = 'A percentage between 0 and 100.';
      else if (!e.warnPercent && w > x) e.warnPercent = `Warn at ${w}% is above fail at ${x}%.`;
      const wf = num(f.warnFreeGiB, 0);
      const ff = num(f.failFreeGiB, 0);
      if (!Number.isFinite(wf) || wf < 0) e.warnFreeGiB = 'Not negative.';
      if (!Number.isFinite(ff) || ff < 0) e.failFreeGiB = 'Not negative.';
      else if (wf > 0 && ff > wf) e.failFreeGiB = `Fail under ${ff} GiB is above warn under ${wf} GiB.`;
      if (f.path.trim() && !isAbsolute(f.path.trim())) e.path = 'An absolute path (/var, C:\\).';
      break;
    }
    case 'tls': {
      const a = f.address.trim();
      if (!a) e.address = 'An https URL or host:port.';
      else if (/\s/.test(a) || (/^[a-z]+:\/\//i.test(a) && !/^https:\/\//i.test(a))) e.address = 'An https URL or host:port.';
      whole(f.warnDays, 'warnDays', 'Warn days');
      whole(f.failDays, 'failDays', 'Fail days');
      if (!e.warnDays && !e.failDays && num(f.failDays, DEFAULTS.tls.fail_days) > num(f.warnDays, DEFAULTS.tls.warn_days)) {
        e.failDays = 'Fail days are at most warn days.';
      }
      break;
    }
    case 'backup': {
      if (f.backupFrom === 'dir') {
        if (!f.dir.trim()) e.dir = 'The directory `syre backup` writes to, on the hub.';
        else if (!isAbsolute(f.dir.trim())) e.dir = 'An absolute path.';
      } else if (!f.repo.trim()) e.repo = 'A hosted repo of the project with a mirror.';
      whole(f.warnHours, 'warnHours', 'Warn hours');
      whole(f.failHours, 'failHours', 'Fail hours');
      if (!e.warnHours && !e.failHours && num(f.warnHours, DEFAULTS.backup.warn_hours) > num(f.failHours, DEFAULTS.backup.fail_hours)) {
        e.warnHours = 'Warn hours are at most fail hours.';
      }
      break;
    }
    case 'updates':
      whole(f.warnCount, 'warnCount', 'Warn count');
      whole(f.failCount, 'failCount', 'Fail count');
      if (!e.warnCount && !e.failCount && num(f.warnCount, DEFAULTS.updates.warn_count) > num(f.failCount, DEFAULTS.updates.fail_count)) {
        e.warnCount = 'Warn count is at most fail count.';
      }
      break;
    case 'drift':
      if (!f.driftRepo.trim()) e.driftRepo = 'The repo whose runbook was applied.';
      if (!f.driftEnvironment.trim()) e.driftEnvironment = 'The environment it was applied to.';
      break;
  }
  return e;
}

const opt = (raw: string): number | undefined => (raw.trim() === '' ? undefined : Number(raw.trim()));

/** The kind's parameters a form says (empty thresholds left out: the hub fills in its defaults). */
export function paramsOf(f: ScheduleForm): MaintenanceParams {
  const clean = <T extends object>(o: T): T =>
    Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined && v !== '')) as T;
  switch (f.kind) {
    case 'disk':
      return {
        disk: clean({
          path: f.path.trim() || undefined,
          warn_percent: opt(f.warnPercent),
          fail_percent: opt(f.failPercent),
          warn_free_gib: opt(f.warnFreeGiB),
          fail_free_gib: opt(f.failFreeGiB),
        }) as DiskParams,
      };
    case 'tls':
      return {
        tls: clean({
          address: f.address.trim(),
          server_name: f.serverName.trim() || undefined,
          warn_days: opt(f.warnDays),
          fail_days: opt(f.failDays),
        }) as TLSParams,
      };
    case 'backup':
      return {
        backup: clean({
          dir: f.backupFrom === 'dir' ? f.dir.trim() : undefined,
          repo: f.backupFrom === 'repo' ? f.repo.trim() : undefined,
          warn_hours: opt(f.warnHours),
          fail_hours: opt(f.failHours),
        }) as BackupParams,
      };
    case 'updates':
      return { updates: clean({ warn_count: opt(f.warnCount), fail_count: opt(f.failCount) }) as UpdatesParams };
    case 'drift':
      return { drift: { repo: f.driftRepo.trim(), environment: f.driftEnvironment.trim() } };
  }
}

/** A new schedule's request from its form. */
export function requestOf(projectId: string, f: ScheduleForm): ScheduleRequest {
  const req: ScheduleRequest = { project: projectId, kind: f.kind, enabled: f.enabled, ...paramsOf(f) };
  if (f.machine && f.machine !== 'hub') req.machine = f.machine;
  if (f.interval.trim()) req.interval = f.interval.trim();
  return req;
}

/** An edit's change from its form: where, how often, enabled, and the kind's parameters. */
export function changeOf(f: ScheduleForm): ScheduleChange {
  const c: ScheduleChange = { machine: f.machine || 'hub', enabled: f.enabled, ...paramsOf(f) };
  if (f.interval.trim()) c.interval = f.interval.trim();
  return c;
}

/** A disk measure's used share, as the hub computes it. */
export function usedPercent(d: DiskMeasure): number {
  if (!d.total_bytes) return 0;
  const free = Math.min(d.free_bytes, d.total_bytes);
  return ((d.total_bytes - free) * 100) / d.total_bytes;
}
