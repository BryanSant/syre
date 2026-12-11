import { ACTIVITY_READY_LABEL, ActivityState, LoadCause, SessionActivity, SubagentState, WorkerLoad, activeAgentNodes, agentStateOfNode, shellCounts } from '../core/models/activity.models';
import { loadLevelOf } from '../core/state/activity-logic';
import { ControlLabel } from '../core/state/work-logic';
import { AGENT_MARKS } from './agent-marks';
import { formatDuration } from './duration';

/**
 * The activity spinner (signed-off design, style A): the avatar fill is the machine and how
 * hot it runs, the ring around it is what the agent is doing. Pure helpers here; the
 * component is shared/activity-spinner.component.ts.
 */

/**
 * The ring states: the eight activity states, with blocked split into held and "you", and
 * working split off as waiting when the parent only waits on its sub-agents.
 */
export type SpinnerState = 'thinking' | 'working' | 'waiting' | 'speaking' | 'asking' | 'held' | 'you' | 'queued' | 'idle' | 'done' | 'error';

/** Shells and sub-agents drawn around the ring (badge and orbiting dots). */
export interface SpinnerDetail {
  shells: number;
  shellsBusy: number;
  /** Sub-agent states, in start order. */
  subs: SubagentState[];
}

/** At most this many sub-agent dots orbit the ring; the rest show as "+N". */
const MAX_DOTS = 4;

/** One session's own CPU and memory use, shown in its spinner tooltip. */
export interface SpinnerUsage {
  /** Cumulative CPU% across the session's process tree (100 per core). */
  cpuPercent: number;
  /** Worker core count used to normalize CPU% into % of the machine. */
  cpuCores?: number;
  /** Resident memory in MiB across the session's process tree. */
  rssMb: number;
}

/** One machine as the avatar shows it. */
export interface SpinnerMachine {
  name: string;
  /** 0..1, or null when unknown (offline, no heartbeat yet). */
  load: number | null;
  cause?: LoadCause | string;
  /** The machine's OS (darwin, windows, linux), for the OS mark (osMark spinners). */
  os?: string;
}

/** The icon of a machine's OS mark ("os-darwin", "os-windows", "os-linux"); "" for others. */
export function osMarkIcon(os: string | undefined): string {
  const o = (os ?? '').toLowerCase();
  if (o === 'darwin' || o === 'macos') return 'os-darwin';
  if (o === 'windows') return 'os-windows';
  if (o === 'linux') return 'os-linux';
  return '';
}

/** The word shown next to (and spoken for) each state; colour is never the only signal. */
export const SPINNER_WORDS: Record<SpinnerState, string> = {
  thinking: 'thinking',
  working: 'working',
  waiting: 'waiting on sub-agents',
  speaking: 'outputting',
  asking: 'asks you',
  held: 'held',
  you: 'you have control',
  queued: 'queued',
  idle: 'idle',
  done: 'done',
  error: 'error',
};

/** Text colour of the line next to a spinner, by state (≥ 4.5:1 on chrome in both themes). */
export const SPINNER_LABEL_COLORS: Record<SpinnerState, string> = {
  thinking: 'var(--sy-thinking-pink)',
  working: 'var(--sy-blue)',
  waiting: 'var(--sy-text-muted)',
  speaking: 'var(--sy-green)',
  asking: 'var(--sy-amber)',
  held: 'var(--sy-blue)',
  you: 'var(--sy-blue)',
  queued: 'var(--sy-text-muted)',
  idle: 'var(--sy-text-muted)',
  done: 'var(--sy-text-muted)',
  error: 'var(--sy-red)',
};

/**
 * The ring state for a session from its activity and its control annunciator. A sub-agent
 * asking turns the whole ring amber (asking); a parent that only waits on its sub-agents
 * (or finished its own turn while background sub-agents keep running) shows a plain grey
 * ring (waiting) and lets the dots carry the motion.
 */
