import { Repo, Ticket, TicketRepoBinding, Worker } from '../core/models/syre.models';
import { WorkContext } from '../shared/work-context/work-context-logic';
import { MachineTarget } from '../shared/machines/machine-target';
import { routeSid } from '../core/routing/sid-links';

/**
 * What each New session entry point knows about the work (docs/design/work-context.md,
 * "Entry points and what each already knows"). Each function returns the
 * `SessionDispatchRequest.context` its entry point passes to `ViewUiStore.newSession`;
 * `<sy-work-context>` skips the steps these answer.
 */
export type EntryContext = Partial<WorkContext>;

/** Ticket panel, Work on it: the project, the ticket and its repo bindings. */
export function ticketContext(ticket: Pick<Ticket, 'id' | 'project_id'>, bindings: readonly Pick<TicketRepoBinding, 'repo_id'>[] = []): EntryContext {
  const repoIds = bindings.map((b) => b.repo_id).filter(Boolean);
  return { projectId: ticket.project_id, ticketId: ticket.id, ...(repoIds.length ? { repoIds } : {}) };
}

/** Projects and repos, Chat on a repo: the project and the repo. */
export function repoContext(repo: Pick<Repo, 'id' | 'project_ids'>, projectId?: string): EntryContext {
  return { projectId: projectId || repo.project_ids[0], repoIds: [repo.id] };
}

/**
 * Phone inbox, New session: nothing. The inbox selects nothing (its rows open the
 * session), and phone sessions are rare, so the dialog asks everything one screen at a
 * time with the defaults from recent use.
 */
export function inboxContext(): EntryContext {
  return {};
}

/** Machine detail: the machine. */
export function machineContext(worker: Pick<Worker, 'id'> | null | undefined): EntryContext {
  return worker ? { workerId: worker.id } : {};
}

/**
 * Plan, New task: the project the board is showing. The board has no project filter yet,
 * so this is the open ticket's project when one is open, else nothing.
 */
export function boardContext(openTicket: Pick<Ticket, 'project_id'> | null | undefined): EntryContext {
  return openTicket?.project_id ? { projectId: openTicket.project_id } : {};
}

/**
 * The palette: what the current view says. An open machine-detail dialog or /fleet/<sid>
 * names a machine; /plan/<sid> on a ticket names its project and ticket.
 */
export function viewContext(
  url: string,
  deps: {
    ticketBySid: (sid: string) => Pick<Ticket, 'id' | 'project_id'> | undefined;
    workerBySid: (sid: string) => Pick<Worker, 'id'> | undefined;
    inspectedWorkerId?: string | null;
  },
): EntryContext {
  if (deps.inspectedWorkerId) return { workerId: deps.inspectedWorkerId };
  const path = url.split(/[?#]/)[0];
  const m = /^\/(plan|fleet)\/([^/]+)/.exec(path);
  if (!m) return {};
  const sid = routeSid(decodeURIComponent(m[2])); // /plan/I7QK3M-auth-retry names i7qk3m
  if (m[1] === 'plan') {
    const t = deps.ticketBySid(sid);
    return t ? { projectId: t.project_id, ticketId: t.id } : {};
  }
  const w = deps.workerBySid(sid);
  return w ? { workerId: w.id } : {};
}

/**
 * Chat header, Terminal: the chat's machine and folder. An Orchestrator chat's machines are
 * its scope (the first one, online first, when it names any); another agent chat runs on
 * one machine in one folder. The home folder says nothing, so it isn't passed.
 */
export function chatTerminalContext(chat: {
  orchestrator: boolean;
  scope?: MachineTarget;
  /** The scope's machines as the hub resolved them (groups and labels). */
  scopeMachineIds?: readonly string[];
  folder?: string;
  workerId?: string;
  online?: (id: string) => boolean;
}): EntryContext {
  let workerId = '';
  if (chat.orchestrator) {
    const s = chat.scope;
    const ids = !s || s.kind === 'all' ? [] : s.kind === 'machine' ? [s.id] : s.kind === 'machines' ? s.ids : (chat.scopeMachineIds ?? []);
    workerId = ids.find((id) => chat.online?.(id) ?? true) ?? ids[0] ?? '';
  } else {
    workerId = chat.workerId ?? '';
  }
  const folder = (chat.folder ?? '').trim();
  return {
    ...(workerId ? { workerId } : {}),
    ...(folder && folder !== '~' ? { paths: [folder] } : {}),
  };
}

/** A click that asks for the work context first: ⌥ (Alt) held. */
export function wantsDialog(ev: { altKey?: boolean } | null | undefined): boolean {
  return !!ev?.altKey;
}
