/**
 * Pure helpers that turn a turn's work items (tool calls, thinking chatter, plans,
 * intermediate narration, notices) into humanized activity steps and compact coalesced
 * summaries shared by both Compact and Live Preview modes. No Angular.
 */
import { ShownToolCall, type ToolCallKind } from '../models/agent-chat.models';
import { cleanProse, stripTerminal } from './agent-text';
import { TranscriptItem } from './chat-transcript';
import { TurnBlock, duration } from './chat-turns';
import { shortCommand, toolView } from '../../features/chat/transcript/tool-view';

export type ActivityStepKind = 'waiting' | 'thinking' | 'tool' | 'narration' | 'plan' | 'notice';
export type ActivityStepStatus = 'running' | 'completed' | 'failed' | 'nonzero';
export type ToolCategory = 'read' | 'edit' | 'shell' | 'search' | 'websearch' | 'fetch' | 'agent' | 'skill' | 'other';

/** The hue of a tool's icon: its category, or think (reasoning, and think tool calls). */
export type ToolTone = ToolCategory | 'think';

/** The tone a tool call's kind gives it, or null for a kind that says nothing ('other'). */
function kindTone(kind: ToolCallKind): ToolTone | null {
  switch (kind) {
    case 'read':
      return 'read';
    case 'edit':
      return 'edit';
    case 'execute':
      return 'shell';
    case 'search':
      return 'search';
    case 'fetch':
      return 'fetch';
    case 'think':
      return 'think';
    case 'other':
      return null;
  }
}

/** A tool call's tone from its kind, else from its name (`Bash`, `Edit`, `Grep`, `Task`). */
export function toolCallTone(kind: ToolCallKind | undefined, name = ''): ToolTone {
  const fromKind = kind ? kindTone(kind) : null;
  if (fromKind) return fromKind;
  const n = name.toLowerCase();
  if (/bash|shell|exec|run/.test(n)) return 'shell';
  if (/edit|write|patch/.test(n)) return 'edit';
  if (/read|view|cat/.test(n)) return 'read';
  if (/grep|glob|search|find/.test(n)) return 'search';
  if (/fetch|web|http/.test(n)) return 'fetch';
  if (/^(task|agent|spawn_agent|invoke_subagent|collabagenttoolcall|subagentactivity)$/.test(n)) return 'agent';
  return 'other';
}

/**
 * The text color class of a tone's icon (the --sy-tool-* tokens), or undefined for 'other':
 * its icon keeps the color of where it sits.
 */
export function toolToneClass(tone: ToolTone): string | undefined {
  switch (tone) {
    case 'read':
      return 'text-[var(--sy-tool-read)]';
    case 'edit':
      return 'text-[var(--sy-tool-edit)]';
    case 'shell':
      return 'text-[var(--sy-tool-shell)]';
    case 'search':
      return 'text-[var(--sy-tool-search)]';
    case 'websearch':
    case 'fetch':
      return 'text-[var(--sy-tool-fetch)]';
    case 'think':
    case 'agent':
      return 'text-[var(--sy-tool-think)]';
    case 'skill':
      return 'text-[var(--sy-md-code-fg)]';
    case 'other':
      return undefined;
  }
}

export interface ActivityStep {
  key: string;
  kind: ActivityStepKind;
  category?: ToolCategory;
  icon: string;
  label: string;
  detail?: string;
  status: ActivityStepStatus;
  at?: string;
}

export interface HumanizedTool {
  label: string;
  category: ToolCategory;
  icon: string;
  status: ActivityStepStatus;
  /** Number of logical units (e.g. edited files count), used when coalescing summaries. */
  units: number;
}

/** Items that must always stay visible inline in the chat stream, never hidden inside activity chrome. */
export function isPromotedItem(item: TranscriptItem): boolean {
  return item.type === 'error' || item.type === 'elicitation';
}

/** Short basename for readable tool labels (strips long paths and upload timestamps). */
function shortPath(p: string): string {
  const clean = p.trim().replace(/[\\/]+$/, '');
  const base = clean.split(/[\\/]/).pop() || clean;
  return truncate(base, 44);
}

