import { ActivityNode, LoadHistory, LoadSample, ProjectGroup, WorkerLoad, activeAgentNodes, agentStateOfNode, isNodeFinished, shellCounts } from '../../core/models/activity.models';
import { MachineRole, PolicyDirective, Task, Worker } from '../../core/models/syre.models';
import { formatResetTime } from '../../core/models/agent-usage';
import { loadLevelOf } from '../../core/state/activity-logic';
import { WorkItem, countWorkerSlots, observedSessionCount, occupiesSlot } from '../../core/state/work-logic';
import { SessionActivity } from '../../core/models/activity.models';
import { terminalState } from '../work/queue-logic';
import { SpinnerDetail, SpinnerState, activityPhrase, epochMs, loadSolid, spinnerDetailOf, spinnerStateOf } from '../../shared/spinner-logic';
import { usageText, machineSpec } from '../../shared/machines/machine-specs';

/** Fleet view (signed-off "machines first" design): pure helpers; see fleet-view.component.ts. */

export type LoadRange = '12h' | '24h' | '3d' | '1w';

export const LOAD_RANGES: ReadonlyArray<{ id: LoadRange; label: string; title: string; ms: number }> = [
  { id: '12h', label: '12h', title: '12 hours', ms: 12 * 3600_000 },
  { id: '24h', label: '24h', title: '24 hours', ms: 24 * 3600_000 },
  { id: '3d', label: '3d', title: '3 days', ms: 3 * 86400_000 },
  { id: '1w', label: '1w', title: 'week', ms: 7 * 86400_000 },
];

/** Buckets in a machine's load strip. */
export const LOAD_STRIP_POINTS = 48;

/** A finished session stays on its machine's row this long. */
export const FLEET_DONE_MS = 5 * 60_000;

export type MachineBadge = 'RECONNECTING' | 'OFFLINE' | 'STARTING' | 'DRAINING' | 'FULL' | 'OBSERVED' | 'IDLE' | 'OK';

/** One policy badge on a machine row ("paused until 18:00"). */
export interface DirectiveBadge {
  id: string;
  text: string;
}

