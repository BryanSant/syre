import { AgentChatEvent } from '../../../core/models/agent-chat.models';
import { ActivityNode, NodeDetail, NodeKind, SessionActivity, SubagentState, agentStateOfNode, isNodeFinished } from '../../../core/models/activity.models';
import { treeOrder } from '../../../shared/node-tree';
import { epochMs } from '../../../shared/spinner-logic';

/**
 * The background-jobs dock above a chat (SYR-SWDVX): the open session's ownership tree,
 * one row per node (sub-agents, nested agents, shells, servers), each indented under its
 * parent, from its activity's nodes (what the agent reported matched with its process
 * tree, built by syred). A finished node shows its result a few seconds, then leaves the
 * dock; so does one that disappears.
 */

export type JobKind = NodeKind;

/** busy/idle/left: shells; server: a server; the agent states; ended: gone from the activity. */
export type JobState = 'busy' | 'idle' | 'left' | 'server' | SubagentState | 'ended';

/** A sub-agent's dot (`.sy-sub-dot`): its live state, or ended when it finished or is gone. */
export type SubagentDotState = SubagentState | 'ended';

export function subagentDotState(job: ActivityNode | null | undefined): SubagentDotState {
  if (!job || isNodeFinished(job)) return 'ended';
  return agentStateOfNode(job.state);
}