export function spinnerStateOf(activity: Pick<SessionActivity, 'state' | 'waiting' | 'nodes'> | undefined, control?: ControlLabel): SpinnerState {
  if (control === 'YOU') return 'you';
  if (control === 'HELD' || control === 'SUSPENDED') return 'held';
  const s: ActivityState = activity?.state ?? 'done';
  if (s === 'blocked') return 'held';
  const subs = activeAgentNodes(activity);
  if (subs.some((x) => x.state === 'asking') && s !== 'error' && s !== 'queued') return 'asking';
  if (s === 'done' && subs.length > 0) return 'waiting';
  if (control === 'IDLE' && s === 'done') return 'idle';
  if (s === 'done' || s === 'error' || s === 'queued') return s;
  if (s === 'working' && activity?.waiting) return 'waiting';
  return s;
}

/** The shells and sub-agents of a session for its spinner; null when it has none. */
export function spinnerDetailOf(a: Pick<SessionActivity, 'state' | 'nodes'> | undefined | null): SpinnerDetail | null {
  if (!a) return null;
  const { shells, busy } = shellCounts(a);
  const subs = activeAgentNodes(a).map((n) => agentStateOfNode(n.state));
  if (!shells && !subs.length) return null;
  return { shells, shellsBusy: busy, subs };
}

/**
 * The counts a queue line mentions: "2 agents · 3 shells" (with "left running"
 * once the session is done). '' when none.
 */
function detailPhrase(d: SpinnerDetail | null | undefined, done = false): string {
  if (!d) return '';
  const parts: string[] = [];
  if (d.subs.length) parts.push(`${d.subs.length} ${d.subs.length === 1 ? 'agent' : 'agents'}`);
  if (d.shells) parts.push(`${d.shells} ${d.shells === 1 ? 'shell' : 'shells'}${done ? ' left running' : ''}`);
  return parts.join(' · ');
}

/**
 * A line's now text with its shells and sub-agents: a generic phrase ("thinking…",
 * "waiting on sub-agents") gives way to the counts, anything specific keeps them after it.
 */
export function withDetail(now: string, state: SpinnerState, d: SpinnerDetail | null | undefined): string {
  const counts = detailPhrase(d, state === 'done' || state === 'error');
  if (!counts || state === 'asking') return now;
  if (!now || now === 'thinking…' || now === 'waiting on sub-agents' || now === 'working') return counts;
  return `${now} · ${counts}`;
}

/** "2 agents · 3 shells (2 busy)" ('' when none); counts appear only when non-zero. */
export function describeDetail(d: SpinnerDetail | null | undefined): string {
  if (!d) return '';
  const parts: string[] = [];
  if (d.subs.length) parts.push(`${d.subs.length} ${d.subs.length === 1 ? 'agent' : 'agents'}`);
  if (d.shells) parts.push(`${d.shells} ${d.shells === 1 ? 'shell' : 'shells'}${d.shellsBusy ? ` (${d.shellsBusy} busy)` : ''}`);
  return parts.join(' · ');
}

/** The orbiting dots: up to MAX_DOTS, evenly spread, plus how many more there are. */
export function orbitDots(subs: readonly SubagentState[]): { dots: Array<{ state: SubagentState; angle: number }>; more: number } {
  const shown = subs.slice(0, MAX_DOTS);
  const step = shown.length ? 360 / shown.length : 0;
  return { dots: shown.map((state, k) => ({ state, angle: Math.round(k * step + 30) })), more: Math.max(0, subs.length - MAX_DOTS) };
}

/** Two-letter machine initials: "mini-pc" → "mp", "desk" → "dk", "mac" → "mc". */
export function machineInitials(name: string): string {
  const clean = (name || '').trim().toLowerCase();
  if (!clean) return '··';
  const parts = clean.split(/[^a-z0-9]+/).filter(Boolean);
  if (parts.length >= 2) return parts[0][0] + parts[1][0];
  const w = parts[0] ?? clean;
  return w.length <= 2 ? w : w[0] + w[w.length - 1];
}

