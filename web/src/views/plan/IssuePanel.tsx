import { useInRouter, useNavigate } from '@solidjs/router';
import { For, Show, createEffect, createMemo, createSignal, untrack } from 'solid-js';
import { issueInternalNote, issueLabel } from '../../core/models/issue-label';
import {
  type Attempt,
  type ExternalRef,
  type Issue,
  type IssueComment,
  type IssueRepoBinding,
  type IssueStatus,
  type RunDigest,
  repoBelongsToProject,
} from '../../core/models/syre.models';
import { useApp } from '../../core/app-context';
import { EndSessionButton, openIssueSession } from '../../features/control/EndSessionButton';
import { Icon } from '../../shared/Icon';
import { IssueId } from '../../shared/IssueId';
import { PersonBadge } from '../../shared/PersonBadge';
import { ALL_MACHINES, type MachineTarget } from '../../shared/machines/machine-target';
import { MachineTargetPicker } from '../../shared/machines/MachineTargetPicker';
import { issueContext } from '../session-entry';
import { compactDigest, isContainerKind } from './board-logic';
import { safeHttpUrl } from '../../shared/safe-url';
import { Contained } from '../../shared/Contained';
import { EpicIntegrationPanel } from '../../features/epic/EpicIntegrationPanel';
import { compareTimes } from '../../shared/time-order';
import { IssueCheckoutPrep } from '../../features/checkout/IssueCheckoutPrep';

const STATUSES: readonly IssueStatus[] = [
  'backlog',
  'ready',
  'running',
  'awaiting_decision',
  'review',
  'done',
  'failed',
  'canceled',
];

function errText(err: unknown): string {
  return err instanceof Error ? err.message : 'Something went wrong';
}

function attemptAgent(a: Attempt): string {
  const parts = [a.agent, a.model].filter((p) => !!p);
  return parts.join('/') || '—';
}

function attemptStatus(a: Attempt): string {
  if (!a.status) return '—';
  return a.failure_category ? `${a.status}/${a.failure_category}` : a.status;
}

function attemptVerify(a: Attempt): string {
  if (a.verify_exit == null && !a.verify_cmd) return '—';
  if (a.verify_exit === 0) return 'pass';
  const n = a.verify_failed ?? 0;
  return n > 0 ? `fail ${n}` : 'fail';
}

export interface IssuePanelProps {
  issue: Issue;
  class?: string;
}

/**
 * Plan's side panel for an issue: the same shape as the review panel, with the issue's
 * body, acceptance, bindings, blockers, hints and the actions that move it.
 */
