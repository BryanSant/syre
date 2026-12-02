import { AgentChatEvent } from '../../../core/models/agent-chat.models';
import { BackgroundJob, SessionActivity, ShellInfo, SubagentActivity, SubagentState } from '../../../core/models/activity.models';

/**
 * The background-jobs dock above a chat (SYR-SWDVX): one row per shell and sub-agent a
 * session runs beside its main loop, from its activity's jobs (SYR-G96YR: what the agent
 * reported matched with its process tree's shells), else, from workers that don't send
 * jobs, its shell_list and subagents. A finished job shows its result a few seconds, then
 * leaves the dock; so does one that disappears.
 */

export type JobKind = 'shell' | 'agent';

/** busy/idle/left: shells; the sub-agent states; ended: gone from the activity. */
export type JobState = 'busy' | 'idle' | 'left' | SubagentState | 'ended';

export interface JobRow {
  /** Stable across updates: "job:<id>", or from older workers "shell:<pid>:<started_at>" / "agent:<id>". */
  key: string;
  kind: JobKind;
  /** The readable line: the shell's summary (else its command), the sub-agent's title. */
  title: string;
  /** Under the title: the shell's command when the title is a summary, what the sub-agent does. */
  line: string;
  state: JobState;
  /** The state in words ("running", "idle", "thinking", "finished"); never colour alone. */
  word: string;
  /** When it started (shells), else when the dock first saw it (ms). */
  startedAt: number;
  /** When it finished or left the activity (ms); set on ended rows only. */
  endedAt?: number;
  /** An ended job failed or was stopped (its indicator says so). */
  failed?: boolean;
  /** The job as reported (activity.jobs). */
  job?: BackgroundJob;
  shell?: ShellInfo;
  agent?: SubagentActivity;
}

/** How long a finished job stays in the dock. */
export const JOB_LINGER_MS = 6000;

/** Rows shown before "+N more". */
export const JOBS_SHOWN = 3;

const AGENT_WORDS: Record<SubagentState, string> = {
  thinking: 'thinking',
  working: 'working',
  speaking: 'outputting',
  asking: 'asks you',
};

/** A job still running (not idle, not finished): its indicator moves. */
export function isLive(r: Pick<JobRow, 'state'>): boolean {
  return r.state !== 'idle' && r.state !== 'left' && r.state !== 'ended';
}

/** A finished job's result in words: "exited 0", "failed (exit 1)", "finished", "stopped". */
export function endedWord(j: Pick<BackgroundJob, 'kind' | 'state' | 'exit_code'>): string {
  const code = j.exit_code;
  switch (j.state) {
    case 'failed':
      return code !== undefined && code !== null ? `failed (exit ${code})` : 'failed';
    case 'killed':
      return 'stopped';
    default:
      if (j.kind === 'agent') return 'finished';
      return code !== undefined && code !== null ? `exited ${code}` : 'exited';
  }
}

/** The row of one reported job. */
export function rowOfJob(j: BackgroundJob, now = Date.now()): JobRow {
  const startedAt = Date.parse(j.started_at) || now;
  const row: Omit<JobRow, 'state' | 'word'> = { key: `job:${j.id}`, kind: j.kind, title: '', line: '', startedAt, job: j };
  if (j.kind === 'shell') {
    const summary = j.summary && j.summary !== j.command ? j.summary : '';
    row.title = j.title || summary || j.command || 'Shell';
    row.line = row.title === j.command ? '' : (j.command ?? '');
  } else {
    row.title = j.title || 'Sub-agent';
    row.line = j.label ?? '';
  }
  if (j.state === 'done' || j.state === 'failed' || j.state === 'killed') {
    return { ...row, state: 'ended', word: endedWord(j), endedAt: Date.parse(j.ended_at ?? '') || now, failed: j.state !== 'done' };
  }
  if (j.kind === 'shell') {
    const state: JobState = j.dangling ? 'left' : j.state === 'idle' ? 'idle' : 'busy';
    return { ...row, state, word: state === 'left' ? 'left running' : state === 'busy' ? 'running' : 'idle' };
  }
  const st = (j.state in AGENT_WORDS ? j.state : 'working') as SubagentState;
  return { ...row, state: st, word: AGENT_WORDS[st] };
}

/** The jobs of a session's current activity: its jobs in their order; from older workers, shells first, each group in start order. */
export function jobRows(a: SessionActivity | null | undefined, now = Date.now()): JobRow[] {
  if (a?.jobs?.length) return a.jobs.map((j) => rowOfJob(j, now));
  const shells = [...(a?.shell_list ?? [])]
    .sort((x, y) => (Date.parse(x.started_at) || 0) - (Date.parse(y.started_at) || 0))
    .map((s): JobRow => {
      const summary = s.summary && s.summary !== s.command ? s.summary : '';
      const state: JobState = s.dangling ? 'left' : s.busy ? 'busy' : 'idle';
      return {
        key: `shell:${s.pid}:${s.started_at}`,
        kind: 'shell',
        title: summary || s.command,
        line: summary ? s.command : '',
        state,
        word: state === 'left' ? 'left running' : state === 'busy' ? 'running' : 'idle',
        startedAt: Date.parse(s.started_at) || now,
        shell: s,
      };
    });
  const agents = (a?.subagents ?? []).map(
    (g): JobRow => ({
      key: `agent:${g.id}`,
      kind: 'agent',
      title: g.title || 'Sub-agent',
      line: g.label ?? '',
      state: g.state,
      word: AGENT_WORDS[g.state] ?? g.state,
      startedAt: Date.parse(g.since) || now,
      agent: g,
    }),
  );
  return [...shells, ...agents];
}

