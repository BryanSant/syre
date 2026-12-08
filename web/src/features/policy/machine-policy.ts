import {
  type AgentCli,
  type AgentPinDraft,
  pinDrafts,
  pinsFromDrafts,
  pinsText,
} from '../../core/models/agent-update.models';
import { MachinePolicy, MachineRole, WorkClass } from '../../core/models/syre.models';

/** Machine policy in the PWA (SYR-V4RER): pure helpers for the editor and the audit log. */

export const WORK_CLASSES: readonly { id: WorkClass; label: string }[] = [
  { id: 'chat', label: 'Agent chats' },
  { id: 'task', label: 'Tasks and terminals' },
  { id: 'issue', label: 'Issue runs' },
  { id: 'pipeline', label: 'Pipeline runs' },
  { id: 'deploy', label: 'Deploys' },
];

/**
 * The work a machine in role runs when its policy lists none (mirrors
 * internal/policy.DefaultAllowedWork): dedicated everything, interactive everything but
 * deploys, serving deploys only, control_only nothing.
 */
export function roleWork(role: MachineRole | '' | undefined): WorkClass[] {
  switch (role) {
    case 'control_only':
      return [];
    case 'serving':
      return ['deploy'];
    case 'interactive':
      return ['chat', 'task', 'issue', 'pipeline'];
    default:
      return WORK_CLASSES.map((c) => c.id);
  }
}

/**
 * The work classes role may be allowed at all: a serving machine never runs agent or
 * pipeline work, and control_only runs nothing whatever its list says.
 */
export function roleAllows(role: MachineRole | '' | undefined, work: WorkClass): boolean {
  if (role === 'control_only') return false;
  if (role === 'serving') return work === 'deploy';
  return true;
}

/** The work classes p lets its machine run: its own list, else its role's defaults. */
export function allowedWork(p: MachinePolicy | undefined | null): WorkClass[] {
  return p?.allowed_work?.length ? [...p.allowed_work] : roleWork(p?.role);
}

export const DAYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'] as const;

export interface QuietWindowDraft {
  start: string;
  end: string;
  days: string[];
}

/** The editor's fields: numbers as strings so an empty box means "no limit". */
export interface PolicyDraft {
  sharePct: number;
  boostWhenAway: boolean;
  awaySharePct: number;
  awayAfterS: number;
  maxSessions: string;
  maxLoadAvg: string;
  reserveCpu: string;
  minFreeRamMb: string;
  reserveRamMb: string;
  /** Admit automatic work by these limits only (admission: limits). */
  admitByLimits: boolean;
  quietHours: QuietWindowDraft[];
  timeZone: string;
  /** Empty: the role's defaults. */
  allowedWork: WorkClass[];
  /** Each agent's pin on this machine ('unpinned': the fleet's setting). */
  agentUpdatePin: Record<AgentCli, AgentPinDraft>;
}

export function browserTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
  } catch {
    return 'UTC';
  }
}

/** IANA zones for the picker (the browser's list, else just the browser's zone and UTC). */
export function timeZones(): string[] {
  const own = browserTimeZone();
  try {
    const list =
      (Intl as unknown as { supportedValuesOf?: (k: string) => string[] }).supportedValuesOf?.(
        'timeZone',
      ) ?? [];
    const all = new Set([own, 'UTC', ...list]);
    return [...all];
  } catch {
    return [own, 'UTC'];
  }
}

const num = (v: number | undefined): string => (v ? String(v) : '');

export function draftFromPolicy(p: MachinePolicy | undefined | null): PolicyDraft {
  return {
    sharePct: p?.share_pct ?? 100,
    boostWhenAway: !!p?.boost_when_away,
    awaySharePct: p?.away_share_pct ?? 100,
    awayAfterS: p?.away_after_s ?? 300,
    maxSessions: num(p?.max_sessions),
    maxLoadAvg: num(p?.max_loadavg),
    reserveCpu: num(p?.reserve_cpu),
    minFreeRamMb: num(p?.min_free_ram_mb),
    reserveRamMb: num(p?.reserve_ram_mb),
    admitByLimits: p?.admission === 'limits',
    quietHours: (p?.quiet_hours ?? []).map((w) => ({
      start: w.start,
      end: w.end,
      days: [...(w.days ?? [])],
    })),
    timeZone: p?.time_zone || browserTimeZone(),
    allowedWork: [...(p?.allowed_work ?? [])],
    agentUpdatePin: pinDrafts(p?.agent_update_pin),
  };
}

/**
 * The policy to PUT, keeping fields the editor does not show (role), or the first problem
 * found before asking the hub (which validates again). Allowed work equal to the role's
 * defaults is stored as none, so a later role change brings that role's defaults.
 */
