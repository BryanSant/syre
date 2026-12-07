import { NEW_SESSION_TITLE, newSessionLabel } from '../../core/state/activity-logic';
import { displayId } from '../../core/models/issue-label';
import { WorkItem } from '../../core/state/work-logic';

/** Character budget for a session tab's label before ellipsis truncation. */
export const TAB_LABEL_MAX = 30;

function firstNonEmptyLine(text: string | undefined): string {
  return (text ?? '')
    .split('\n')
    .map((l) => l.trim())
    .find((l) => l) ?? '';
}

/** Cuts a tab label at `max` characters with a trailing ellipsis. */
export function truncateTabLabel(text: string, max = TAB_LABEL_MAX): string {
  const s = text.replace(/\s+/g, ' ').trim();
  if (s.length <= max) return s;
  return `${s.slice(0, max - 1).trimEnd()}…`;
}

/**
 * The full, untruncated title of a session for tooltips and tab labels.
 * Tasks read from the underlying Task fields first so WorkItem's 60-char
 * summary cap doesn't clip the hover tooltip.
 */
export function sessionFullTitle(it: WorkItem): string {
  if (it.untitled) return NEW_SESSION_TITLE;
  if (it.task) {
    const raw =
      firstNonEmptyLine(it.task.title) ||
      firstNonEmptyLine(it.task.prompt) ||
      firstNonEmptyLine(it.task.issue_title);
    if (raw) return raw;
  }
  if (it.chat) {
    const raw = firstNonEmptyLine(it.chat.title);
    if (raw) return raw;
    return it.projectName || 'Chat';
  }
  return firstNonEmptyLine(it.title);
}

/** Strips a redundant leading "agent · " or fallback "agent chat" from an agent title. */
function cleanAgentTitle(raw: string, it: WorkItem): string {
  let title = raw.trim();
  const agent = (it.agent || '').trim();
  if (agent) {
    const lower = title.toLowerCase();
    const agentLower = agent.toLowerCase();
    const prefix = `${agentLower} · `;
    if (lower.startsWith(prefix)) {
      const rest = title.slice(prefix.length).trim();
      if (rest) title = rest;
    } else if (lower === `${agentLower} chat` || lower === agentLower) {
      title = '';
    }
  }
  return title || it.projectName || (it.sessionKind === 'chat' ? 'Chat' : 'Session');
}

/**
 * The base label for a session tab, before duplicate disambiguation:
 * - Agent tabs show only the session title (the tab icon identifies the agent).
 * - Terminal tabs keep the machine name (the shell icon doesn't say which machine).
 */
export function sessionTabLabel(it: WorkItem, max = TAB_LABEL_MAX): string {
  const full = sessionFullTitle(it);
  if (it.sessionKind === 'terminal') {
    const machine = (it.machine || '').trim();
    if (!machine) return truncateTabLabel(full || 'terminal', max);
    const lower = full.toLowerCase();
    const mLower = machine.toLowerCase();
    if (!full || lower === mLower || lower === `${mLower} terminal`) {
      return truncateTabLabel(machine, max);
    }
    if (lower.startsWith(`${mLower} · `)) {
      return truncateTabLabel(full, max);
    }
    return truncateTabLabel(`${machine} · ${full}`, max);
  }
  return truncateTabLabel(cleanAgentTitle(full, it), max);
}

/** Hover tooltip for a session tab: full title plus uppercase ID · machine · agent. */
export function sessionTabTooltip(it: WorkItem): string {
  const full = sessionFullTitle(it);
  const title = it.sessionKind === 'terminal' ? full || it.machine || 'terminal' : cleanAgentTitle(full, it);
  const meta = [displayId(it.sid), it.machine, it.agent || (it.sessionKind === 'terminal' ? 'terminal' : '')]
    .filter(Boolean)
    .join(' · ');
  return meta ? `${title}\n${meta}` : title;
}

/**
 * When two or more open tabs share the same visible label, untitled "New session" tabs
 * are numbered ("New session", "New session 2", ...) and any other colliding session tabs
 * get their short uppercase SID (" · TP11J6") appended so they can be told apart.
 */
export function disambiguateTabLabels<T extends { sid: string; label: string; untitled?: boolean }>(tabs: readonly T[]): T[] {
  const counts = new Map<string, number>();
  for (const t of tabs) counts.set(t.label, (counts.get(t.label) ?? 0) + 1);
  let untitledSeq = 0;
  return tabs.map((t) => {
    if (t.untitled && t.label === NEW_SESSION_TITLE) {
      untitledSeq++;
      return untitledSeq === 1 ? t : { ...t, label: newSessionLabel(untitledSeq) };
    }
    if ((counts.get(t.label) ?? 0) <= 1 || !t.sid) return t;
    const id = displayId(t.sid);
    return id ? { ...t, label: `${t.label} · ${id}` } : t;
  });
}