export interface JobRow {
  /** Stable across updates: "job:<id>". */
  key: string;
  kind: JobKind;
  /** The readable line: the process's title/summary (else its command), the agent's title. */
  title: string;
  /** True when the title itself is a raw command line (renders in monospace). */
  titleMono?: boolean;
  /** Under/beside the title: the command when the title is a description/summary, what the agent does. */
  line: string;
  state: JobState;
  /** The state in words ("running", "idle", "thinking", "finished"); never colour alone. */
  word: string;
  /** When it started, else when the dock first saw it (ms). */
  startedAt: number;
  /** Whether startedAt is the node's real start (an age is shown only then). */
  startKnown: boolean;
  /** When it finished or left the activity (ms); set on ended rows only. */
  endedAt?: number;
  /** An ended node failed or was stopped (its indicator says so). */
  failed?: boolean;
  /** How deep it hangs under the session (0: directly under it). */
  depth: number;
  /** The node as reported (activity.nodes). */
  job: ActivityNode;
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

/** A row still running (not idle, not a server, not finished): its indicator moves. */
export function isLive(r: Pick<JobRow, 'state'>): boolean {
  return r.state !== 'idle' && r.state !== 'left' && r.state !== 'server' && r.state !== 'ended';
}

/** Whether a row is an agent's (a sub-agent or a nested agent process). */
export function isAgentRow(r: Pick<JobRow, 'kind'>): boolean {
  return r.kind === 'subagent' || r.kind === 'agent';
}

/** A finished node's result in words: "exited 0", "failed (exit 1)", "finished", "stopped". */
export function endedWord(j: Pick<ActivityNode, 'kind' | 'state' | 'exit_code'>): string {
  const code = j.exit_code;
  switch (j.state) {
    case 'failed':
      return code !== undefined && code !== null ? `failed (exit ${code})` : 'failed';
    case 'killed':
      return 'stopped';
    default:
      if (j.kind === 'subagent' || j.kind === 'agent') return 'finished';
      return code !== undefined && code !== null ? `exited ${code}` : 'exited';
  }
}

/** The row of one node, depth levels under the session. */
export function rowOfJob(j: ActivityNode, now = Date.now(), depth = 0): JobRow {
  const started = epochMs(j.started_at);
  const row: Omit<JobRow, 'state' | 'word'> = {
    key: `job:${j.id}`,
    kind: j.kind,
    title: '',
    line: '',
    startedAt: started || now,
    startKnown: started > 0,
    depth,
    job: j,
  };
  switch (j.kind) {
    case 'shell':
    case 'server': {
      const title = j.title?.trim() ?? '';
      const summary = j.summary?.trim() ?? '';
      const desc = (title && title !== j.command ? title : '') || (summary && summary !== j.command ? summary : '');
      row.title = desc || j.command || (j.kind === 'server' ? 'Server' : 'Shell');
      row.titleMono = !desc && !!j.command ? true : undefined;
      row.line = desc ? (j.command ?? '') : '';
      break;
    }
    case 'subagent':
      row.title = j.title || (j.agent_type ? `${j.agent_type} sub-agent` : 'Sub-agent');
      row.line = j.label ?? '';
      break;
    case 'agent':
      row.title = j.title || j.agent || 'Agent';
      row.line = j.label || j.command || '';
      break;
  }
  if (isNodeFinished(j)) {
    return { ...row, state: 'ended', word: endedWord(j), endedAt: Date.parse(j.ended_at ?? '') || now, failed: j.state !== 'done' };
  }
  switch (j.kind) {
    case 'shell': {
      const state: JobState = j.dangling ? 'left' : j.state === 'idle' ? 'idle' : 'busy';
      return { ...row, state, word: state === 'left' ? 'left running' : state === 'busy' ? 'running' : 'idle' };
    }
    case 'server':
      return { ...row, state: 'server', word: j.dangling ? 'left running' : 'server' };
    case 'subagent':
    case 'agent': {
      const st = agentStateOfNode(j.state);
      return { ...row, state: st, word: j.state === 'idle' ? 'idle' : AGENT_WORDS[st] };
    }
  }
}

/** The nodes of a session's current activity, parents before their children. */
export function jobRows(a: SessionActivity | null | undefined, now = Date.now()): JobRow[] {
  return treeOrder(a?.nodes ?? []).map(({ node, depth }) => rowOfJob(node, now, depth));
}

/**
 * The dock's rows after an update: rows keep the place they first had (so nothing jumps
 * under the pointer) and an agent keeps the start the dock first saw; new rows go after
 * their parent (else last); a node gone from `current` stays as ended until `linger` has
 * passed, as does one that arrives finished (counted from when it finished).
 */
export function mergeJobs(prev: readonly JobRow[], current: readonly JobRow[], now: number, linger = JOB_LINGER_MS): JobRow[] {
  const cur = new Map(current.map((r) => [r.key, r]));
  const out: JobRow[] = [];
  for (const p of prev) {
    const c = cur.get(p.key);
    if (c) {
      out.push(isAgentRow(c) ? { ...c, startedAt: Math.min(p.startedAt, c.startedAt) } : c);
      cur.delete(p.key);
    } else if (p.state !== 'ended') {
      out.push({ ...p, state: 'ended', word: isAgentRow(p) ? 'finished' : 'exited', endedAt: now });
    } else if (now - (p.endedAt ?? now) < linger) {
      out.push(p);
    }
  }
  for (const r of cur.values()) {
    // A new node goes right after its parent's subtree, so it shows under it.
    const parent = r.job.parent_id ? `job:${r.job.parent_id}` : '';
    let at = out.length;
    const pi = parent ? out.findIndex((x) => x.key === parent) : -1;
    if (pi >= 0) {
      at = pi + 1;
      while (at < out.length && out[at].depth > out[pi].depth) at++;
    }
    out.splice(at, 0, r);
  }
  return out.filter((r) => r.state !== 'ended' || now - (r.endedAt ?? now) < linger);
}

/**
 * The rows on screen: all of them when expanded, else the first `max`, with live rows
 * before idle, server and finished ones so what runs is never hidden behind "+N more".
 */
export function visibleJobs(rows: readonly JobRow[], showAll: boolean, max = JOBS_SHOWN): { shown: JobRow[]; hidden: number } {
  if (showAll || rows.length <= max) return { shown: [...rows], hidden: 0 };
  const live = rows.filter(isLive);
  const rest = rows.filter((r) => !isLive(r));
  const shown = [...live, ...rest].slice(0, max);
  const keep = new Set(shown.map((r) => r.key));
  return { shown: rows.filter((r) => keep.has(r.key)), hidden: rows.length - max };
}

/** "2 agents · 2 shells, 1 running · 1 server" (the dock's accessible name and the +N tooltip). */
export function jobsSummary(rows: readonly JobRow[]): string {
  const now = rows.filter((r) => r.state !== 'ended');
  const shells = now.filter((r) => r.kind === 'shell');
  const agents = now.filter(isAgentRow);
  const servers = now.filter((r) => r.kind === 'server');
  const parts: string[] = [];
  if (agents.length) parts.push(`${agents.length} ${agents.length === 1 ? 'agent' : 'agents'}`);
  if (shells.length) {
    const busy = shells.filter((r) => r.state === 'busy').length;
    parts.push(`${shells.length} ${shells.length === 1 ? 'shell' : 'shells'}${busy && busy < shells.length ? `, ${busy} running` : ''}`);
  }
  if (servers.length) parts.push(`${servers.length} ${servers.length === 1 ? 'server' : 'servers'}`);
  return parts.join(' · ') || 'Nothing running';
}

/** "8s", "3m 12s", "2h 5m": how long a node has run, to the second while it is short. */
export function elapsedText(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${s % 60}s`;
  const h = Math.floor(m / 60);
  return h < 48 ? `${h}h ${m % 60}m` : `${Math.floor(h / 24)}d`;
}

/** How often an open node's detail is read again while it runs. */
export const JOB_DETAIL_REFRESH_MS = 3000;

/** An agent's steps shown in its detail (the latest). */
export const JOB_STEPS_SHOWN = 40;

/** The process a row can act on (Ask to stop, Kill): a shell's or a server's. */
export function procOf(r: JobRow): { pid: number; startedAt: string; command: string } | null {
  const j = r.job;
  if ((j.kind === 'shell' || j.kind === 'server') && j.pid && j.proc_started_at) return { pid: j.pid, startedAt: j.proc_started_at, command: j.command || r.title };
  return null;
}

/** One line of an agent's steps: a tool call ("✓ Search: SetShells") or a reply's first line. */
export interface JobStep {
  key: string;
  tool: boolean;
  status: 'running' | 'completed' | 'failed' | 'message';
  /** The mark before it, and the same in words for screen readers. */
  mark: string;
  words: string;
  text: string;
}

/** An agent's latest steps from its transcript events, oldest first. */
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

/**
 * What a poll's payload shows, to skip one that changed nothing. Every event counts, not
 * only the last: syred keeps each tool call at its first place with its latest state, so a
 * call that finishes while a later one runs changes an event in the middle.
 */
export function detailFingerprint(d: NodeDetail): string {
  const head = [d.available ? '1' : '0', d.reason ?? '', d.prompt?.length ?? 0, d.events_truncated ? '1' : '0'];
  const evs = (d.events ?? []).map((ev) => {
    const tc = ev.tool_call;
    return `${ev.seq}:${ev.kind}:${ev.text?.length ?? 0}:${tc ? `${tc.id}:${tc.status ?? ''}:${tc.output?.length ?? 0}` : ''}`;
  });
  return [...head, ...evs].join('|');
}