function truncate(s: string, max: number): string {
  const t = s.trim().replace(/\s+/g, ' ');
  return t.length > max ? `${t.slice(0, max - 1)}…` : t;
}

function hostOf(url: string): string {
  try {
    return new URL(url).hostname.replace(/^www\./, '');
  } catch {
    return truncate(url, 36);
  }
}

/**
 * Turns raw tool names like `mcp__syre__fleet_status`, `mcp_syre_inspect`, or `read_file`
 * into readable prose ("Fleet status", "Inspect", "Read file").
 */
export function humanizeToolName(name: string): string {
  let n = (name || '').trim();
  if (!n) return 'Tool';
  // Strip common MCP prefixes: mcp__server__tool or mcp_server_tool or server.tool
  n = n.replace(/^mcp__[^_]+__/i, '');
  n = n.replace(/^mcp_[a-z0-9-]+_/i, '');
  if (/^[\w-]+\.[\w-]+$/.test(n)) {
    n = n.split('.').pop() || n;
  }
  const words = n
    .replace(/([a-z0-9])([A-Z])/g, '$1 $2')
    .replace(/[_-]+/g, ' ')
    .trim();
  if (!words) return 'Tool';
  return words.charAt(0).toUpperCase() + words.slice(1).toLowerCase();
}

function toolStatus(call: ShownToolCall, exitCode?: number | null): ActivityStepStatus {
  if (call.status === 'running' || call.status === 'pending') return 'running';
  if (call.status === 'failed') return 'failed';
  if (typeof exitCode === 'number' && exitCode !== 0) return 'nonzero';
  return 'completed';
}

/** Converts one tool call into a human-readable verb phrase, category, icon, and status. */
export function humanizeToolCall(call: ShownToolCall): HumanizedTool {
  const v = toolView(call);
  const running = call.status === 'running' || call.status === 'pending';

  switch (v.shape) {
    case 'shell': {
      const st = toolStatus(call, v.exitCode);
      const desc = v.description ? truncate(v.description, 56) : '';
      const cmd = shortCommand(v.command);
      let label: string;
      if (desc) {
        label = desc;
      } else if (cmd) {
        label = `${running ? 'Running' : 'Ran'} ${truncate(cmd, 42)}`;
      } else {
        label = running ? 'Running command' : 'Ran command';
      }
      return { label, category: 'shell', icon: 'shell', status: st, units: 1 };
    }
    case 'read': {
      const st = toolStatus(call);
      const file = shortPath(v.path);
      return {
        label: `${running ? 'Reading' : 'Read'} ${file}`,
        category: 'read',
        icon: 'file',
        status: st,
        units: 1,
      };
    }
    case 'edit': {
      const st = toolStatus(call);
      const count = v.files.length;
      const firstPath = v.files[0]?.path;
      let label: string;
      if (count === 1 && firstPath) {
        label = `${running ? 'Editing' : 'Edited'} ${shortPath(firstPath)}`;
      } else {
        label = `${running ? 'Editing' : 'Edited'} ${count} ${count === 1 ? 'file' : 'files'}`;
      }
      return { label, category: 'edit', icon: 'file-edit', status: st, units: Math.max(1, count) };
    }
    case 'search': {
      const st = toolStatus(call);
      return {
        label: `${running ? 'Searching' : 'Searched'} “${truncate(v.pattern, 32)}”`,
        category: 'search',
        icon: 'search',
        status: st,
        units: 1,
      };
    }
    case 'websearch': {
      const st = toolStatus(call);
      const q = v.query ? ` “${truncate(v.query, 32)}”` : '';
      return {
        label: `${running ? 'Searching web' : 'Searched web'}${q}`,
        category: 'websearch',
        icon: 'globe',
        status: st,
        units: 1,
      };
    }
    case 'fetch': {
      const st = toolStatus(call);
      const target = v.url ? hostOf(v.url) : v.query ? `“${truncate(v.query, 32)}”` : 'page';
      return {
        label: `${running ? 'Fetching' : 'Fetched'} ${target}`,
        category: 'fetch',
        icon: 'globe',
        status: st,
        units: 1,
      };
    }
    case 'agent': {
      const st = toolStatus(call);
      const desc = v.description ? truncate(v.description, 44) : v.agentType || 'sub-agent';
      return {
        label: `${running ? 'Delegating' : 'Delegated'}: ${desc}`,
        category: 'agent',
        icon: 'brain',
        status: st,
        units: 1,
      };
    }
    case 'skill': {
      const st = toolStatus(call);
      return {
        label: `${running ? 'Loading' : 'Loaded'} skill ${truncate(v.skill, 32)}`,
        category: 'skill',
        icon: 'sparkle',
        status: st,
        units: 1,
      };
    }
    default: {
      const st = toolStatus(call);
      const rawTitle = (call.title || '').trim();
      const label =
        rawTitle && rawTitle !== call.name && !rawTitle.startsWith('{')
          ? truncate(rawTitle, 56)
          : humanizeToolName(call.name || call.title || 'tool');
      const icon = call.kind === 'think' ? 'brain' : 'wrench';
      return { label, category: 'other', icon, status: st, units: 1 };
    }
  }
}