/** Local HH:MM, zero-padded so the text does not depend on locale formatting. */
function clockHHMM(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

/** "paused until 18:00", "throttled max 1", "drained". An open-ended directive has no clock. */
export function directiveBadgeText(d: PolicyDirective): string {
  const clock = d.until ? clockHHMM(d.until) : '';
  const tail = clock ? ` until ${clock}` : '';
  if (d.kind === 'machine.pause') return `paused${tail}`;
  if (d.kind === 'machine.drain') return `drained${tail}`;
  if (d.kind === 'machine.throttle') {
    const n = d.params?.max_concurrency;
    return (n == null ? 'throttled' : `throttled max ${n}`) + tail;
  }
  if (d.kind === 'machine.guardrails') return `guardrails ${guardrailLabel(d.params?.guardrails)}${tail}`;
  return d.kind;
}

/** "strict", "adaptive", "passthrough" for a guardrail mode. */
export function guardrailLabel(mode: string | undefined): string {
  if (mode === 'adaptive_strict') return 'strict';
  if (mode === 'hermetic_container') return 'container';
  return mode || 'auto';
}

/** Active machine.* directives for one worker. A past `until` no longer applies. */
export function activeMachineDirectives(directives: readonly PolicyDirective[] | undefined, workerId: string, now = Date.now()): PolicyDirective[] {
  return (directives ?? []).filter((d) => {
    if (d.target !== workerId || d.ended_at || !d.kind.startsWith('machine.')) return false;
    if (d.until) {
      const at = Date.parse(d.until);
      if (!Number.isNaN(at) && at <= now) return false;
    }
    return true;
  });
}

export function directiveBadges(directives: readonly PolicyDirective[] | undefined, workerId: string, now = Date.now()): DirectiveBadge[] {
  return activeMachineDirectives(directives, workerId, now).map((d) => ({ id: d.id, text: directiveBadgeText(d) }));
}

/** "Claude", "Codex", "Antigravity", or the name as stored. */
export function providerAgentLabel(name: string): string {
  switch (name.trim().toLowerCase()) {
    case 'claude':
      return 'Claude';
    case 'codex':
      return 'Codex';
    case 'grok':
      return 'Grok';
    case 'agy':
      return 'Antigravity';
    case 'copilot':
      return 'Copilot';
    case 'muse':
      return 'Muse';
    case 'mock':
      return 'Mock';
    default: {
      const n = name.trim();
      return n || 'Agent';
    }
  }
}

/**
 * "Codex disabled until Mon 4:07 AM → fallback Claude", or "Account claude2 disabled until
 * 4:07 PM". The day and clock follow the user's locale, with a day unless it's today
 * (SYR-H7Z9S: "04:07" alone was ambiguous days ahead).
 */
export function providerDirectiveText(d: PolicyDirective, now = Date.now()): string {
  const when = d.until ? formatResetTime(d.until, new Date(now)) : '';
  const tail = when ? ` until ${when}` : '';
  const fb = d.params?.fallback ? ` → fallback ${providerAgentLabel(d.params.fallback)}` : '';
  if (d.params?.scope === 'account') return `Account ${d.target} disabled${tail}${fb}`;
  return `${providerAgentLabel(d.target)} disabled${tail}${fb}`;
}

/** providerDirectiveText plus the directive's reason, for a tooltip. */
export function providerDirectiveTooltip(d: PolicyDirective, now = Date.now()): string {
  const reason = d.reason?.trim();
  return providerDirectiveText(d, now) + (reason ? ` · ${reason}` : '');
}

function directiveStillActive(d: PolicyDirective, now: number): boolean {
  if (d.ended_at) return false;
  if (d.until) {
    const at = Date.parse(d.until);
    if (!Number.isNaN(at) && at <= now) return false;
  }
  return true;
}

/** Active provider.disable directives. A past `until` no longer applies. */
export function providerDirectives(directives: readonly PolicyDirective[] | undefined, now = Date.now()): PolicyDirective[] {
  return (directives ?? []).filter((d) => d.kind === 'provider.disable' && directiveStillActive(d, now));
}

/** One line per active provider disable, for the fleet strip and the usage popover. */
export function providerDirectiveLines(directives: readonly PolicyDirective[] | undefined, now = Date.now()): string[] {
  return providerDirectives(directives, now).map((d) => providerDirectiveText(d, now));
}

/** Agent-wide disables for agents this machine has installed. Account disables stay in usage. */
export function providerBadgesForWorker(
  directives: readonly PolicyDirective[] | undefined,
  worker: { agents?: readonly string[] },
  now = Date.now(),
): DirectiveBadge[] {
  const agents = new Set((worker.agents ?? []).map((a) => a.toLowerCase()));
  return providerDirectives(directives, now)
    .filter((d) => d.params?.scope !== 'account' && agents.has(d.target.toLowerCase()))
    .map((d) => ({ id: d.id, text: providerDirectiveText(d, now) }));
}

/**
 * The provider disable that applies to one account: an account-scoped disable wins,
 * otherwise an agent-wide disable of that account's agent.
 */
export function accountProviderDirective(
  accountId: string,
  agent: string,
  directives: readonly PolicyDirective[] | undefined,
  now = Date.now(),
): PolicyDirective | undefined {
  const list = providerDirectives(directives, now);
  return (
    list.find((d) => d.params?.scope === 'account' && d.target === accountId) ??
    list.find((d) => d.params?.scope !== 'account' && d.target.toLowerCase() === agent.toLowerCase())
  );
}

/** The provider line for one account (accountProviderDirective's text); "" when none applies. */
export function accountProviderNote(accountId: string, agent: string, directives: readonly PolicyDirective[] | undefined, now = Date.now()): string {
  const d = accountProviderDirective(accountId, agent, directives, now);
  return d ? providerDirectiveText(d, now) : '';
}

/** An agent-wide disable of agent, for an agent with no account listed. */
export function agentProviderDirective(agent: string, directives: readonly PolicyDirective[] | undefined, now = Date.now()): PolicyDirective | undefined {
  return providerDirectives(directives, now).find((d) => d.params?.scope !== 'account' && d.target.toLowerCase() === agent.toLowerCase());
}

/**
 * A machine's state badge (grey baseline; amber only for FULL). FULL is the hub's
 * admission verdict (at its dynamic concurrency ceiling), not a fixed slot count.
 */
export function machineBadge(w: Worker, running: number, observed = 0): MachineBadge {
  if (w.reconnecting_after_sleep) return 'RECONNECTING';
  if (w.status !== 'online') return w.launch_state === 'starting' ? 'STARTING' : 'OFFLINE';
  if (w.drained) return 'DRAINING';
  if (w.admission?.state === 'full') return 'FULL';
  if (running === 0) return observed > 0 ? 'OBSERVED' : 'IDLE';
  return 'OK';
}

/** Megabytes with one decimal ("12.3 MB"). */
function mb(bytes: number): string {
  return `${(bytes / 1048576).toFixed(1)} MB`;
}

/**
 * What a machine row says about its outbound spool, when there is something to say: the
 * replay after an outage, a backlog not yet sent, a full spool. Undefined otherwise.
 */
export function spoolNote(w: Worker, now: number): string | undefined {
  const s = w.spool;
  if (!s) return undefined;
  if (s.full) return `spool full (${s.full_reason || 'over budget'}): vitals and activity are no longer kept`;
  if (s.replaying && s.replay_total) return `replaying ${s.replay_sent ?? 0} of ${s.replay_total} records from the outage`;
  if (s.oldest_unsent_at) {
    const age = now - Date.parse(s.oldest_unsent_at);
    if (age > 30_000) return `${s.records} records waiting to be sent (oldest ${Math.round(age / 60_000)} min) · ${mb(s.bytes)}`;
  }
  return undefined;
}

/** The spool in one line for machine details: size of budget, backlog, oldest unsent. */
export function spoolSummary(w: Worker, now: number): string | undefined {
  const s = w.spool;
  if (!s) return undefined;
  const parts = [`${mb(s.bytes)} of ${mb(s.budget_bytes)}`];
  parts.push(s.records ? `${s.records} records not yet acknowledged` : 'everything acknowledged');
  if (s.oldest_unsent_at) parts.push(`oldest unsent ${Math.max(0, Math.round((now - Date.parse(s.oldest_unsent_at)) / 1000))} s ago`);
  if (s.replaying && s.replay_total) parts.push(`replay ${s.replay_sent ?? 0}/${s.replay_total}`);
  return parts.join(' · ');
}

/** "1m 54s slow", "10m fast", "in sync": a machine's clock against the hub's (SYR-Q73K8). */
export function clockSkewText(ms: number): string {
  const s = Math.round(Math.abs(ms) / 1000);
  if (s < 1) return 'in sync with the hub';
  const m = Math.floor(s / 60);
  const amount = m ? (s % 60 ? `${m}m ${s % 60}s` : `${m}m`) : `${s}s`;
  return `${amount} ${ms < 0 ? 'slow' : 'fast'}`;
}

/** What a machine row says about a clock off from the hub's; undefined while it is close. */
export function clockSkewNote(w: Worker): string | undefined {
  if (!w.clock_skew_warn || w.clock_skew_ms == null) return undefined;
  return `clock ${clockSkewText(w.clock_skew_ms)}: fix its time sync`;
}

/** "45s", "5m", "2h": a short wait. */
export function shortWait(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.round(s / 60)}m`;
  return `${Math.round(s / 3600)}h`;
}

/**
 * What an offline machine row says about its syred: starting, failed, or (SYR-JAX1E)
 * "syred down — restarting (attempt 3, next in 5m): <last error>" while the hub
 * restarts a daemon that died, and "unreachable over SSH" while it re-dials a host.
 */
export function offlineText(w: Worker, now: number): string {
  const r = w.restart;
  const err = (w.launch_state === 'failed' && w.launch_error) || r?.error || '';
  const tail = err ? `: ${err}` : '';
  if (w.launch_state === 'starting') {
    return r?.attempt ? `syred down — restarting (attempt ${r.attempt})…` : 'starting syred…';
  }
  if (r?.state === 'down') {
    // A logon task cannot be restarted while its user is signed out: say why.
    if (w.facts?.start_mode === 'user_session') return `syred down${tail}. ${windowsStartText(w)}`;
    if (!r.attempt) return `syred down${tail}`;
    const next = r.next_at ? Date.parse(r.next_at) - now : 0;
    const when = next > 0 ? `next in ${shortWait(next)}` : 'next soon';
    return `syred down — restarting (attempt ${r.attempt}, ${when})${tail}`;
  }
  if (r?.state === 'in_use') return r.error || 'syred is already in use by another hub';
  if (r?.state === 'unreachable') return `unreachable over SSH — re-dialing${r.error ? `: ${r.error}` : ''}`;
  if (w.launch_state === 'failed') return `could not start: ${w.launch_error || 'see Details'}`;
  if (w.facts?.start_mode === 'user_session') return windowsStartText(w);
  return 'offline: not reporting';
}

/**
 * When a Windows machine's syred starts (SYR-224K5), from what the daemon last
 * reported: a logon task only runs while its user is signed in, so a headless machine
 * needs an S4U task or a service. Empty for other systems or when unknown.
 */
export function windowsStartText(w: Worker): string {
  if (w.os !== 'windows') return '';
  const who = w.ssh_target ? w.ssh_target.split('@')[0] : 'its user';
  switch (w.facts?.start_mode) {
    case 'background_task':
      return 'Windows: syred starts at boot and runs whether or not anyone is signed in (S4U task).';
    case 'service':
      return 'Windows: syred runs as a Windows service.';
    case 'user_session':
      return (
        `Windows: syred starts only when ${who} signs in (logon task). For headless use, ` +
        'remove and re-add the machine over SSH as an administrator (that registers an S4U task), ' +
        'or run `syred install` from an elevated terminal on it, or `syred install --service`.'
      );
  }
  return '';
}

/** "macOS · arm64 · 10c / 16G" */
/** The transport a machine row shows: how its syred reaches the hub. */
export function transportLabel(w: Worker): string {
  return w.transport === 'ssh' ? 'ssh' : w.transport === 'local' ? 'local' : 'outbound';
}

/** The transport's icon (the badge shrinks to it on narrow screens): key, monitor, globe. */
export function transportIcon(w: Worker): 'key' | 'monitor' | 'globe' {
  return w.transport === 'ssh' ? 'key' : w.transport === 'local' ? 'monitor' : 'globe';
}

/** One line on what the transport means, for its tooltip and Details. */
export function transportHint(w: Worker): string {
  switch (w.transport) {
    case 'ssh':
      return `The hub attaches over SSH (${w.ssh_target || w.name}) with its own key; no credential`;
    case 'local':
      return "The hub's own machine: the hub attaches to syred's local socket";
    default:
      return 'syred connects out to the hub with its machine credential';
  }
}


/** "heavy 96% · mem 96% · cpu 27%" (the dominant cause first), or why there is none. */
export function loadText(w: Worker, load: WorkerLoad | undefined): string {
  if (w.status !== 'online') return 'no load data while offline';
  if (!load) return 'no load data yet';
  const comps = load.components ?? {};
  const order = [load.cause, ...(['cpu', 'mem', 'gpu', 'disk'] as const).filter((c) => c !== load.cause)];
  const rawMemPct =
    w.metrics && w.metrics.mem_total_mb > 0
      ? Math.round((w.metrics.mem_used_mb / w.metrics.mem_total_mb) * 100)
      : null;
  const parts = order
    .filter((c) => comps[c as keyof typeof comps] != null)
    .slice(0, 2)
    .map((c) => {
      if (c === 'mem' && rawMemPct != null) return `mem ${rawMemPct}%`;
      return `${c} ${Math.round((comps[c as keyof typeof comps] ?? 0) * 100)}%`;
    });
  if (!parts.length) parts.push(load.cause);
  return `${loadLevelOf(load.score)} ${Math.round(load.score * 100)}% · ${parts.join(' · ')}`;
}

/** Project chip colours (stable per project key, readable on dark cards). */
const PROJECT_COLORS = ['#c792ea', '#7fd1c7', '#f0b86e', '#82aaff', '#f78c6c', '#c3e88d', '#ff9cac', '#89ddff'];

export function projectColor(key: string): string {
  if (!key || key === 'other') return '#8f9199';
  let h = 0;
  for (let i = 0; i < key.length; i++) h = (h * 31 + key.charCodeAt(i)) >>> 0;
  return PROJECT_COLORS[h % PROJECT_COLORS.length];
}

export interface MachineSession {
  key: string;
  id: string;
  sid: string;
  title: string;
  now: string;
  /** The full tool line behind a summarised now (hover title). */
  nowTitle?: string;
  agent: string;
  project: string;
  projectColor: string;
  state: SpinnerState;
  coarse: boolean;
  tps?: number;
  done: boolean;
  item?: WorkItem;
  kind: 'task' | 'chat';
  /** Shells and sub-agents for the spinner. */
  detail: SpinnerDetail | null;
  /** The shells of its tree, wherever they hang. */
  shellList: ActivityNode[];
  subagents: ActivityNode[];
}

/** A shell row on a Fleet session card. */
export interface ShellRow {
  pid: number;
  text: string;
  /** The full command (hover). */
  title: string;
  busy: boolean;
  dangling: boolean;
  /** "41s" (running a command for), "idle", or "idle 3m". */
  age: string;
  startedAt: string;
}

/** "41s", "12m", "3h", "2d". */
export function shortAge(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.round(m / 60);
  if (h < 48) return `${h}h`;
  return `${Math.round(h / 24)}d`;
}

/** The shell rows of a session card: busy ones show how long the command runs, idle ones "idle". */
export function shellRows(list: readonly ActivityNode[], now: number): ShellRow[] {
  return list.map((s) => ({
    pid: s.pid ?? 0,
    text: s.command ?? '',
    title: `${s.summary && s.summary !== s.command ? `${s.summary}: ` : ''}${s.command ?? ''} (pid ${s.pid}${s.dangling ? ', left running' : ''})`,
    busy: s.state === 'running',
    dangling: !!s.dangling,
    age: s.state === 'running' && epochMs(s.since) ? shortAge(now - epochMs(s.since)) : s.state === 'running' ? 'running' : 'idle',
    startedAt: s.proc_started_at ?? '',
  }));
}

/** "❯ 3 shells · 2 busy" / "❯ 2 shells left running" ('' when none). */
export function shellChip(d: SpinnerDetail | null, done: boolean): string {
  if (!d?.shells) return '';
  const n = `${d.shells} ${d.shells === 1 ? 'shell' : 'shells'}`;
  if (done) return `❯ ${n} left running`;
  return `❯ ${n}${d.shellsBusy ? ` · ${d.shellsBusy} busy` : ''}`;
}

/** "◉ 2 agents" ('' when none). */
export function subagentChip(d: SpinnerDetail | null): string {
  const n = d?.subs.length ?? 0;
  return n ? `◉ ${n} ${n === 1 ? 'agent' : 'agents'}` : '';
}

/** A sub-agent row's text: "S3 client tests · running go test" (title, then what it does). */
export function subagentText(s: Pick<ActivityNode, 'title' | 'agent_type' | 'agent' | 'state' | 'label'>): string {
  const st = agentStateOfNode(s.state);
  const doing = s.label || (st === 'speaking' ? 'outputting' : st);
  return [s.title || s.agent_type || s.agent || 'agent', doing].filter(Boolean).join(' · ');
}

/**
 * Whether the session's agent can be asked to stop a shell, and why not: a finished or
 * suspended task can't (its agent is gone or frozen); a chat always can (an idle chat gets
 * a follow-up message, a chat mid-turn gets it when the turn ends).
 */
export function askAvailability(s: Pick<MachineSession, 'kind' | 'done' | 'state'>): { ok: boolean; why: string } {
  if (s.state === 'held') return { ok: false, why: 'The session is suspended: resume it first, or kill the shell' };
  if (s.kind === 'task' && s.done) return { ok: false, why: 'The session has ended, so its agent can’t be asked: kill the shell instead' };
  if (s.kind === 'chat' && !s.done) return { ok: true, why: 'Ask the agent to stop it (sent when its current turn ends)' };
  return { ok: true, why: s.kind === 'chat' ? 'Ask the agent to stop it (a follow-up message)' : 'Ask the agent to stop it (typed into its session)' };
}

export interface MachineRow {
  w: Worker;
  running: number;
  /** Externally launched (non-Syre) agent sessions currently observed on this machine. */
  observed: number;
  badge: MachineBadge;
  load: WorkerLoad | undefined;
  loadText: string;
  spec: string;
  sessions: MachineSession[];
  /** Room under the machine's dynamic admission ceiling, for an online machine that accepts work. */
  free: number;
  /** "cpu 45% · mem 71% · load avg 3.2": the whole machine, agents and everything else. */
  usage: string;
  /** The next queued task placed on this machine, if any. */
  next: string;
  /** Sessions it hosts that are suspended (Suspend ↔ Resume). */
  suspended: number;
  /** Active policy on this machine: "paused until 18:00", "throttled max 1". */
  directiveBadges: DirectiveBadge[];
}

export interface RowInputs {
  workers: readonly Worker[];
  tasks: readonly Task[];
  groups: readonly ProjectGroup[];
  items: Record<string, WorkItem>;
  allItems: readonly WorkItem[];
  load: Record<string, WorkerLoad>;
  now: number;
  /** Active policy directives. */
  directives: readonly PolicyDirective[];
  /** A terminal's activity: working while a command runs, else idle at its prompt. */
  terminalActivity?: (taskId: string) => SessionActivity | undefined;
}

/** One row per machine with the sessions running on it (inside-out view of the projects). */
export function machineRows(inp: RowInputs): MachineRow[] {
  const running = countWorkerSlots(inp.tasks, inp.allItems);
  const byWorker = new Map<string, MachineSession[]>();
  const push = (wid: string, s: MachineSession) => {
    const list = byWorker.get(wid);
    if (list) list.push(s);
    else byWorker.set(wid, [s]);
  };
  const next = new Map<string, string>();
  for (const g of inp.groups) {
    for (const it of g.items) {
      if (!it.workerId) continue;
      const mi = inp.items[it.id];
      if (mi?.sessionKind === 'terminal') continue;
      if (it.bucket === 'queued') {
        if (!next.has(it.workerId)) next.set(it.workerId, it.title);
        continue;
      }
      const idle = it.bucket === 'done' && it.alive;
      if (it.bucket === 'done' && !idle) {
        if (it.observed) continue;
        const at = Date.parse(mi?.finishedAt || it.activity.since || '') || 0;
        // Shells left running (or background sub-agents) keep the card until they end.
        if (inp.now - at >= FLEET_DONE_MS && !shellCounts(it.activity).shells && !activeAgentNodes(it.activity).length) continue;
      }
      let state = spinnerStateOf(it.activity, mi?.control);
      if (idle && (state === 'done' || state === 'error')) state = 'idle';
      const doneAgo = inp.now - (Date.parse(mi?.finishedAt || it.activity.since || '') || inp.now);
      const now =
        it.nowSource === 'orchestrator' || it.nowSource === 'activity'
          ? it.now
          : activityPhrase(state, it.activity.tokens_per_sec, it.activity.summary || it.activity.label, doneAgo) || it.now;
      push(it.workerId, {
        key: `${it.kind}:${it.id}`,
        id: it.id,
        sid: it.sid,
        title: it.title,
        now,
        nowTitle: it.nowTitle,
        agent: it.agent || mi?.agent || 'agent',
        project: g.name,
        projectColor: projectColor(g.key),
        state,
        coarse: !!it.activity.coarse && it.observed,
        tps: it.activity.state === 'speaking' ? it.activity.tokens_per_sec : undefined,
        done: it.bucket === 'done' && !idle,
        item: mi,
        kind: it.kind,
        detail: spinnerDetailOf(it.activity),
        shellList: (it.activity.nodes ?? []).filter((n) => n.kind === 'shell' && !isNodeFinished(n)),
        subagents: activeAgentNodes(it.activity),
      });
    }
  }
  const suspended = new Map<string, number>();
  for (const t of inp.tasks) if (t.status === 'suspended') suspended.set(t.worker_id, (suspended.get(t.worker_id) ?? 0) + 1);

  return inp.workers.map((w) => {
    const n = running.get(w.id) ?? 0;
    const sessions = (byWorker.get(w.id) ?? []).sort((a, b) => Number(a.done) - Number(b.done));
    const observedCards = sessions.filter((s) => !s.done && s.item?.observed).length;
    const observed = w.status === 'online' ? Math.max(observedSessionCount(w), observedCards) : 0;
    const load = w.status === 'online' ? inp.load[w.id] : undefined;
    const usage = usageText(w);
    const takesWork = w.status === 'online' && !w.drained && w.admission?.state === 'accepting';
    return {
      w,
      running: n,
      observed,
      badge: machineBadge(w, n, observed),
      load,
      loadText: loadText(w, load),
      spec: machineSpec(w),
      sessions,
      free: takesWork ? Math.max(0, (w.admission?.effective_max ?? 0) - n) : 0,
      usage,
      next: next.get(w.id) ?? '',
      suspended: suspended.get(w.id) ?? 0,
      directiveBadges: [...directiveBadges(inp.directives, w.id, inp.now), ...providerBadgesForWorker(inp.directives, w, inp.now)],
    };
  });
}

export interface StripCell {
  /** CSS colour, or null for no data (drawn hatched). */
  color: string | null;
  sample: LoadSample | null;
}

/**
 * A machine's load strip from the history (all no-data when the hub has none). The hub may
 * return fewer points than asked (hourly ranges have at most one per hour): the strip has as
 * many cells as the history has points.
 */
export function loadStrip(history: LoadHistory | null, workerId: string, points = LOAD_STRIP_POINTS): StripCell[] {
  const row = history?.workers.find((x) => x.worker_id === workerId);
  const samples = row?.samples ?? [];
  const n = history?.workers.length ? history.workers[0].samples.length : points;
  return Array.from({ length: n }, (_, i) => {
    const s = samples[i] ?? null;
    return { color: s ? loadSolid(s.max) : null, sample: s };
  });
}

/** "desk load over the last 12 hours: mostly medium, peak heavy 91% (cpu); no data for 25%". */
export function describeStrip(name: string, cells: readonly StripCell[], rangeTitle: string): string {
  const have = cells.filter((c) => c.sample);
  if (!have.length) return `${name}: no load history for the last ${rangeTitle}`;
  const counts = { light: 0, medium: 0, heavy: 0 };
  let peak = have[0].sample!;
  for (const c of have) {
    counts[loadLevelOf(c.sample!.max)]++;
    if (c.sample!.max > peak.max) peak = c.sample!;
  }
  const mostly = (Object.keys(counts) as Array<keyof typeof counts>).reduce((a, b) => (counts[b] > counts[a] ? b : a));
  const gap = cells.length - have.length;
  const parts = [`${name} load over the last ${rangeTitle}: mostly ${mostly}, peak ${loadLevelOf(peak.max)} ${Math.round(peak.max * 100)}% (${peak.cause})`];
  if (gap) parts.push(`no data for ${Math.round((gap / cells.length) * 100)}% of it`);
  return parts.join('; ');
}

/** Axis labels at the start, middle and end of the range. */
export function stripTicks(start: number, end: number, range: LoadRange): Array<{ left: number; label: string }> {
  const out: Array<{ left: number; label: string }> = [];
  for (let i = 0; i <= 2; i++) {
    const at = start + ((end - start) * i) / 2;
    const d = new Date(at);
    const label =
      i === 2
        ? 'now'
        : range === '12h' || range === '24h'
          ? d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false })
          : d.toLocaleDateString([], { weekday: 'short', hour: '2-digit', hour12: false });
    out.push({ left: i * 50, label });
  }
  return out;
}

export interface QueueEntry {
  id: string;
  sid: string;
  title: string;
  /** Why it waits, one fact per machine-or-reason ("mac FULL (4/4)", "desk ✗ draining"). */
  reasons: Array<{ text: string; tone: 'warn' | 'muted' }>;
}

/**
 * Why each queued task waits, from what the browser knows: a task placed on a machine
 * waits for that machine (offline, draining, full); an unplaced one waits for any machine
 * with the agent and a free slot. The scheduler's own selector (OS, tools, tags) isn't
 * exposed, so those constraints show as "no free machine with <agent>".
 */
export function queueReasons(tasks: readonly Task[], workers: readonly Worker[], titleOf: (t: Task) => string): QueueEntry[] {
  const running = new Map<string, number>();
  for (const t of tasks) if (occupiesSlot(t)) running.set(t.worker_id, (running.get(t.worker_id) ?? 0) + 1);
  const byId = new Map(workers.map((w) => [w.id, w]));
  const why = (w: Worker): { text: string; tone: 'warn' | 'muted' } | null => {
    if (w.status !== 'online') return { text: `${w.name} offline`, tone: 'muted' };
    if (w.drained) return { text: `${w.name} draining`, tone: 'muted' };
    if (w.admission && w.admission.state !== 'accepting') {
      const tone = w.admission.state === 'paused' ? 'muted' : 'warn';
      return { text: `${w.name}: ${w.admission.reason || w.admission.state}`, tone };
    }
    const n = running.get(w.id) ?? 0;
    // The browser's count can run ahead of the hub's admission verdict.
    const cap = w.admission?.effective_max ?? 0;
    if (cap > 0 && n >= cap) {
      const heavy = w.load && loadLevelOf(w.load.score) === 'heavy' ? ' and heavy' : '';
      return { text: `${w.name} FULL (${n}/${cap})${heavy}`, tone: 'warn' };
    }
    return null;
  };
  const out: QueueEntry[] = [];
  for (const t of tasks) {
    if (t.status !== 'queued' || t.origin === 'scratch') continue;
    const reasons: QueueEntry['reasons'] = [];
    const placed = t.worker_id ? byId.get(t.worker_id) : undefined;
    if (placed) {
      reasons.push(why(placed) ?? { text: `placed on ${placed.name}: starting soon`, tone: 'muted' });
    } else {
      const able = workers.filter((w) => !w.agents?.length || w.agents.includes(t.agent));
      if (!able.length) reasons.push({ text: `no machine has ${t.agent}`, tone: 'warn' });
      for (const w of able) {
        const r = why(w);
        if (r) reasons.push(r);
      }
      if (!reasons.length) reasons.push({ text: `a free machine with ${t.agent} should take it shortly`, tone: 'muted' });
      for (const w of workers) if (!able.includes(w)) reasons.push({ text: `${w.name} ✗ no ${t.agent}`, tone: 'muted' });
    }
    out.push({ id: t.id, sid: t.sid, title: titleOf(t), reasons });
  }
  return out;
}

/** Machine roles as the UI offers them (SYR-FSQP8). */
export const MACHINE_ROLES: readonly { id: MachineRole; label: string; hint: string }[] = [
  { id: 'dedicated', label: 'Dedicated', hint: 'Runs any work: agents, pipeline runs and deploys.' },
  {
    id: 'interactive',
    label: 'Interactive',
    hint: 'Someone works here: automatic work waits while they use it, and starts once they have been away 5 minutes. No deploys unless you allow them.',
  },
  {
    id: 'serving',
    label: 'Serving',
    hint: 'Runs deployed services: takes deploys and runs their checks, never agent sessions or pipeline runs.',
  },
  { id: 'control_only', label: 'Control only', hint: 'Runs no work: a hub, a phone or a laptop on the go.' },
];

/** The machine's role ('dedicated' when its policy names none). */
export function machineRole(w: Pick<Worker, 'policy'>): MachineRole {
  const r = w.policy?.role;
  return r === 'interactive' || r === 'serving' || r === 'control_only' ? r : 'dedicated';
}

/** The fleet row badge for a non-default role, or null. */
export function roleBadge(w: Pick<Worker, 'policy'>): string | null {
  switch (machineRole(w)) {
    case 'interactive':
      return 'INTERACTIVE';
    case 'serving':
      return 'SERVING';
    case 'control_only':
      return 'CONTROL ONLY';
    default:
      return null;
  }
}

/** The badge for a policy refusal: what kind of rule holds new work (SYR-V4RER). */
export function policyBadge(rule: string): string {
  switch (rule) {
    case 'role':
      return 'CONTROL ONLY';
    case 'quiet_hours':
      return 'QUIET HOURS';
    case 'min_free_ram':
      return 'RAM FLOOR';
    case 'max_sessions':
      return 'AT MAX SESSIONS';
    case 'max_loadavg':
    case 'reserve_cpu':
      return 'BUSY';
    default:
      return 'POLICY';
  }
}