/**
 * The dock's rows after an update: rows keep the place they first had (so nothing jumps
 * under the pointer) and a sub-agent keeps the start the dock first saw; new jobs go last;
 * a job gone from `current` stays as ended until `linger` has passed, as does one that
 * arrives finished (counted from when it finished).
 */
export function mergeJobs(prev: readonly JobRow[], current: readonly JobRow[], now: number, linger = JOB_LINGER_MS): JobRow[] {
  const cur = new Map(current.map((r) => [r.key, r]));
  const out: JobRow[] = [];
  for (const p of prev) {
    const c = cur.get(p.key);
    if (c) {
      out.push(c.kind === 'agent' ? { ...c, startedAt: Math.min(p.startedAt, c.startedAt) } : c);
      cur.delete(p.key);
    } else if (p.state !== 'ended') {
      out.push({ ...p, state: 'ended', word: p.kind === 'shell' ? 'exited' : 'finished', endedAt: now });
    } else if (now - (p.endedAt ?? now) < linger) {
      out.push(p);
    }
  }
  return [...out, ...cur.values()].filter((r) => r.state !== 'ended' || now - (r.endedAt ?? now) < linger);
}

/**
 * The rows on screen: all of them when expanded, else the first `max`, with live jobs
 * before idle and finished ones so what runs is never hidden behind "+N more".
 */
export function visibleJobs(rows: readonly JobRow[], showAll: boolean, max = JOBS_SHOWN): { shown: JobRow[]; hidden: number } {
  if (showAll || rows.length <= max) return { shown: [...rows], hidden: 0 };
  const live = rows.filter(isLive);
  const rest = rows.filter((r) => !isLive(r));
  const shown = [...live, ...rest].slice(0, max);
  const keep = new Set(shown.map((r) => r.key));
  return { shown: rows.filter((r) => keep.has(r.key)), hidden: rows.length - max };
}

/** "2 shells, 1 running · 1 sub-agent" (the dock's accessible name and the +N tooltip). */
export function jobsSummary(rows: readonly JobRow[]): string {
  const now = rows.filter((r) => r.state !== 'ended');
  const shells = now.filter((r) => r.kind === 'shell');
  const agents = now.filter((r) => r.kind === 'agent');
  const parts: string[] = [];
  if (shells.length) {
    const busy = shells.filter((r) => r.state === 'busy').length;
    parts.push(`${shells.length} ${shells.length === 1 ? 'shell' : 'shells'}${busy && busy < shells.length ? `, ${busy} running` : ''}`);
  }
  if (agents.length) parts.push(`${agents.length} ${agents.length === 1 ? 'sub-agent' : 'sub-agents'}`);
  return parts.join(' · ') || 'Nothing running';
}

/** "8s", "3m 12s", "2h 5m": how long a job has run, to the second while it is short. */
export function elapsedText(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${s % 60}s`;
  const h = Math.floor(m / 60);
  return h < 48 ? `${h}h ${m % 60}m` : `${Math.floor(h / 24)}d`;
}

/** How often an open job's detail is read again while it runs. */
export const JOB_DETAIL_REFRESH_MS = 3000;

/** A sub-agent's steps shown in its detail (the latest). */
export const JOB_STEPS_SHOWN = 40;

/** The shell process a row can act on (Ask to stop, Kill). */
export function procOf(r: JobRow): { pid: number; startedAt: string; command: string } | null {
  if (r.shell) return { pid: r.shell.pid, startedAt: r.shell.started_at, command: r.shell.command };
  const j = r.job;
  if (j?.kind === 'shell' && j.pid && j.proc_started_at) return { pid: j.pid, startedAt: j.proc_started_at, command: j.command || r.title };
  return null;
}

/** One line of a sub-agent's steps: a tool call ("✓ Search: SetShells") or a reply's first line. */
export interface JobStep {
  key: string;
  tool: boolean;
  status: 'running' | 'completed' | 'failed' | 'message';
  /** The mark before it, and the same in words for screen readers. */
  mark: string;
  words: string;
  text: string;
}

/** A sub-agent's latest steps from its transcript events, oldest first. */
export function jobSteps(events: readonly AgentChatEvent[], max = JOB_STEPS_SHOWN, truncated = false): { steps: JobStep[]; hidden: boolean } {
  const steps: JobStep[] = [];
  for (const ev of events) {
    if (ev.kind === 'tool_call' && ev.tool_call) {
      const tc = ev.tool_call;
      const status = tc.status === 'failed' ? 'failed' : tc.status === 'completed' ? 'completed' : 'running';
      steps.push({
        key: `t:${tc.id}`,
        tool: true,
        status,
        mark: status === 'failed' ? '✗' : status === 'completed' ? '✓' : '›',
        words: status === 'failed' ? 'Failed' : status === 'completed' ? 'Done' : 'Running',
        text: tc.title || tc.name,
      });
    } else if (ev.kind === 'message' && ev.text?.trim()) {
      steps.push({ key: `m:${ev.seq}`, tool: false, status: 'message', mark: '¶', words: 'Said', text: ev.text.trim().split('\n')[0] });
    }
  }
  const hidden = truncated || steps.length > max;
  return { steps: steps.slice(-max), hidden };
}
