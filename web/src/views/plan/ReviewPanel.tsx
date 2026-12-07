import { useInRouter, useNavigate } from '@solidjs/router';
import { For, Show, createEffect, createMemo, createSignal, onSettled, untrack } from 'solid-js';
import {
  type Acceptance,
  type AcceptanceItem,
  type DeliveryPlan,
  approveActionLabel,
  deliveryOutcomeLine,
  prStatusLine,
} from '../../core/models/review.models';
import type { TaskEvent } from '../../core/models/syre.models';
import { sidUrl } from '../../core/routing/sid-links';
import type { WorkItem } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import { KeepToggle } from '../../features/control/KeepToggle';
import { SessionControls } from '../../features/control/SessionControls';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ControlLabel } from '../ControlLabel';
import { receiptsFor } from './review-logic';
import { safeHttpUrl } from '../../shared/safe-url';

export interface ReviewPanelProps {
  item?: WorkItem | null;
  /** Inside the Decisions dialog: no close button; decisions are reported. */
  embedded?: boolean;
  /** Approved or changes requested. */
  onDecided?: () => void;
  class?: string;
}

/**
 * Plan's side panel for the selected card: summary, receipts against acceptance, and the
 * decision (approve, request changes, veto) for review cards; the controls for live ones.
 */
export function ReviewPanel(props: ReviewPanelProps) {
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

  const [events, setEvents] = createSignal<TaskEvent[]>([]);
  const [changing, setChanging] = createSignal(false);
  const [note, setNote] = createSignal('');
  const [sending, setSending] = createSignal(false);
  const [message, setMessage] = createSignal('');
  const [error, setError] = createSignal('');
  const [copiedLink, setCopiedLink] = createSignal(false);
  /** What the work was asked to achieve: the ka issue's items (from the hub), else the prompt's. */
  const [acceptanceInfo, setAcceptanceInfo] = createSignal<Acceptance | null>(null);
  /** What Approve will do (from GET /api/tasks/{id}/delivery). */
  const [deliveryPlan, setDeliveryPlan] = createSignal<DeliveryPlan | null>(null);

  let copyTimer: ReturnType<typeof setTimeout> | null = null;
  onSettled(() => () => {
    if (copyTimer) clearTimeout(copyTimer);
  });

  const item = createMemo(() => props.item ?? null);
  const itemId = createMemo(() => item()?.id ?? '');

  createEffect(
    () => itemId(),
    (id) => {
      const it = untrack(() => props.item ?? null);
      setChanging(false);
      setNote('');
      setMessage('');
      setError('');
      setEvents([]);
      setAcceptanceInfo(null);
      setDeliveryPlan(null);
      if (!id || it?.kind !== 'task') return;
      let cancelled = false;
      app.api
        .getTaskEvents(id)
        .then((r) => {
          if (!cancelled) setEvents(r.events ?? []);
        })
        .catch(() => undefined);
      app.api
        .getTaskAcceptance(id)
        .then((a) => {
          if (!cancelled) setAcceptanceInfo(a);
        })
        .catch(() => undefined);
      app.api
        .getTaskDelivery(id)
        .then((d) => {
          if (!cancelled) setDeliveryPlan(d);
        })
        .catch(() => undefined);
      return () => {
        cancelled = true;
      };
    },
  );

  /** Retention note of a compacted task (its verbose events were dropped). */
  const compactedNote = createMemo(() => {
    const it = item();
    const at = it?.kind === 'task' ? app.fleet.tasksById()[it.id]?.compacted_at : null;
    if (!at) return '';
    const day = new Date(at).toLocaleDateString(undefined, {
      year: 'numeric',
      month: 'short',
      day: 'numeric',
    });
    return `Detailed events of this session were compacted on ${day}; its summary, milestones, errors and your interventions are kept.`;
  });

  const sub = createMemo(() => {
    const it = item();
    if (!it) return '';
    return [it.agent, it.machine, it.projectName, it.status.replace(/_/g, ' ')]
      .filter(Boolean)
      .join(' · ');
  });

  const summary = createMemo(() => {
    const it = item();
    if (!it) return '';
    return it.task?.summary?.trim() || it.now || it.goal;
  });

  const acceptance = createMemo<AcceptanceItem[]>(() => {
    const it = item();
    if (!it) return [];
    return acceptanceInfo()?.items ?? (it.goal ? [{ text: it.goal, done: false }] : []);
  });

  const acceptanceHeading = createMemo(() => {
    const a = acceptanceInfo();
    if (a?.source === 'issue') {
      return `Asked for (from ${[a.issue_id, a.issue_title].filter(Boolean).join(' ')})`;
    }
    if (a?.source === 'prompt') return 'Asked for (from the prompt)';
    return 'Asked for';
  });

  const receipts = createMemo(() => {
    const it = item();
    return it ? receiptsFor(it, events()) : [];
  });

  /** What Approve will do for the selected review item. */
  const approvePreview = createMemo(() => {
    const it = item();
    if (!it || it.kind !== 'task') return '';
    const plan = deliveryPlan();
    if (plan) return approveActionLabel(plan);
    const t = it.task;
    const repo = t?.repo_id ? app.fleet.repos().find((r) => r.id === t.repo_id) : undefined;
    const proj = t?.project_id ? app.fleet.projects().find((p) => p.id === t.project_id) : undefined;
    const settings = app.fleet.settings();
    const hasRemote = !!repo?.remote_url;
    const mode =
      repo?.delivery_mode ||
      proj?.delivery_mode ||
      settings?.default_delivery_mode ||
      (hasRemote ? 'pr_merge' : 'direct');
    const mergeStyle =
      repo?.merge_style || proj?.merge_style || settings?.default_merge_style || 'squash';
    return approveActionLabel(null, {
      mode,
      mergeStyle,
      hasRemote,
      branch: t?.branch,
      review: app.work.reviewOf(it.id),
    });
  });

  /** Linked PR/MR state and checks when one exists. */
  const prInfo = createMemo(() => {
    const it = item();
    if (!it) return null;
    const r = app.work.reviewOf(it.id);
    const p = deliveryPlan();
    const prNumber = r?.pr_number || p?.pr_number || 0;
    if (!prNumber) return null;
    const label = prStatusLine({
      pr_number: prNumber,
      pr_state: r?.pr_state || p?.pr_state,
      pr_checks: r?.pr_checks || p?.pr_checks,
      pr_auto_merge: r?.pr_auto_merge ?? p?.pr_auto_merge,
    });
    return { label, url: r?.pr_url || p?.pr_url || '' };
  });

  const compareUrl = createMemo(() => {
    const it = item();
    if (!it) return '';
    const r = app.work.reviewOf(it.id);
    if (r?.pr_url) return '';
    return r?.compare_url || deliveryPlan()?.compare_url || '';
  });

  /** The decision already made (on the hub, by anyone) and its delivery outcome. */
  const decision = createMemo(() => {
    const it = item();
    const r = it ? app.work.reviewOf(it.id) : undefined;
    if (!r?.decision) return '';
    const who = r.decided_by ? ` by ${r.decided_by}` : '';
    const what =
      r.decision === 'approved'
        ? `Approved${who}.`
        : `Changes requested${who}: ${r.note ?? ''}`;
    return [what, deliveryOutcomeLine(r)].filter(Boolean).join(' ');
  });

  const noteLabel = createMemo(() => {
    const it = item();
    if (!it) return '';
    if (it.kind === 'chat') return 'What should change? (sent to the agent as your next message)';
    if (it.column === 'review') {
      return 'What should change? (sent to the agent in a follow-up session)';
    }
    if (it.live) return 'Type into the session (sent as input, with Enter)';
    return 'What should change?';
  });

  const close = () => {
    navigateTo('/plan');
  };

  const approve = async (it: WorkItem) => {
    setSending(true);
    setError('');
    try {
      const res = await app.work.review(it.id, 'approved');
      const outcome = deliveryOutcomeLine(res.review);
      setMessage(outcome ? `Approved. ${outcome}` : 'Approved. It moves to Done.');
      props.onDecided?.();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not approve');
    } finally {
      setSending(false);
    }
  };

  const toggleExpedite = async (it: WorkItem) => {
    setError('');
    try {
      await app.work.toggleExpedite(it.id);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not change Expedite');
    }
  };

  const openInWork = (it: WorkItem) => {
    app.ui.openInWork(it);
  };

  const copyLink = async (sid: string) => {
    try {
      await navigator.clipboard.writeText(sidUrl(sid));
      setCopiedLink(true);
      if (copyTimer) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => setCopiedLink(false), 1600);
    } catch {
      // ignore
    }
  };

  const sendChanges = async (it: WorkItem) => {
    const trimmed = note().trim();
    if (!trimmed) return;
    setSending(true);
    setError('');
    try {
      if (it.kind === 'chat' && it.chat) {
        if (!app.agentChat.send(it.chat, trimmed)) {
          throw new Error('Not connected to the hub; try again in a moment.');
        }
        setMessage('Sent to the agent.');
      } else if (it.column === 'review' && it.task) {
        // The hub records the change request and hands the note to the agent.
        const res = await app.work.review(it.id, 'changes_requested', trimmed);
        let sent = 'Changes requested.';
        if (res.delivered === 'steered') sent = 'Sent to the session.';
        else if (res.delivered === 'follow_up') {
          await app.fleet.refresh();
          const sid =
            res.follow_up_task_sid ||
            app.fleet.tasksById()[res.follow_up_task_id ?? '']?.sid;
          sent = `Started ${sid ? displayId(sid) : 'a follow-up session'} with your changes.`;
        }
        setMessage([sent, deliveryOutcomeLine(res.review)].filter(Boolean).join(' '));
      } else if (it.live && it.task) {
        await app.api.steerTask(it.id, trimmed);
        setMessage('Sent to the session.');
      }
      setChanging(false);
      setNote('');
      if (it.column === 'review') props.onDecided?.();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not send');
    } finally {
      setSending(false);
    }
  };

  return (
    <div class={['flex flex-col min-h-0', props.class]}>
      <Show
        when={item()}
        fallback={
          <div
            class="p-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]"
            data-testid="review-empty"
          >
            Select a card to see its summary, its receipts against what was asked, and the
            decision: approve, request changes or veto.
          </div>
        }
      >
        {(it) => (
          <div
            class="flex-1 min-h-0 overflow-y-auto px-4 py-3.5 flex flex-col gap-3"
            data-testid="review-panel"
            data-item={it().sid}
          >
            <div class="flex items-center gap-2">
              <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">
                {displayId(it().sid)}
              </span>
              <ControlLabel label={it().control} />
              <span class="flex-1" />
              <Show when={it().sid}>
                <button
                  type="button"
                  class="sy-icon-btn sy-icon-btn-sm"
                  aria-label={copiedLink() ? 'Link copied' : 'Copy link'}
                  data-testid="copy-review-link"
                  onClick={() => void copyLink(it().sid)}
                >
                  <Icon name={copiedLink() ? 'check' : 'link'} size={12} />
                </button>
              </Show>
              <Show when={!props.embedded}>
                <button
                  type="button"
                  class="sy-icon-btn sy-icon-btn-sm"
                  aria-label="Close panel"
                  onClick={close}
                >
                  <Icon name="close" size={12} />
                </button>
              </Show>
            </div>

            <h2 class="m-0 fs-15 font-semibold leading-snug text-[var(--sy-text)]">{it().title}</h2>
            <div class="fs-12 text-[var(--sy-text-secondary)]">{sub()}</div>

            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2.5 fs-12.5 leading-relaxed whitespace-pre-wrap break-words"
              data-testid="review-summary"
            >
              {summary()}
            </div>

            <h3 class="m-0 mt-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
              Receipts vs acceptance
            </h3>
            <div class="grid gap-3">
              <section aria-labelledby="sy-acc-h">
                <h4
                  id="sy-acc-h"
                  class="m-0 mb-1 fs-11 text-[var(--sy-text-muted)]"
                  data-testid="acceptance-source"
                >
                  {acceptanceHeading()}
                </h4>
                <ul class="m-0 p-0 list-none space-y-1" data-testid="acceptance">
                  <For each={acceptance()} keyed={false}>
                    {(a) => (
                      <li class="flex gap-2 fs-12.5">
                        <span
                          class={{
                            'text-[var(--sy-green)]': a().done,
                            'text-[var(--sy-text-muted)]': !a().done,
                          }}
                          aria-hidden="true"
                        >
                          {a().done ? '✓' : '○'}
                        </span>
                        <span class="break-words">
                          <span class="sy-sr-only">{a().done ? 'Done: ' : 'Open: '}</span>
                          {a().text}
                        </span>
                      </li>
                    )}
                  </For>
                </ul>
              </section>
              <section aria-labelledby="sy-rec-h">
                <h4 id="sy-rec-h" class="m-0 mb-1 fs-11 text-[var(--sy-text-muted)]">
                  What it shows for it
                </h4>
                <Show when={receipts().length === 0}>
                  <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
                    No commits, milestones or summary reported yet.
                  </p>
                </Show>
                <ul class="m-0 p-0 list-none space-y-1" data-testid="review-receipts">
                  <For each={receipts()} keyed={false}>
                    {(r) => (
                      <li class="flex gap-2 fs-12.5">
                        <span
                          class={[
                            'shrink-0',
                            {
                              'text-[var(--sy-green)]': r().kind !== 'summary',
                              'text-[var(--sy-text-muted)]': r().kind === 'summary',
                            },
                          ]}
                          aria-hidden="true"
                        >
                          {r().kind === 'summary' ? '¶' : '✓'}
                        </span>
                        <span
                          class={[
                            'break-words',
                            {
                              'font-mono-ide fs-12': r().kind === 'commit' || r().kind === 'diff',
                            },
                          ]}
                        >
                          {r().text}
                        </span>
                      </li>
                    )}
                  </For>
                </ul>
              </section>
            </div>

            <Show when={prInfo()}>
              {(pr) => (
                <div
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-12 flex flex-wrap items-center gap-2"
                  data-testid="review-pr"
                >
                  <Show
                    when={pr().url}
                    fallback={<span class="font-medium text-[var(--sy-text)]">{pr().label}</span>}
                  >
                    {(url) => (
                      <a
                        href={safeHttpUrl(url())}
                        target="_blank"
                        rel="noopener noreferrer"
                        class="underline text-[var(--sy-text)] font-medium"
                      >
                        {pr().label}
                      </a>
                    )}
                  </Show>
                </div>
              )}
            </Show>

            <Show when={compareUrl()}>
              {(cmp) => (
                <div
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-12"
                  data-testid="review-compare-url"
                >
                  <a
                    href={safeHttpUrl(cmp())}
                    target="_blank"
                    rel="noopener noreferrer"
                    class="underline text-[var(--sy-text)]"
                  >
                    Open PR/MR by hand →
                  </a>
                </div>
              )}
            </Show>

            <Show when={decision()}>
              {(d) => (
                <p class="m-0 fs-12 text-[var(--sy-text-secondary)]" data-testid="review-decision">
                  {d()}
                </p>
              )}
            </Show>

            <Show when={!it().observed}>
              <Show
                when={it().column === 'review'}
                fallback={
                  <div class="flex flex-wrap items-center gap-1.5 pt-1">
                    <SessionControls
                      kind={it().kind}
                      sessionId={it().id}
                      status={it().status}
                      showHold={it().live}
                    />
                    <Show when={it().live}>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft"
                        aria-expanded={changing() ? 'true' : 'false'}
                        onClick={() => setChanging((v) => !v)}
                      >
                        Steer…
                      </button>
                    </Show>
                  </div>
                }
              >
                <Show when={approvePreview()}>
                  {(preview) => (
                    <p
                      class="m-0 fs-12 text-[var(--sy-text-secondary)]"
                      data-testid="review-delivery-action"
                    >
                      {preview()}
                    </p>
                  )}
                </Show>
                <div class="flex flex-wrap gap-1.5 pt-1" role="group" aria-label="Decision">
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm bg-[var(--sy-green-soft)] text-[var(--sy-green)]"
                    data-testid="review-approve"
                    disabled={sending()}
                    onClick={() => void approve(it())}
                  >
                    <Icon name="check" size={11} />
                    Approve
                  </button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    data-testid="review-request-changes"
                    aria-expanded={changing() ? 'true' : 'false'}
                    onClick={() => setChanging((v) => !v)}
                  >
                    Request changes
                  </button>
                  <SessionControls
                    kind={it().kind}
                    sessionId={it().id}
                    status={it().status}
                    vetoAlways={true}
                  />
                </div>
              </Show>
            </Show>

            <Show when={changing()}>
              <form
                class="flex flex-col gap-1.5"
                onSubmit={(ev) => {
                  ev.preventDefault();
                  void sendChanges(it());
                }}
              >
                <label class="fs-11.5 text-[var(--sy-text-secondary)]" for="sy-review-note">
                  {noteLabel()}
                </label>
                <textarea
                  id="sy-review-note"
                  rows={3}
                  class="sy-field w-full resize-none fs-12.5"
                  data-testid="review-note"
                  value={note()}
                  onInput={(ev) => setNote(ev.currentTarget.value)}
                />
                <div class="flex justify-end gap-1.5">
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    onClick={() => setChanging(false)}
                  >
                    Cancel
                  </button>
                  <button
                    type="submit"
                    class="sy-btn sy-btn-sm sy-btn-primary"
                    data-testid="review-send"
                    disabled={!note().trim() || sending()}
                  >
                    Send
                  </button>
                </div>
              </form>
            </Show>

            <Show when={message()}>
              {(msg) => (
                <p
                  class="m-0 fs-12 text-[var(--sy-text-secondary)]"
                  role="status"
                  data-testid="review-message"
                >
                  {msg()}
                </p>
              )}
            </Show>

            <Show when={error()}>
              {(err) => (
                <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
                  {err()}
                </p>
              )}
            </Show>

            <div class="flex flex-wrap gap-1.5 pt-2 border-t border-[var(--sy-hairline)]">
              <Show when={!it().observed && (it().kind === 'task' || it().kind === 'chat')}>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="review-open-changes"
                  onClick={() => {
                    // From the Decisions dialog: the drawer takes its place (one modal at a time).
                    if (props.embedded) app.decisions.close();
                    const task = it().kind === 'task' ? it().id : it().chat?.task_id;
                    if (task) app.changes.open({ kind: 'review', taskId: task, title: it().title });
                    else app.changes.open({ kind: 'chat', chatId: it().id, range: { scope: 'merge_base' }, title: it().title });
                  }}
                >
                  <Icon name="file-edit" size={12} />
                  {it().kind === 'task' || it().chat?.task_id ? 'Review changes' : 'Changes'}
                </button>
              </Show>
              <button type="button" class="sy-btn sy-btn-sm" onClick={() => openInWork(it())}>
                <Icon name="orchestrator" size={12} />
                Open in Work
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                aria-pressed={app.work.isExpedited(it().id) ? 'true' : 'false'}
                data-testid="toggle-expedite"
                onClick={() => void toggleExpedite(it())}
              >
                ⚑ {app.work.isExpedited(it().id) ? 'Remove from Expedite' : 'Expedite'}
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                aria-pressed={app.observe.isPinned(it().id) ? 'true' : 'false'}
                onClick={() => app.observe.togglePin(it().id)}
              >
                <Icon name="split" size={12} />
                {app.observe.isPinned(it().id) ? 'Unpin from Observe' : 'Pin to Observe'}
              </button>
              <KeepToggle kind={it().kind} id={it().id} keep={app.work.isKept(it().id)} />
            </div>

            <Show when={compactedNote()}>
              {(cNote) => (
                <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" data-testid="review-compacted">
                  {cNote()}
                </p>
              )}
            </Show>
          </div>
        )}
      </Show>
    </div>
  );
}

export default ReviewPanel;