/** Load gradient stops and drift period (seconds) by score: cool blue/teal → amber → red. */
const LOAD_STOPS: ReadonlyArray<[number, [string, string, string], number]> = [
  [0.2, ['#1e3a8a', '#1d4ed8', '#0e7490'], 14],
  [0.4, ['#1d4ed8', '#0e7490', '#0f766e'], 12],
  [0.6, ['#0f766e', '#0e7490', '#a16207'], 10],
  [0.75, ['#a16207', '#b45309', '#0f766e'], 8],
  [0.9, ['#c2410c', '#dc2626', '#b45309'], 6],
  [1.01, ['#dc2626', '#9f1239', '#ea580c'], 4.5],
];

function stopFor(h: number): [number, [string, string, string], number] {
  return LOAD_STOPS.find(([t]) => h < t) ?? LOAD_STOPS[LOAD_STOPS.length - 1];
}

/** The drifting gradient for a load score (the animation itself is in CSS). */
export function loadFill(h: number | null): { background: string; drift: string } {
  if (h == null) return { background: '#3a3c42', drift: '0s' };
  const [, c, s] = stopFor(h);
  return { background: `linear-gradient(120deg, ${c[0]}, ${c[1]}, ${c[2]}, ${c[0]})`, drift: `${s}s` };
}

/** One solid colour for a load score (load strip cells); null = no data. */
export function loadSolid(h: number | null): string | null {
  if (h == null) return null;
  return stopFor(h)[1][1];
}

/** Short human-readable agent name ("Antigravity", "Claude", "Terminal"). */
export function agentDisplayName(agent: string | undefined): string {
  if (!agent) return '';
  if (agent === 'shell' || agent === 'terminal') return 'Terminal';
  const label = AGENT_MARKS[agent]?.label;
  if (label) return label.replace(/\s*\([^)]*\)\s*$/, '');
  return agent;
}

/** "light" / "medium" / "heavy" text colour (≥ 4.5:1). */
export function loadTextColor(h: number | null): string {
  if (h == null) return 'var(--sy-text-muted)';
  const l = loadLevelOf(h);
  return l === 'light' ? 'var(--sy-load-light)' : l === 'medium' ? 'var(--sy-load-medium)' : 'var(--sy-load-heavy)';
}

/** "desk · medium 55% · cpu" (or "desk · no load data"). */
export function describeMachine(m: SpinnerMachine): string {
  if (m.load == null) return `${m.name} · no load data`;
  return `${m.name} · ${loadLevelOf(m.load)} ${Math.round(m.load * 100)}%${m.cause ? ` · ${m.cause}` : ''}`;
}

function formatUsageMem(mb: number): string {
  if (mb >= 1024) return `${(mb / 1024).toFixed(mb >= 10240 ? 0 : 1)} GB`;
  return `${Math.round(mb)} MB`;
}

/** "24% CPU · 1.2 GB" (or "2.4 cores · 1.2 GB" when core count is unknown); '' when absent. */
export function describeUsage(u: SpinnerUsage | null | undefined): string {
  if (!u) return '';
  const parts: string[] = [];
  if (u.cpuCores && u.cpuCores > 0) {
    const pct = Math.max(0, Math.min(100, Math.round(u.cpuPercent / u.cpuCores)));
    parts.push(`${pct}% CPU`);
  } else {
    parts.push(`${(Math.max(0, u.cpuPercent) / 100).toFixed(1)} cores`);
  }
  if (u.rssMb > 0) parts.push(formatUsageMem(u.rssMb));
  return parts.join(' · ');
}

/**
 * Focused activity tooltip for an agent-in-load-circle spinner:
 * "Antigravity · thinking · 3 shells (2 busy) · 2 sub-agents · on desk · 24% CPU · 1.2 GB"
 * (the machine it runs on, when it has one, before its share of that machine).
 */
export function describeActivity(
  state: SpinnerState,
  opts: {
    coarse?: boolean;
    tps?: number;
    agent?: string;
    detail?: SpinnerDetail | null;
    machine?: string;
    usage?: SpinnerUsage | null;
  } = {},
): string {
  let word = SPINNER_WORDS[state];
  if (state === 'speaking' && opts.tps) word += ` ${Math.round(opts.tps)} tok/s`;
  if (opts.coarse) word += ' (observed, coarse)';
  const who = agentDisplayName(opts.agent);
  const where = opts.machine ? `on ${opts.machine}` : '';
  return [who, word, describeDetail(opts.detail), where, describeUsage(opts.usage)].filter(Boolean).join(' · ');
}