export function IssuePanel(props: IssuePanelProps) {
  const app = useApp();
  const inRouter = useInRouter();
  const routerNavigate = inRouter ? useNavigate() : null;

  const navigateTo = (path: string) => {
    if (routerNavigate) {
      routerNavigate(path);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', path);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
  };

  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [blockerError, setBlockerError] = createSignal('');
  const [comments, setComments] = createSignal<IssueComment[]>([]);
  const [attempts, setAttempts] = createSignal<Attempt[]>([]);
  const [repos, setRepos] = createSignal<IssueRepoBinding[]>([]);
  const [refs, setRefs] = createSignal<ExternalRef[]>([]);
  const [digest, setDigest] = createSignal<RunDigest | null>(null);
  const [diffText, setDiffText] = createSignal('');
  const [diffNote, setDiffNote] = createSignal('');
  const [diffRepo, setDiffRepo] = createSignal('');
  const [diffOpen, setDiffOpen] = createSignal(false);
  const [diffTruncated, setDiffTruncated] = createSignal(false);
  const [diffNext, setDiffNext] = createSignal(0);
  const [diffBusy, setDiffBusy] = createSignal(false);
  const [packetText, setPacketText] = createSignal('');
  const [packetNote, setPacketNote] = createSignal('No packet yet.');
  const [statusPick, setStatusPick] = createSignal<IssueStatus>('ready');
  const [slugDraft, setSlugDraft] = createSignal('');
  const [externalIdDraft, setExternalIdDraft] = createSignal('');
  const [verify, setVerify] = createSignal('');
  const [hintAgent, setHintAgent] = createSignal('');
  const [hintModel, setHintModel] = createSignal('');
  const [hintMachine, setHintMachine] = createSignal('');
  const [comment, setComment] = createSignal('');
  const [repoPick, setRepoPick] = createSignal('');
  const [blockerPick, setBlockerPick] = createSignal('');
  /** Where this issue's work may run (SYR-0M4QQ). */
  const [runOn, setRunOnState] = createSignal<MachineTarget>(ALL_MACHINES);
  const [runOnError, setRunOnError] = createSignal('');

  /** The chats the user started on this issue that hold an open session on it. */
  const openSessions = createMemo(() => {
    const id = props.issue.id;
    const tasks = app.fleet.tasksById();
    return app.orchestrator
      .sessions()
      .filter((c) => c.issue_id === id)
      .flatMap((chat) => {
        const task = openIssueSession(chat, chat.task_id ? tasks[chat.task_id] : null);
        return task ? [{ chat, task }] : [];
      });
  });

  const container = createMemo(() => isContainerKind(props.issue.kind));
  const doneCount = createMemo(() => props.issue.acceptance.filter((a) => a.done).length);
  const digestText = createMemo(() => compactDigest(digest()));
  const blockerEdges = createMemo(() =>
    app.issues.edges().filter((e) => e.issue_id === props.issue.id),
  );
  const blockerChoices = createMemo(() => {
    const id = props.issue.id;
    const projectId = props.issue.project_id;
    const taken = new Set(blockerEdges().map((e) => e.blocked_by_id));
    return app.issues
      .issues()
      .filter(
        (t) =>
          t.id !== id &&
          t.project_id === projectId &&
          !isContainerKind(t.kind) &&
          !taken.has(t.id),
      );
  });
  const unboundRepos = createMemo(() => {
    const projectId = props.issue.project_id;
    const bound = new Set(repos().map((b) => b.repo_id));
    return app.fleet
      .repos()
      .filter((r) => repoBelongsToProject(r, projectId) && !bound.has(r.id));
  });

  /** The refs besides the primary one, shown under the header. */
  const otherRefs = createMemo(() => {
    const primary = props.issue.ref;
    return refs().filter(
      (r) => !(primary && r.tracker === primary.tracker && r.external_id === primary.external_id),
    );
  });

  const internalNote = createMemo(() => issueInternalNote(props.issue));

  const identityDirty = createMemo(() => {
    const t = props.issue;
    return (
      slugDraft().trim() !== (t.slug ?? '') ||
      externalIdDraft().trim() !== (t.external_id ?? '')
    );
  });

  const repoName = (id: string): string =>
    app.fleet.repos().find((r) => r.id === id)?.name || id;

  const blockerSid = (id: string): string =>
    issueLabel(app.issues.issues().find((t) => t.id === id)) || id;

  const loadRunOn = async (id: string, isCancelled: () => boolean): Promise<void> => {
    try {
      const v = await app.api.getIssueScope(id);
      if (!isCancelled()) setRunOnState(v.scope);
    } catch {
      // Keep All machines; the hub is the source of truth on the next open.
    }
  };

  const reload = async (id: string, isCancelled: () => boolean): Promise<void> => {
    try {
      const [detail, commentsRes, packet, attemptsRes] = await Promise.all([
        app.api.getIssue(id),
        app.api.listIssueComments(id).catch(() => ({ comments: [] as IssueComment[] })),
        app.api.getIssuePacket(id).catch((err: unknown) => ({ text: '', note: errText(err) })),
        app.api.listIssueAttempts(id).catch(() => ({ attempts: [] as Attempt[] })),
      ]);
      if (isCancelled()) return;
      // A save that landed while this request was in flight is newer than the snapshot.
      const local = untrack(() => app.issues.issues().find((t) => t.id === detail.issue.id));
      if (!local || compareTimes(local.updated_at, detail.issue.updated_at) <= 0) {
        app.issues.upsert(detail.issue);
      }
      for (const edge of detail.blocked_by ?? []) app.issues.upsertEdge(edge);
      const nextRepos = detail.repo_bindings ?? [];
      setRepos(nextRepos);
      setRefs(detail.external_refs ?? []);
      if (!untrack(() => diffRepo()) && nextRepos.length > 0) {
        setDiffRepo(untrack(() => repoName(nextRepos[0].repo_id)));
      }
      setDigest(detail.digest ?? null);
      setComments(commentsRes.comments ?? []);
      setAttempts(attemptsRes.attempts ?? []);
      setPacketText(packet.text ?? '');
      setPacketNote('note' in packet && packet.note ? packet.note : 'No packet yet.');
    } catch (err) {
      if (!isCancelled()) setError(errText(err));
    }
  };

  /** Drafts reload only when a different issue is opened, so a live upsert does not wipe an edit. */
  const issueId = createMemo(() => props.issue.id);
  createEffect(
    () => issueId(),
    (id) => {
      let cancelled = false;
      const isCancelled = () => cancelled;
      const t = untrack(() => props.issue);
      setStatusPick(t.status);
      setSlugDraft(t.slug ?? '');
      setExternalIdDraft(t.external_id ?? '');
      setVerify(t.verify_cmd ?? '');
      setHintAgent(t.hints?.agent ?? '');
      setHintModel(t.hints?.model ?? '');
      setHintMachine(t.hints?.machine ?? '');
      setRunOnState(ALL_MACHINES);
      setRunOnError('');
      void loadRunOn(id, isCancelled);
      setError('');
      setBlockerError('');
      setDiffText('');
      setDiffNote('');
      setDiffRepo('');
      setDiffOpen(false);
      setDiffTruncated(false);
      setDiffNext(0);
      setAttempts([]);
      setRefs([]);
      setRepos([]);
      setComments([]);
      setDigest(null);
      setPacketText('');
      setPacketNote('No packet yet.');
      setComment('');
      setRepoPick('');
      setBlockerPick('');
      void reload(id, isCancelled);
      return () => {
        cancelled = true;
      };
    },
  );

  const setRunOn = async (t: MachineTarget): Promise<void> => {
    const id = props.issue.id;
    setRunOnError('');
    try {
      const v = await app.api.setIssueScope(id, t);
      if (props.issue.id === id) setRunOnState(v.scope);
    } catch (err) {
      setRunOnError(errText(err));
    }
  };

  const close = () => {
    navigateTo('/plan');
  };

  const openChat = (sid: string) => {
    app.ui.openInWork(sid);
  };

  /** Work on it: a New session for this issue, its project and its repos; asks where and which agent. */
  const workOnIt = () => {
    app.ui.newSession('chat', null, issueContext(props.issue, repos()));
  };

  /** Saves patch; the updated issue, or null with the hub's error shown. */
  const save = async (patch: Partial<Issue>): Promise<Issue | null> => {
    setBusy(true);
    setError('');
    try {
      const updated = await app.issues.update(props.issue.id, patch);
      setStatusPick(updated.status);
      return updated;
    } catch (err) {
      setError(errText(err));
      return null;
    } finally {
      setBusy(false);
    }
  };

  const toggleAcceptance = async (index: number, done: boolean): Promise<void> => {
    const acceptance = props.issue.acceptance.map((item, i) =>
      i === index ? { ...item, done } : item,
    );
    await save({ acceptance });
  };

  const saveHints = async (): Promise<void> => {
    const hints = {
      ...(props.issue.hints ?? {}),
      agent: hintAgent().trim(),
      model: hintModel().trim(),
      machine: hintMachine().trim(),
    };
    await save({ hints });
  };

  const saveIdentity = async (): Promise<void> => {
    const slug = slugDraft().trim();
    if (!slug) {
      setError('Slug is required');
      return;
    }
    const patch: Partial<Issue> = {};
    const t = props.issue;
    if (slug !== (t.slug ?? '')) patch.slug = slug;
    const ext = externalIdDraft().trim();
    if (ext !== (t.external_id ?? '')) patch.external_id = ext;
    if (Object.keys(patch).length === 0) return;
    const saved = await save(patch);
    if (!saved) return; // keep what was typed next to the hub's error (e.g. a taken external ID)
    setSlugDraft(saved.slug);
    setExternalIdDraft(saved.external_id ?? '');
  };

  const saveVerify = async (): Promise<void> => {
    await save({ verify_cmd: verify().trim() });
  };

  const move = async (): Promise<void> => {
    await save({ status: statusPick() });
  };

  const requeue = async (): Promise<void> => {
    setBusy(true);
    setError('');
    try {
      const issue = await app.issues.requeue(props.issue.id);
      setStatusPick(issue.status);
    } catch (err) {
      setError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  const cancelIssue = async (): Promise<void> => {
    setBusy(true);
    setError('');
    try {
      const issue = await app.issues.cancel(props.issue.id);
      setStatusPick(issue.status);
    } catch (err) {
      setError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  const addRepo = async (): Promise<void> => {
    const repoId = repoPick();
    if (!repoId) return;
    setBusy(true);
    setError('');
    const id = props.issue.id;
    try {
      const binding = await app.api.putIssueRepo(id, repoId);
      if (props.issue.id !== id) return;
      setRepos((list) => [...list.filter((b) => b.repo_id !== repoId), binding]);
      setRepoPick('');
    } catch (err) {
      setError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  const removeRepo = async (repoId: string): Promise<void> => {
    setBusy(true);
    setError('');
    const id = props.issue.id;
    try {
      await app.api.removeIssueRepo(id, repoId);
      if (props.issue.id !== id) return;
      setRepos((list) => list.filter((b) => b.repo_id !== repoId));
    } catch (err) {
      setError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  const addBlocker = async (): Promise<void> => {
    const blockerId = blockerPick();
    if (!blockerId) return;
    setBusy(true);
    setBlockerError('');
    try {
      await app.issues.addEdge(props.issue.id, blockerId);
      setBlockerPick('');
    } catch (err) {
      setBlockerError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  const removeBlocker = async (blockerId: string): Promise<void> => {
    setBusy(true);
    setBlockerError('');
    try {
      await app.issues.removeEdge(props.issue.id, blockerId);
    } catch (err) {
      setBlockerError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  const pickDiffRepo = (name: string) => {
    setDiffRepo(name);
    setDiffText('');
    setDiffNote('');
    setDiffOpen(false);
    setDiffTruncated(false);
    setDiffNext(0);
  };

  const viewDiff = async (offset: number): Promise<void> => {
    setDiffBusy(true);
    setError('');
    try {
      const bindings = repos();
      const repo =
        bindings.length > 1 ? diffRepo() || repoName(bindings[0].repo_id) : undefined;
      const res = await app.api.inspectIssue(props.issue.id, {
        kind: 'diff',
        repo,
        max_lines: 200,
        offset,
      });
      const text = res.text ?? '';
      setDiffText(offset > 0 ? diffText() + text : text);
      setDiffTruncated(!!res.truncated);
      setDiffNext(res.next_offset ?? 0);
      setDiffNote(res.note ?? '');
      setDiffOpen(true);
    } catch (err) {
      setError(errText(err));
    } finally {
      setDiffBusy(false);
    }
  };

  const postComment = async (): Promise<void> => {
    const body = comment().trim();
    if (!body) return;
    setBusy(true);
    setError('');
    const id = props.issue.id;
    try {
      const created = await app.issues.comment(id, body);
      // The panel may have moved to another issue while this posted.
      if (props.issue.id !== id) return;
      setComments((list) => [...list, created]);
      setComment('');
    } catch (err) {
      setError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div class={['flex flex-col min-h-0', props.class]}>
      <div
        class="flex-1 min-h-0 overflow-y-auto px-4 py-3.5 flex flex-col gap-3"
        data-testid="issue-panel"
        data-issue={props.issue.sid}
      >
        <div class="flex items-center gap-2">
          <Show
            when={props.issue.ref?.url}
            fallback={
              <span
                class="inline-flex items-center shrink-0 fs-11 text-[var(--sy-text-muted)]"
                data-testid="issue-label"
              >
                <IssueId issue={props.issue} />
              </span>
            }
          >
            {(url) => (
              <a
                class="fs-11 text-[var(--sy-text-muted)] hover:underline"
                data-testid="issue-label"
                href={safeHttpUrl(url())}
                target="_blank"
                rel="noopener noreferrer"
                title={internalNote() || undefined}
              >
                <IssueId issue={props.issue} />
              </a>
            )}
          </Show>
          <span class="fs-10.5 font-semibold text-[var(--sy-text-secondary)]">
            {props.issue.priority}
          </span>
          <span class="fs-11 text-[var(--sy-text-muted)]">
            {props.issue.status.replace('_', ' ')}
          </span>
          <span class="flex-1" />
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm"
            aria-label="Close panel"
            onClick={close}
          >
            <Icon name="close" size={12} />
          </button>
        </div>

        <Show when={otherRefs().length > 0 || internalNote()}>
          <div
            class="-mt-2 flex flex-wrap gap-x-2 fs-11 text-[var(--sy-text-muted)]"
            data-testid="issue-refs"
          >
            <Show when={internalNote()}>
              {(note) => <span data-testid="issue-internal-id">{note()}</span>}
            </Show>
            <For each={otherRefs()}>
              {(r) => (
                <>
                  <Show
                    when={r.url}
                    fallback={<span class="font-mono-ide">{r.external_id}</span>}
                  >
                    {(url) => (
                      <a
                        class="font-mono-ide hover:underline"
                        href={safeHttpUrl(url())}
                        target="_blank"
                        rel="noopener noreferrer"
                      >
                        {r.external_id}
                      </a>
                    )}
                  </Show>
                  <span>({r.tracker})</span>
                </>
              )}
            </For>
          </div>
        </Show>

        <h2 class="m-0 fs-15 font-semibold leading-snug text-[var(--sy-text)]">
          {props.issue.title}
        </h2>

        <div class="flex">
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-primary"
            data-testid="issue-work-on-it"
            onClick={workOnIt}
          >
            <Icon name="sparkle" size={12} />
            Work on it
          </button>
        </div>

        <Show when={props.issue.kind === 'epic'}>
          <Contained name="The epic's integration">
            <EpicIntegrationPanel epic={props.issue.id} />
          </Contained>
        </Show>

        <Show when={openSessions().length > 0}>
          <section data-testid="issue-sessions">
            <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
              Sessions
            </h3>
            <ul class="m-0 p-0 list-none space-y-1">
              <For each={openSessions()}>
                {(o) => (
                  <li class="flex items-center gap-2 fs-12.5" data-session-chat={o.chat.sid}>
                    <button
                      type="button"
                      class="sy-focusable flex-1 min-w-0 truncate text-left text-[var(--sy-text)] hover:underline rounded-sm"
                      data-testid="issue-session-open"
                      onClick={() => openChat(o.chat.sid)}
                    >
                      {o.chat.title}
                    </button>
                    <span class="shrink-0 fs-11 text-[var(--sy-text-muted)]">
                      {o.task.status === 'idle' ? 'Waiting for you' : 'Working'}
                    </span>
                    <EndSessionButton chatId={o.chat.id} />
                  </li>
                )}
              </For>
            </ul>
          </section>
        </Show>

        <section class="grid grid-cols-2 gap-2" data-testid="issue-identity">
          <label class="block fs-11 text-[var(--sy-text-muted)]">
            Slug
            <div class="mt-0.5 flex gap-1">
              <input
                class="sy-field sy-field-sm flex-1 min-w-0 font-mono-ide"
                data-testid="issue-slug-input"
                maxlength={24}
                value={slugDraft()}
                onInput={(ev) => setSlugDraft(ev.currentTarget.value)}
                onKeyDown={(ev) => {
                  if (ev.key === 'Enter') void saveIdentity();
                }}
              />
            </div>
          </label>
          <label class="block fs-11 text-[var(--sy-text-muted)]">
            External ID
            <div class="mt-0.5 flex gap-1">
              <input
                class="sy-field sy-field-sm flex-1 min-w-0 font-mono-ide"
                data-testid="issue-external-id-input"
                placeholder="e.g. PLAT-1043"
                value={externalIdDraft()}
                onInput={(ev) => setExternalIdDraft(ev.currentTarget.value)}
                onKeyDown={(ev) => {
                  if (ev.key === 'Enter') void saveIdentity();
                }}
              />
              <Show when={identityDirty()}>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="issue-identity-save"
                  disabled={busy() || !slugDraft().trim()}
                  onClick={() => void saveIdentity()}
                >
                  Save
                </button>
              </Show>
            </div>
          </label>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Body
          </h3>
          <div
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2.5 fs-12.5 leading-relaxed whitespace-pre-wrap break-words"
            data-testid="issue-body"
          >
            {props.issue.body || 'No description yet.'}
          </div>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Acceptance
            <Show when={props.issue.acceptance.length > 0}>
              {' '}
              <span class="font-normal normal-case tracking-normal text-[var(--sy-text-muted)]">
                {doneCount()}/{props.issue.acceptance.length}
              </span>
            </Show>
          </h3>
          <Show
            when={props.issue.acceptance.length > 0}
            fallback={<p class="m-0 fs-12 text-[var(--sy-text-muted)]">No acceptance items.</p>}
          >
            <ul class="m-0 p-0 list-none space-y-1" data-testid="issue-acceptance">
              <For each={props.issue.acceptance} keyed={false}>
                {(item, index) => (
                  <li>
                    <label class="flex gap-2 fs-12.5 items-start">
                      <input
                        type="checkbox"
                        class="mt-0.5"
                        checked={item().done}
                        disabled={busy()}
                        data-acceptance={index}
                        onChange={(ev) => void toggleAcceptance(index, ev.currentTarget.checked)}
                      />
                      <span
                        class={[
                          'break-words',
                          { 'line-through text-[var(--sy-text-muted)]': item().done },
                        ]}
                      >
                        {item().text}
                      </span>
                    </label>
                  </li>
                )}
              </For>
            </ul>
          </Show>
        </section>

        <Show when={!container()}>
          <section>
            <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
              Repos
            </h3>
            <ul class="m-0 p-0 list-none space-y-1" data-testid="issue-repos">
              <For each={repos()}>
                {(b) => (
                  <li class="flex items-center gap-2 fs-12.5">
                    <span class="flex-1 truncate">{repoName(b.repo_id)}</span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      data-remove-repo={b.repo_id}
                      disabled={busy()}
                      onClick={() => void removeRepo(b.repo_id)}
                    >
                      Remove
                    </button>
                  </li>
                )}
              </For>
            </ul>
            <div class="mt-1.5 flex flex-wrap gap-1.5">
              <select
                class="sy-field sy-field-sm flex-1 min-w-[8rem]"
                data-testid="add-repo"
                aria-label="Repo to add"
                value={repoPick()}
                onChange={(ev) => setRepoPick(ev.currentTarget.value)}
              >
                <option value="" selected={repoPick() === ''}>
                  Add a repo…
                </option>
                <For each={unboundRepos()}>
                  {(r) => (
                    <option value={r.id} selected={repoPick() === r.id}>
                      {r.name}
                    </option>
                  )}
                </For>
              </select>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="add-repo-btn"
                disabled={!repoPick() || busy()}
                onClick={() => void addRepo()}
              >
                Add
              </button>
            </div>
          </section>

          <section>
            <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
              Blocked by
            </h3>
            <ul class="m-0 p-0 list-none flex flex-wrap gap-1.5" data-testid="issue-blockers">
              <For each={blockerEdges()}>
                {(b) => (
                  <li class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-2)] px-2 py-0.5 fs-11">
                    <span>blocked by {blockerSid(b.blocked_by_id)}</span>
                    <button
                      type="button"
                      class="sy-icon-btn sy-icon-btn-sm"
                      aria-label={`Remove blocker ${blockerSid(b.blocked_by_id)}`}
                      data-remove-blocker={b.blocked_by_id}
                      disabled={busy()}
                      onClick={() => void removeBlocker(b.blocked_by_id)}
                    >
                      <Icon name="close" size={10} />
                    </button>
                  </li>
                )}
              </For>
            </ul>
            <div class="mt-1.5 flex flex-wrap gap-1.5">
              <select
                class="sy-field sy-field-sm flex-1 min-w-[8rem]"
                data-testid="add-blocker"
                aria-label="Blocker to add"
                value={blockerPick()}
                onChange={(ev) => setBlockerPick(ev.currentTarget.value)}
              >
                <option value="" selected={blockerPick() === ''}>
                  Add a blocker…
                </option>
                <For each={blockerChoices()}>
                  {(t) => (
                    <option value={t.id} selected={blockerPick() === t.id}>
                      {issueLabel(t)} {t.title}
                    </option>
                  )}
                </For>
              </select>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="add-blocker-btn"
                disabled={!blockerPick() || busy()}
                onClick={() => void addBlocker()}
              >
                Add
              </button>
            </div>
            <Show when={blockerError()}>
              {(err) => (
                <p
                  class="m-0 mt-1 fs-12 text-[var(--sy-red)]"
                  role="alert"
                  data-testid="blocker-error"
                >
                  {err()}
                </p>
              )}
            </Show>
          </section>
        </Show>

        <section data-testid="issue-run-on">
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Run on
          </h3>
          <MachineTargetPicker
            mode="scope"
            hint="Where this issue's work may run"
            value={runOn()}
            onValueChange={(t) => void setRunOn(t)}
          />
          <Show when={runOnError()}>
            {(err) => (
              <p class="m-0 mt-1 fs-12 text-[var(--sy-red)]" role="alert">
                {err()}
              </p>
            )}
          </Show>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Hints
          </h3>
          <div class="grid grid-cols-3 gap-1.5" data-testid="issue-hints">
            <label class="block fs-11 text-[var(--sy-text-muted)]">
              Agent
              <input
                class="sy-field sy-field-sm w-full mt-0.5"
                data-testid="hint-agent"
                value={hintAgent()}
                onInput={(ev) => setHintAgent(ev.currentTarget.value)}
              />
            </label>
            <label class="block fs-11 text-[var(--sy-text-muted)]">
              Model
              <input
                class="sy-field sy-field-sm w-full mt-0.5"
                data-testid="hint-model"
                value={hintModel()}
                onInput={(ev) => setHintModel(ev.currentTarget.value)}
              />
            </label>
            <label class="block fs-11 text-[var(--sy-text-muted)]">
              Machine
              <input
                class="sy-field sy-field-sm w-full mt-0.5"
                data-testid="hint-machine"
                value={hintMachine()}
                onInput={(ev) => setHintMachine(ev.currentTarget.value)}
              />
            </label>
          </div>
          <button
            type="button"
            class="sy-btn sy-btn-sm mt-1.5"
            data-testid="save-hints"
            disabled={busy()}
            onClick={() => void saveHints()}
          >
            Save hints
          </button>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Verify
          </h3>
          <div class="flex gap-1.5">
            <input
              class="sy-field sy-field-sm flex-1"
              data-testid="issue-verify"
              aria-label="Verify"
              value={verify()}
              onInput={(ev) => setVerify(ev.currentTarget.value)}
              placeholder="Extra check, run before each repo's pipeline gate"
            />
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="save-verify"
              disabled={busy()}
              onClick={() => void saveVerify()}
            >
              Save
            </button>
          </div>
          <Show when={props.issue.syre_changed}>
            <p class="m-0 mt-1.5 fs-11.5 text-[var(--sy-amber)]" data-testid="issue-syre-changed">
              The latest run changed <span class="font-mono-ide">.syre/</span>. Its gate ran the
              pipeline from the base commit, and it needs your approval in Review before anything
              builds on it.
            </p>
          </Show>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Comments
          </h3>
          <ul class="m-0 p-0 list-none space-y-1.5" data-testid="issue-comments">
            <For each={comments()}>
              {(c) => (
                <li class="fs-12.5">
                  <span class="fs-11 text-[var(--sy-text-muted)]">
                    <PersonBadge login={c.author} peopleByLogin={app.people.byLogin()} />
                  </span>
                  <span class="block whitespace-pre-wrap break-words">{c.body}</span>
                </li>
              )}
            </For>
          </ul>
          <form
            class="mt-1.5 flex gap-1.5"
            onSubmit={(ev) => {
              ev.preventDefault();
              void postComment();
            }}
          >
            <input
              class="sy-field sy-field-sm flex-1"
              data-testid="comment-input"
              aria-label="Note"
              maxlength={500}
              placeholder="Note"
              value={comment()}
              onInput={(ev) => setComment(ev.currentTarget.value)}
            />
            <button
              type="submit"
              class="sy-btn sy-btn-sm"
              data-testid="comment-send"
              disabled={!comment().trim() || busy()}
            >
              Post
            </button>
          </form>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Latest digest
          </h3>
          <div
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-12 whitespace-pre-wrap break-words text-[var(--sy-text-secondary)]"
            data-testid="issue-digest"
          >
            {digestText() || 'No digest yet.'}
          </div>
          <IssueCheckoutPrep issueId={props.issue.id} digest={digest()} />
          <div class="mt-1.5 flex flex-wrap items-center gap-1.5">
            <Show when={repos().length > 1}>
              <select
                class="sy-field sy-field-sm"
                data-testid="diff-repo"
                aria-label="Diff repo"
                value={diffRepo()}
                onChange={(ev) => pickDiffRepo(ev.currentTarget.value)}
              >
                <For each={repos()}>
                  {(b) => {
                    const name = () => repoName(b.repo_id);
                    return (
                      <option value={name()} selected={diffRepo() === name()}>
                        {name()}
                      </option>
                    );
                  }}
                </For>
              </select>
            </Show>
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="view-diff"
              disabled={diffBusy()}
              onClick={() => void viewDiff(0)}
            >
              View diff
            </button>
            <Show when={diffTruncated()}>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="diff-more"
                disabled={diffBusy()}
                onClick={() => void viewDiff(diffNext())}
              >
                More
              </button>
            </Show>
          </div>
          <Show when={diffOpen()}>
            <pre
              class="m-0 mt-1.5 max-h-60 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-11 leading-relaxed whitespace-pre-wrap break-words"
              data-testid="issue-diff"
            >
              {diffText()}
            </pre>
            <Show when={diffNote()}>
              {(note) => (
                <p class="m-0 mt-1 fs-11 text-[var(--sy-text-muted)]" data-testid="diff-note">
                  {note()}
                </p>
              )}
            </Show>
          </Show>
        </section>

        <section data-testid="issue-attempts">
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Attempts
          </h3>
          <Show
            when={attempts().length > 0}
            fallback={<p class="m-0 fs-12 text-[var(--sy-text-muted)]">No attempts yet.</p>}
          >
            <div class="overflow-x-auto">
              <table class="w-full text-left fs-12">
                <thead>
                  <tr class="fs-10.5 uppercase tracking-wider text-[var(--sy-text-muted)]">
                    <th class="py-1 pr-2 font-semibold">#</th>
                    <th class="py-1 pr-2 font-semibold">Machine</th>
                    <th class="py-1 pr-2 font-semibold">Agent</th>
                    <th class="py-1 pr-2 font-semibold">Duration</th>
                    <th class="py-1 pr-2 font-semibold">Status</th>
                    <th class="py-1 font-semibold">Verify</th>
                  </tr>
                </thead>
                <tbody>
                  <For each={attempts()}>
                    {(a) => (
                      <tr>
                        <td class="py-0.5 pr-2 font-mono-ide">{a.attempt}</td>
                        <td class="py-0.5 pr-2">{a.machine || a.worker_id || '—'}</td>
                        <td class="py-0.5 pr-2">{attemptAgent(a)}</td>
                        <td class="py-0.5 pr-2">
                          {a.duration_s != null ? `${a.duration_s}s` : '—'}
                        </td>
                        <td class="py-0.5 pr-2">{attemptStatus(a)}</td>
                        <td class="py-0.5">{attemptVerify(a)}</td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </div>
          </Show>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Packet
          </h3>
          <pre
            class="m-0 max-h-40 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-11 leading-relaxed whitespace-pre-wrap break-words"
            data-testid="issue-packet"
          >
            {packetText() || packetNote()}
          </pre>
        </section>

        <Show when={error()}>
          {(err) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="issue-error">
              {err()}
            </p>
          )}
        </Show>

        <div class="flex flex-wrap items-center gap-1.5 pt-2 border-t border-[var(--sy-hairline)]">
          <select
            class="sy-field sy-field-sm"
            data-testid="issue-status"
            aria-label="Move to status"
            value={statusPick()}
            onChange={(ev) => setStatusPick(ev.currentTarget.value as IssueStatus)}
          >
            <For each={STATUSES}>
              {(s) => (
                <option value={s} selected={statusPick() === s}>
                  {s.replace('_', ' ')}
                </option>
              )}
            </For>
          </select>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-primary"
            data-testid="issue-move"
            disabled={busy() || statusPick() === props.issue.status}
            onClick={() => void move()}
          >
            Move
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="issue-requeue"
            disabled={busy()}
            onClick={() => void requeue()}
          >
            Requeue
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="issue-cancel"
            disabled={busy()}
            onClick={() => void cancelIssue()}
          >
            Cancel
          </button>
        </div>
      </div>
    </div>
  );
}

export default IssuePanel;