/**
 * Extracts the latest `maxLines` non-empty lines from thinking or narration prose so the live
 * preview tracks the model's current reasoning without growing unbounded.
 */
export function clampThinkingLines(text: string, maxLines = 2, maxCharsPerLine = 110): string[] {
  const cleaned = stripTerminal(text || '').replace(/\r\n?/g, '\n');
  const lines = cleaned
    .split('\n')
    .map((l) => l.replace(/^#+\s*/, '').replace(/^[-*•]\s*/, '').trim())
    .filter(Boolean);
  if (!lines.length) return [];
  return lines.slice(-maxLines).map((l) => truncate(l, maxCharsPerLine));
}

export interface ActivityStepsOptions {
  /** Whether the turn is actively working before answer tokens start. */
  active?: boolean;
  /** Latest backend/transcript subtitle (e.g. active tool or "Waiting on sub-agents"). */
  subtitle?: string;
  /** Whether the agent is explicitly in a thinking state. */
  isThinking?: boolean;
}

/**
 * Builds the chronological list of previewable activity steps for a turn's `work` items,
 * cleanly distinguishing waiting/thinking/tool calls and clamping reasoning chatter.
 */
export function activitySteps(work: TranscriptItem[], opts: ActivityStepsOptions = {}): ActivityStep[] {
  const steps: ActivityStep[] = [];

  for (const it of work) {
    if (isPromotedItem(it)) continue;
    switch (it.type) {
      case 'tool': {
        const h = humanizeToolCall(it.call);
        steps.push({
          key: it.key,
          kind: 'tool',
          category: h.category,
          icon: h.icon,
          label: h.label,
          status: h.status,
          at: it.at,
        });
        break;
      }
      case 'thought': {
        const lines = clampThinkingLines(it.text, 2);
        const latest = lines[lines.length - 1] ?? '';
        steps.push({
          key: it.key,
          kind: 'thinking',
          icon: 'brain',
          label: latest || (it.streaming ? 'Thinking…' : 'Thought'),
          detail: lines.length > 1 ? lines[0] : undefined,
          status: it.streaming ? 'running' : 'completed',
          at: it.at,
        });
        break;
      }
      case 'assistant': {
        const lines = clampThinkingLines(cleanProse(it.text), 1);
        const latest = lines[0];
        if (latest) {
          steps.push({
            key: it.key,
            kind: 'narration',
            icon: 'sparkle',
            label: latest,
            status: it.streaming ? 'running' : 'completed',
            at: it.at,
          });
        }
        break;
      }
      case 'plan': {
        const total = it.items.length;
        const done = it.items.filter((p) => p.status === 'completed').length;
        const inProg = it.items.find((p) => p.status === 'in_progress');
        steps.push({
          key: it.key,
          kind: 'plan',
          icon: 'list-todo',
          label: inProg ? `Plan: ${truncate(inProg.text, 48)}` : `Plan · ${done}/${total} done`,
          status: inProg ? 'running' : 'completed',
          at: it.at,
        });
        break;
      }
      case 'notice': {
        const text = truncate(it.text, 64);
        if (text) {
          steps.push({
            key: it.key,
            kind: 'notice',
            icon: 'info',
            label: text,
            status: 'completed',
            at: it.at,
          });
        }
        break;
      }
    }
  }

  if (opts.active) {
    const hasRunning = steps.some((s) => s.status === 'running');
    if (!hasRunning) {
      if (opts.isThinking) {
        steps.push({
          key: 'live:thinking',
          kind: 'thinking',
          icon: 'brain',
          label: 'Thinking…',
          status: 'running',
        });
      } else {
        const sub = (opts.subtitle || '').trim();
        steps.push({
          key: 'live:waiting',
          kind: 'waiting',
          icon: sub === 'Waiting on sub-agents' ? 'activity' : 'wrench',
          label: sub || 'Thinking…',
          status: 'running',
        });
      }
    }
  }

  return steps;
}

/**
 * Produces a concise, coalesced 1-line semantic summary of a turn's work, e.g.:
 *   "Read 3 files, edited 1 file · 14s"
 *   "Ran 2 commands · 8s"
 *   "Thought · 4s"
 */
export function summarizeTurnActivity(t: TurnBlock): string {
  const counts: Record<ToolCategory, number> = {
    read: 0,
    edit: 0,
    shell: 0,
    search: 0,
    websearch: 0,
    fetch: 0,
    agent: 0,
    skill: 0,
    other: 0,
  };
  let thoughts = 0;
  let plans = 0;

  for (const it of t.work) {
    if (it.type === 'tool') {
      const h = humanizeToolCall(it.call);
      counts[h.category] += h.units;
    } else if (it.type === 'thought') {
      thoughts++;
    } else if (it.type === 'plan') {
      plans++;
    }
  }

  const phrases: string[] = [];
  if (counts.read > 0) phrases.push(`read ${counts.read} ${counts.read === 1 ? 'file' : 'files'}`);
  if (counts.search > 0) phrases.push(`${counts.search} ${counts.search === 1 ? 'search' : 'searches'}`);
  if (counts.edit > 0) phrases.push(`edited ${counts.edit} ${counts.edit === 1 ? 'file' : 'files'}`);
  if (counts.shell > 0) phrases.push(`ran ${counts.shell} ${counts.shell === 1 ? 'command' : 'commands'}`);
  if (counts.websearch > 0) phrases.push(`${counts.websearch} web ${counts.websearch === 1 ? 'search' : 'searches'}`);
  if (counts.fetch > 0) phrases.push(`fetched ${counts.fetch} ${counts.fetch === 1 ? 'page' : 'pages'}`);
  if (counts.agent > 0) phrases.push(`${counts.agent} ${counts.agent === 1 ? 'sub-agent' : 'sub-agents'}`);
  if (counts.skill > 0) phrases.push(`${counts.skill} ${counts.skill === 1 ? 'skill' : 'skills'}`);
  if (counts.other > 0) phrases.push(`${counts.other} ${counts.other === 1 ? 'action' : 'actions'}`);

  let summary = '';
  if (phrases.length > 0) {
    const shown = phrases.slice(0, 2).join(', ');
    const more = phrases.length > 2 ? ` +${phrases.length - 2}` : '';
    summary = shown.charAt(0).toUpperCase() + shown.slice(1) + more;
  } else if (plans > 0) {
    summary = 'Updated plan';
  } else if (thoughts > 0) {
    summary = thoughts === 1 ? 'Thought' : `${thoughts} thoughts`;
  } else if (t.foldable > 0) {
    summary = `${t.foldable} ${t.foldable === 1 ? 'step' : 'steps'}`;
  }

  const d = duration(t.startedAt, t.endedAt);
  return [summary, d].filter(Boolean).join(' · ');
}

/** Compact step count label ("1 step", "6 steps") for active/settled badges. */
export function activityCountLabel(work: TranscriptItem[]): string {
  let count = 0;
  for (const it of work) {
    if (isPromotedItem(it)) continue;
    if (it.type === 'tool' || it.type === 'thought' || it.type === 'plan' || it.type === 'notice') count++;
  }
  if (count === 0) return '';
  return `${count} ${count === 1 ? 'step' : 'steps'}`;
}