/**
 * The hover text and accessible name: "desk · medium 55% · cpu — thinking · 3 shells (2
 * busy) · 2 sub-agents" (the machine, then what the agent does).
 */
export function describeSpinner(
  state: SpinnerState,
  machines: readonly SpinnerMachine[],
  opts: { coarse?: boolean; tps?: number; agent?: string; detail?: SpinnerDetail | null } = {},
): string {
  let word = SPINNER_WORDS[state];
  if (state === 'speaking' && opts.tps) word += ` ${Math.round(opts.tps)} tok/s`;
  if (opts.coarse) word += ' (observed, coarse)';
  const who = opts.agent ? `${opts.agent} ` : '';
  const what = [`${who}${word}`.trim(), describeDetail(opts.detail)].filter(Boolean).join(' · ');
  if (!machines.length) return state === 'queued' ? `${what} · not placed yet` : what;
  return `${machines.map(describeMachine).join(' + ')} — ${what}`;
}

/** The machine (or the whole fleet) as the avatar shows it, from its name and load. */
export function spinnerMachine(
  name: string,
  load: { score: number; cause?: WorkerLoad['cause'] } | undefined | null,
  os?: string,
): SpinnerMachine {
  return { name, load: load ? load.score : null, cause: load?.cause, ...(os ? { os } : {}) };
}

/** Speaking ripple period: faster with more output (1.5 s idle → 0.5 s at 80 tok/s). */
export function rippleSeconds(tps: number | undefined): number {
  const t = Math.max(0, Math.min(tps ?? 40, 80));
  return Math.round((1.5 - t / 80) * 100) / 100;
}

/**
 * Compact elapsed duration for long-running states (e.g. "45s", "2m", "1h 5m").
 * Returns '' under 30 s so normal fast transitions stay uncluttered.
 */
/**
 * A wire time in epoch ms, 0 when it is unknown: absent, unparseable, or Go's zero time
 * ("0001-01-01T00:00:00Z", which parses to a large negative number). An age is shown only
 * from a known time, never "739955d".
 */
export function epochMs(iso: string | null | undefined): number {
  const t = Date.parse(iso ?? '');
  return Number.isFinite(t) && t > 0 ? t : 0;
}

export function formatElapsed(ms: number): string {
  return Number.isFinite(ms) && ms >= 30_000 ? formatDuration(ms, { coarse: true }) : '';
}

/** How long ago, for a line: '' under a minute, then "12m", "3h 5m", "17d 4h". */
function agoText(agoMs: number): string {
  const m = Math.max(0, Math.round(agoMs / 60_000));
  if (!m) return '';
  return m < 60 ? `${m}m` : formatDuration(m * 60_000, { coarse: true });
}

/**
 * What a line says when nothing more specific is known (no narration, no tool label): the
 * activity itself, instead of repeating the title. '' keeps the caller's text.
 */
export function activityPhrase(state: SpinnerState, tps: number | undefined, label: string | undefined, agoMs: number): string {
  switch (state) {
    case 'thinking':
      return 'thinking…';
    case 'waiting':
      return 'waiting on sub-agents';
    case 'speaking':
      return tps ? `outputting · ${Math.round(tps)} tok/s` : 'outputting…';
    case 'working':
      return label || 'working';
    case 'idle': {
      if (label === ACTIVITY_READY_LABEL) return 'ready';
      const ago = agoText(agoMs);
      return ago ? `idle · last turn ${ago} ago` : 'idle';
    }
    case 'done': {
      const ago = agoText(agoMs);
      return `${label && label !== ACTIVITY_READY_LABEL ? `${label} · ` : ''}done ${ago ? `${ago} ago` : 'just now'}`;
    }
    case 'held':
      return label || 'held';
    case 'asking':
      // A sub-agent's question already names who asks.
      return label ? (label.startsWith('Sub-agent') ? label : `asks you: ${label}`) : 'asks you';
    default:
      return '';
  }
}