export function policyFromDraft(
  d: PolicyDraft,
  keep: MachinePolicy | undefined | null,
): { policy?: MachinePolicy; error?: string } {
  const out: MachinePolicy = { ...(keep ?? {}) };
  if (d.sharePct >= 0 && d.sharePct < 100) {
    out.share_pct = Math.round(d.sharePct);
  } else {
    delete out.share_pct;
  }
  if (d.boostWhenAway) {
    out.boost_when_away = true;
    out.away_share_pct = d.awaySharePct || 100;
    out.away_after_s = d.awayAfterS || 300;
  } else {
    delete out.boost_when_away;
    delete out.away_share_pct;
    delete out.away_after_s;
  }
  const fields: [keyof MachinePolicy, string, string, boolean][] = [
    ['max_sessions', d.maxSessions, 'Max sessions', true],
    ['max_loadavg', d.maxLoadAvg, 'Max load average', false],
    ['reserve_cpu', d.reserveCpu, 'Cores kept for you', false],
    ['min_free_ram_mb', d.minFreeRamMb, 'Free RAM', true],
    ['reserve_ram_mb', d.reserveRamMb, 'Reserved RAM', true],
  ];
  for (const [key, raw, label, whole] of fields) {
    const s = raw.trim();
    if (!s) {
      delete out[key];
      continue;
    }
    const n = Number(s);
    if (!Number.isFinite(n) || n < 0 || (whole && !Number.isInteger(n)))
      return { error: `${label} must be ${whole ? 'a whole number' : 'a number'}, 0 or more` };
    if (n === 0) delete out[key];
    else (out as Record<string, unknown>)[key] = n;
  }
  if (d.admitByLimits) out.admission = 'limits';
  else delete out.admission;
  const hhmm = /^([01]\d|2[0-3]):[0-5]\d$/;
  const windows = d.quietHours.filter((w) => w.start || w.end);
  for (const w of windows) {
    if (!hhmm.test(w.start) || !hhmm.test(w.end))
      return { error: 'Quiet hours need a start and an end as HH:MM' };
    if (w.start === w.end) return { error: 'A quiet window needs different start and end times' };
  }
  if (windows.length) {
    out.quiet_hours = windows.map((w) =>
      w.days.length && w.days.length < 7
        ? { start: w.start, end: w.end, days: DAYS.filter((x) => w.days.includes(x)) }
        : { start: w.start, end: w.end },
    );
    out.time_zone = d.timeZone || browserTimeZone();
  } else {
    delete out.quiet_hours;
    delete out.time_zone;
  }
  const work = WORK_CLASSES.map((c) => c.id).filter((id) => d.allowedWork.includes(id) && roleAllows(out.role, id));
  const defaults = roleWork(out.role);
  const same = work.length === defaults.length && work.every((w) => defaults.includes(w));
  if (work.length && !same) out.allowed_work = work;
  else delete out.allowed_work;
  const pins = pinsFromDrafts(d.agentUpdatePin);
  if ('error' in pins) return { error: pins.error };
  if (Object.keys(pins.pins).length) out.agent_update_pin = pins.pins;
  else delete out.agent_update_pin;
  return { policy: out };
}

function quietText(p: MachinePolicy): string {
  if (!p.quiet_hours?.length) return 'none';
  return (
    p.quiet_hours
      .map((w) => `${w.start}–${w.end}${w.days?.length ? ' ' + w.days.join(',') : ''}`)
      .join('; ') + (p.time_zone ? ` (${p.time_zone})` : '')
  );
}

const LABELS: [string, (p: MachinePolicy) => string][] = [
  ['Role', (p) => p.role || 'dedicated'],
  ['Max sessions', (p) => (p.max_sessions ? String(p.max_sessions) : 'no limit')],
  ['Max load average', (p) => (p.max_loadavg ? String(p.max_loadavg) : 'no limit')],
  ['Cores kept', (p) => (p.reserve_cpu ? String(p.reserve_cpu) : 'none')],
  ['Free RAM', (p) => (p.min_free_ram_mb ? `${p.min_free_ram_mb} MB` : 'none')],
  ['Reserved RAM', (p) => (p.reserve_ram_mb ? `${p.reserve_ram_mb} MB` : 'none')],
  ['Admission', (p) => (p.admission === 'limits' ? 'by limits only' : 'measured')],
  ['Quiet hours', quietText],
  ['Allowed work', (p) => (p.allowed_work?.length ? p.allowed_work.join(', ') : 'role defaults')],
  ['Workspace roots', (p) => (p.workspace_roots?.length ? p.workspace_roots.join(', ') : 'auto-detected')],
  ['Agent pins', (p) => pinsText(p.agent_update_pin)],
];

/**
 * Validates one per-machine workspace root path before saving to the hub
 * (mirrors internal/policy.ValidateWorkspaceRoot).
 */
export function validateWorkspaceRoot(raw: string): string | null {
  const s = raw.trim();
  if (!s) return 'Workspace root cannot be empty';
  const norm = s.replace(/\\/g, '/');
  const trimmed = norm.replace(/\/+$/, '');
  if (!trimmed || trimmed === '~' || trimmed === '.' || trimmed === '..') {
    return 'Workspace root is too broad; specify a workspace directory (e.g. ~/Projects, ~/src, or D:\\code)';
  }
  if (/^[A-Za-z]:$/.test(trimmed)) {
    return 'Workspace root cannot be a drive root';
  }
  if (norm.split('/').includes('..')) {
    return 'Workspace root cannot contain ".."';
  }
  return null;
}

/** "Max sessions: no limit → 2" for each field a machine.policy audit entry changed. */
export function policyChangeLines(metaJson: string | undefined): string[] {
  if (!metaJson) return [];
  let meta: { before?: MachinePolicy; after?: MachinePolicy };
  try {
    meta = JSON.parse(metaJson);
  } catch {
    return [];
  }
  const before = meta.before ?? {};
  const after = meta.after ?? {};
  const out: string[] = [];
  for (const [label, fmt] of LABELS) {
    const a = fmt(before);
    const b = fmt(after);
    if (a !== b) out.push(`${label}: ${a} → ${b}`);
  }
  return out;
}
