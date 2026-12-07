import { useInRouter, useNavigate } from '@solidjs/router';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import {
  type UserRequest,
  type Veto,
  formatDuration,
  resourceLabel,
} from '../../core/models/control.models';
import { isPending } from '../../core/models/question.models';
import { deliveryOutcomeLine } from '../../core/models/review.models';
import {
  type DecisionEntry,
  overrideScope,
  vetoDetails,
  vetoEscalated,
} from '../../core/state/decisions.store';
import { formatSince, fromTextField, queueKey } from '../../core/state/questions-logic';
import type { WorkItem } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import {
  type DeployView,
  changedServices,
  commitRange,
} from '../deploy/deploy.models';
import { KeepToggle } from '../control/KeepToggle';
import { SessionControls } from '../control/SessionControls';
import { PermissionCard } from '../questions/PermissionCard';
import { QuestionCard } from '../questions/QuestionCard';
import { SideConversation } from '../questions/SideConversation';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { Tooltip } from '../../shared/Tooltip';
import { ControlLabel } from '../../views/ControlLabel';
import './DecisionsDialog.css';

const CHANGE_LABEL: Record<string, string> = {
  added: 'new',
  changed: 'new build',
  removed: 'removed',
  unchanged: 'unchanged',
};

function DeployDecisionCard(props: {
  deploy: DeployView;
  pending: boolean;
  decided?: 'approve' | 'deny';
  onDecision: (decision: 'approve' | 'deny') => void;
}) {
  const app = useApp();
  const [note, setNote] = createSignal('');
  const changes = createMemo(() => changedServices(props.deploy));
  const busy = createMemo(() => !!app.deploys.busy()[props.deploy.id]);

  const requester = createMemo(() => {
    const r = props.deploy.requester;
    if (r === 'syre') {
      return props.deploy.trigger === 'promote'
        ? 'Syre: it succeeded in the environment before'
        : 'Syre: a new release';
    }
    if (r === 'orchestrator') return 'The orchestrator';
    return r;
  });

  const decide = async (decision: 'approve' | 'deny') => {
    if (await app.deploys.decide(props.deploy, decision, note().trim() || undefined)) {
      props.onDecision(decision);
    }
  };

  return (
    <article
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3"
      data-testid="decision-deploy"
      data-deploy={props.deploy.sid}
    >
      <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
        Deploy to {props.deploy.environment} · {displayId(props.deploy.sid)}
      </div>
      <h3
        class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]"
        data-testid="deploy-title"
      >
        Release {displayId(props.deploy.release_sid)} of {props.deploy.project} to{' '}
        {props.deploy.environment}
      </h3>
      <dl class="sy-dec-facts m-0 fs-12.5">
        <dt>Replaces</dt>
        <dd data-testid="deploy-from">
          {props.deploy.from_release_sid
            ? `Release ${displayId(props.deploy.from_release_sid)}`
            : 'Nothing yet: the first release here'}
        </dd>
        <dt>Commits</dt>
        <dd>
          <ul class="m-0 p-0 list-none space-y-0.5" data-testid="deploy-commits">
            <For each={props.deploy.commits}>
              {(c) => (
                <li>
                  <span class="font-semibold">{c.repo}</span>
                  <span class="font-mono-ide fs-11.5"> {commitRange(c)}</span>
                  <span class="text-[var(--sy-text-muted)]">
                    {' '}· pipeline {displayId(c.run_sid)}{' '}
                  </span>
                  <span class="text-[var(--sy-green)]" data-testid="deploy-pipeline">
                    passed
                  </span>
                </li>
              )}
            </For>
          </ul>
        </dd>
        <dt>Services</dt>
        <dd data-testid="deploy-services">
          <Show
            when={changes().length > 0}
            fallback="None change (the same builds again)."
          >
            <For each={changes()}>
              {(s, i) => (
                <>
                  <span>
                    {s.name}{' '}
                    <span class="text-[var(--sy-text-muted)]">
                      ({CHANGE_LABEL[s.change] ?? s.change})
                    </span>
                  </span>
                  {i() < changes().length - 1 ? ', ' : ''}
                </>
              )}
            </For>
          </Show>
        </dd>
        <dt>Asked by</dt>
        <dd data-testid="deploy-requester">{requester()}</dd>
      </dl>
      <Show
        when={props.pending}
        fallback={
          <p class="m-0 fs-12.5 text-[var(--sy-green)]" role="status" data-testid="deploy-decided">
            {props.decided === 'deny'
              ? 'Denied: nothing was deployed.'
              : 'Approved: the deploy is on its way.'}
          </p>
        }
      >
        <input
          type="text"
          class="sy-field w-full fs-12.5"
          placeholder="Note if you deny (optional)"
          aria-label="Note if you deny (optional)"
          data-testid="deploy-note"
          value={note()}
          onInput={(ev) => setNote(ev.currentTarget.value)}
        />
        <div class="flex flex-wrap gap-2">
          <button
            type="button"
            class="sy-btn sy-btn-primary h-10"
            data-testid="deploy-approve"
            disabled={busy()}
            onClick={() => void decide('approve')}
          >
            <Icon name="check" size={12} />
            Approve deploy to {props.deploy.environment}
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-soft h-10"
            data-testid="deploy-deny"
            disabled={busy()}
            onClick={() => void decide('deny')}
          >
            Deny
          </button>
        </div>
        <Show when={app.deploys.error()}>
          {(err) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="deploy-error">
              {err()}
            </p>
          )}
        </Show>
        <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
          The target machines fetch the release, start it and check its health; one that fails goes
          back to the release it ran before, with no approval.
        </p>
      </Show>
    </article>
  );
}

function ReviewDecisionCard(props: { item: WorkItem | null; onDecided: () => void }) {
  const app = useApp();
  const [changing, setChanging] = createSignal(false);
  const [note, setNote] = createSignal('');
  const [sending, setSending] = createSignal(false);
  const [message, setMessage] = createSignal('');
  const [error, setError] = createSignal('');

  const approve = async (it: WorkItem) => {
    setSending(true);
    setError('');
    try {
      const res = await app.work.review(it.id, 'approved');
      setMessage(['Approved.', deliveryOutcomeLine(res.review)].filter(Boolean).join(' '));
      props.onDecided();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not approve');
    } finally {
      setSending(false);
    }
  };

  const sendChanges = async (it: WorkItem) => {
    const trimmed = note().trim();
    if (!trimmed) return;
    setSending(true);
    setError('');
    try {
      await app.work.review(it.id, 'changes_requested', trimmed);
      setNote('');
      setChanging(false);
      setMessage('Changes requested.');
      props.onDecided();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not request changes');
    } finally {
      setSending(false);
    }
  };

  return (
    <Show
      when={props.item}
      fallback={
        <div class="p-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="review-empty">
          Select a card to see its summary, its receipts against what was asked, and the decision:
          approve, request changes or veto.
        </div>
      }
    >
      {(it) => {
        const sub = createMemo(() =>
          [it().agent, it().machine, it().projectName, it().status.replace(/_/g, ' ')]
            .filter(Boolean)
            .join(' · '),
        );
        const summary = createMemo(
          () => it().task?.summary?.trim() || it().now || it().goal,
        );
        return (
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
            </div>
            <h2 class="m-0 fs-15 font-semibold leading-snug text-[var(--sy-text)]">{it().title}</h2>
            <div class="fs-12 text-[var(--sy-text-secondary)]">{sub()}</div>
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2.5 fs-12.5 leading-relaxed whitespace-pre-wrap break-words"
              data-testid="review-summary"
            >
              {summary()}
            </div>

            <Show when={!it().observed && it().column === 'review'}>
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
                  vetoAlways
                />
              </div>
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
                  What needs to change?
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
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                onClick={() => {
                  app.decisions.close();
                  app.ui.openInWork(it());
                }}
              >
                <Icon name="orchestrator" size={12} />
                Open in Work
              </button>
              <KeepToggle kind={it().kind} id={it().id} keep={app.work.isKept(it().id)} />
            </div>
          </div>
        );
      }}
    </Show>
  );
}

/**
 * The one Decisions dialog every page opens: a carousel over the whole queue that starts on
 * the item you picked, shows where you are ("2 of 5" and a strip of dots), and moves on to
 * the next unanswered item once you answer (or snooze, or let the orchestrator decide).
 * Questions get the full card with Ask about this inside it; requests, override requests,
 * deploys awaiting approval, vetoes and reviews their own body in the same shell. j/k or
 * arrows (swipe on a phone) move, 1–9 pick an option, ? asks, o hands it to the
 * orchestrator; Esc or × close and focus goes back to where you came from. On a phone it is
 * a full-screen sheet.
 */
export function DecisionsDialog() {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;

  /** Direction of the last move, for the slide (1: forward, -1: back). */
  const [dir, setDir] = createSignal(1);
  const [notes, setNotes] = createSignal<Record<string, string>>({});
  const [decided, setDecided] = createSignal<Record<string, 'approve' | 'deny'>>({});
  const [resolved, setResolved] = createSignal<Record<string, 'done' | 'declined'>>({});
  const [dismissedHere, setDismissedHere] = createSignal<Record<string, boolean>>({});

  let touch: { x: number; y: number } | null = null;

  const panelClass = createMemo(() => {
    const tall = app.questions.threadOpen() || app.decisions.current()?.kind === 'review';
    return (
      'sy-dec-panel max-md:!fixed max-md:!inset-0 max-md:!top-0 max-md:!left-0 max-md:!translate-x-0 max-md:!translate-y-0 max-md:!max-w-none max-md:!max-h-none max-md:!h-dvh max-md:!w-screen shrink-0 flex flex-col bg-[var(--sy-bg-chrome)] overflow-hidden rounded-none md:w-[min(1120px,95vw)] md:max-h-[min(820px,92vh)] md:rounded-[var(--sy-radius-xl)]' +
      (tall ? ' md:h-[min(820px,92vh)]' : '')
    );
  });

  const currentList = createMemo<DecisionEntry[]>(() => {
    const c = app.decisions.current();
    return c ? [c] : [];
  });

  const forward = (fn: () => void) => {
    setDir(1);
    fn();
  };

  const move = (delta: number) => {
    setDir(delta < 0 ? -1 : 1);
    app.decisions.move(delta);
  };

  const go = (e: DecisionEntry) => {
    const target = app.decisions.queue().findIndex((x) => x.key === e.key);
    setDir(target < app.decisions.position().index ? -1 : 1);
    app.decisions.go(e.key);
  };

  /** Esc: close the side conversation first, then the dialog. */
  const onEscape = () => {
    if (app.questions.threadOpen()) app.questions.threadOpen.set(false);
    else app.decisions.close();
  };

  const handleKey = (ev: KeyboardEvent) => {
    if (ev.key === 'Escape') {
      if (fromTextField(ev.target) && (ev.target as HTMLInputElement).value) return;
      ev.preventDefault();
      onEscape();
      return;
    }
    if (fromTextField(ev.target) || ev.defaultPrevented) return;
    if (
      !ev.metaKey &&
      !ev.ctrlKey &&
      !ev.altKey &&
      (ev.key === 'ArrowRight' || ev.key === 'ArrowLeft')
    ) {
      ev.preventDefault();
      move(ev.key === 'ArrowRight' ? 1 : -1);
      return;
    }
    const cur = app.decisions.current();
    const q = cur?.question;
    if (
      !ev.metaKey &&
      !ev.ctrlKey &&
      !ev.altKey &&
      q?.kind === 'permission' &&
      app.questions.canAnswer(q) &&
      q.options?.length
    ) {
      if (ev.key === 'y' || ev.key === 'Y') {
        const allowIdx = q.options.findIndex((o) => o.kind === 'allow_once');
        if (allowIdx >= 0) {
          ev.preventDefault();
          void app.questions.pick(q, allowIdx);
          return;
        }
      }
      if (ev.key === 'n' || ev.key === 'N') {
        const denyIdx = q.options.findIndex(
          (o) => (o.kind ?? '').startsWith('reject') || /^(deny|reject)/i.test(o.label),
        );
        if (denyIdx >= 0) {
          ev.preventDefault();
          void app.questions.pick(q, denyIdx);
          return;
        }
      }
    }
    const k = queueKey(ev);
    if (!k) return;
    switch (k.kind) {
      case 'move':
        ev.preventDefault();
        move(k.delta);
        return;
      case 'pick':
        if (q && app.questions.canAnswer(q) && q.options?.[k.index]) {
          ev.preventDefault();
          void app.questions.pick(q, k.index);
        }
        return;
      case 'ask':
        if (q && isPending(q)) {
          ev.preventDefault();
          app.questions.threadOpen.set(true);
        }
        return;
      case 'delegate':
        if (q && q.status === 'open') {
          ev.preventDefault();
          void app.questions.delegate(q);
        }
        return;
    }
  };

  // Answering, snoozing or handing a question to the orchestrator moves on.
  createEffect(
    () => app.questions.acted(),
    (a) => {
      if (!a) return;
      if (app.decisions.currentKey() === `q:${a.id}`) {
        forward(() => app.decisions.advance(`q:${a.id}`));
      }
    },
  );

  // Keyboard shortcuts & periodic timestamp refresh while dialog is open.
  createEffect(
    () => app.decisions.isOpen(),
    (open) => {
      if (!open || typeof document === 'undefined') return;
      document.addEventListener('keydown', handleKey);
      const timer = setInterval(() => app.decisions.now.set(Date.now()), 15_000);
      return () => {
        document.removeEventListener('keydown', handleKey);
        clearInterval(timer);
      };
    },
  );

  const since = (iso: string | undefined): string => formatSince(iso, app.decisions.now());

  const requestMachine = (r: UserRequest): string =>
    r.machine_name || app.fleet.workersById()[r.worker_id]?.name || '';

  const requestImpactLine = (r: UserRequest): string => {
    const machine = requestMachine(r);
    const target = r.orchestrator
      ? 'Blocking the orchestrator'
      : r.chat_title
        ? `Blocking ${r.chat_title}`
        : machine
          ? `Blocking an agent on ${machine}`
          : 'Blocking an agent';
    return [target, resourceLabel(r.resource)].filter(Boolean).join(' · ');
  };

  const veto = (e: DecisionEntry) =>
    e.veto ? vetoDetails(e.veto) : { reason: '', note: '' };

  const escalated = (v: Veto) => vetoEscalated(v, app.decisions.now());

  const clock = (iso: string | undefined): string =>
    iso ? new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '';

  const scope = (e: DecisionEntry): string => {
    const o = e.override;
    if (!o) return '';
    const machine = o.worker_id ? app.fleet.workersById()[o.worker_id]?.name : undefined;
    const hold = app.control.holds().find((h) => h.id === o.hold_id);
    const session = e.sessionId ? app.work.byId()[e.sessionId] : undefined;
    return overrideScope(
      o,
      machine,
      hold,
      session ? `${displayId(session.sid)} (${session.title})` : undefined,
    );
  };

  const noteFor = (key: string): string => notes()[key] ?? '';
  const setNote = (key: string, value: string) => setNotes((n) => ({ ...n, [key]: value }));

  const decidePolicy = async (e: DecisionEntry, decision: 'approve' | 'deny') => {
    if (!e.policy) return;
    const res = await app.control.decideProposal(e.policy, decision);
    if (!res) return;
    if (res !== true) app.fleet.applyDirective(res);
    setDecided((d) => ({ ...d, [e.key]: decision }));
    forward(() => app.decisions.advance(e.key));
  };

  const decideOverride = async (e: DecisionEntry, decision: 'approve' | 'deny') => {
    if (!e.override) return;
    if (await app.decisions.decideOverride(e.override, decision, noteFor(e.key))) {
      setDecided((d) => ({ ...d, [e.key]: decision }));
      forward(() => app.decisions.advance(e.key));
    }
  };

  const decidedDeploy = (e: DecisionEntry, decision: 'approve' | 'deny') => {
    setDecided((d) => ({ ...d, [e.key]: decision }));
    forward(() => app.decisions.advance(e.key));
  };

  const dismissVeto = async (e: DecisionEntry) => {
    if (!e.veto) return;
    if (await app.decisions.dismissVeto(e.veto)) {
      setDismissedHere((d) => ({ ...d, [e.key]: true }));
      forward(() => app.decisions.advance(e.key, 400));
    }
  };

  const reviewItem = (e: DecisionEntry): WorkItem | null =>
    (e.sessionId && app.work.byId()[e.sessionId]) || e.review || null;

  const resolveRequest = async (e: DecisionEntry, status: 'done' | 'declined') => {
    if (e.request && (await app.control.resolveRequest(e.request, status))) {
      setResolved((r) => ({ ...r, [e.key]: status }));
      forward(() => app.decisions.advance(e.key));
    }
  };

  const remedyShells = async (e: DecisionEntry, action: 'kill' | 'ask' | 'keep') => {
    if (e.shells && (await app.control.remedyShells(e.shells, action))) {
      forward(() => app.decisions.advance(e.key));
    }
  };

  const openSession = (e: DecisionEntry) => {
    const it = e.sessionId ? app.work.byId()[e.sessionId] : undefined;
    if (!it) return;
    app.decisions.close();
    if (navigate) navigate(`/work/${encodeURIComponent(it.sid)}`);
    else app.ui.openInWork(it);
  };

  const onTouchStart = (ev: TouchEvent) => {
    const t = ev.touches[0];
    touch = t ? { x: t.clientX, y: t.clientY } : null;
  };

  const onTouchEnd = (ev: TouchEvent) => {
    const start = touch;
    touch = null;
    const t = ev.changedTouches[0];
    if (!start || !t || fromTextField(ev.target)) return;
    const dx = t.clientX - start.x;
    const dy = t.clientY - start.y;
    if (Math.abs(dx) > 60 && Math.abs(dy) < 40) move(dx < 0 ? 1 : -1);
  };

  return (
    <ModalDialog
      open={app.decisions.isOpen()}
      onOpenChange={(next) => {
        if (!next) onEscape();
      }}
      labelledBy="sy-decisions-dialog-heading"
      panelClass={panelClass()}
    >
      <div class="flex flex-col flex-1 min-h-0" data-testid="questions-panel">
        <header
          class="flex items-center gap-2 h-12 px-3 shrink-0 border-b border-[var(--sy-hairline)]"
          data-testid="decisions-dialog"
        >
          <Icon name="bell" size={15} />
          <h2 id="sy-decisions-dialog-heading" class="m-0 fs-13 font-semibold text-[var(--sy-text)]">
            Decisions
          </h2>
          <Show when={app.decisions.position().total > 0 && !app.decisions.caughtUp()}>
            <span
              class="font-mono-ide fs-11.5 text-[var(--sy-text-muted)]"
              aria-live="polite"
              data-testid="decisions-position"
            >
              {app.decisions.position().index + 1} of {app.decisions.position().total}
            </span>
          </Show>
          <div
            class="sy-dec-dots flex-1 min-w-0 flex items-center gap-1 overflow-x-auto px-2 py-2"
            role="group"
            aria-label="Queue"
          >
            <For each={app.decisions.queue()}>
              {(e, i) => (
                <button
                  type="button"
                  class={[
                    'sy-dec-dot',
                    {
                      'sy-dec-dot-current': e.key === app.decisions.currentKey(),
                      'sy-dec-dot-done': !e.pending,
                    },
                  ]}
                  data-tag={e.tag}
                  aria-current={e.key === app.decisions.currentKey() ? 'step' : undefined}
                  aria-label={`${i() + 1}: ${e.title}`}
                  data-queue-item={e.sid}
                  onClick={() => go(e)}
                />
              )}
            </For>
          </div>
          <span class="hidden lg:inline fs-10.5 text-[var(--sy-text-muted)]">
            <span class="sy-kbd">j</span>/<span class="sy-kbd">k</span> move ·{' '}
            <span class="sy-kbd">1</span>–<span class="sy-kbd">9</span> answer ·{' '}
            <span class="sy-kbd">?</span> ask
          </span>
          <button
            type="button"
            class="sy-icon-btn"
            aria-label="Previous"
            data-testid="decisions-prev"
            disabled={app.decisions.position().index <= 0}
            onClick={() => move(-1)}
          >
            <span class="inline-flex rotate-180">
              <Icon name="chevron-right" size={14} />
            </span>
          </button>
          <button
            type="button"
            class="sy-icon-btn"
            aria-label="Next"
            data-testid="decisions-next"
            disabled={app.decisions.position().index >= app.decisions.position().total - 1}
            onClick={() => move(1)}
          >
            <Icon name="chevron-right" size={14} />
          </button>
          <button
            type="button"
            class="sy-icon-btn"
            aria-label="Close"
            data-testid="questions-close"
            onClick={() => app.decisions.close()}
          >
            <Icon name="close" size={15} />
          </button>
        </header>

        <Show when={app.questions.error() || app.control.error()}>
          {(err) => (
            <div
              role="alert"
              class="px-4 py-2 fs-12 text-[var(--sy-red)] bg-[var(--sy-red-soft)] shrink-0"
              data-testid="questions-error"
            >
              {err()}
            </div>
          )}
        </Show>

        <div
          class="flex flex-1 min-h-0"
          onTouchStart={onTouchStart}
          onTouchEnd={onTouchEnd}
        >
          <main
            class="flex-1 min-w-0 min-h-0 overflow-y-auto"
            aria-live="polite"
            data-testid="questions-detail"
          >
            <Show
              when={!app.decisions.caughtUp()}
              fallback={
                <div
                  class="sy-dec-slide h-full min-h-[220px] flex flex-col items-center justify-center gap-2 text-center p-6"
                  role="status"
                  data-testid="decisions-caught-up"
                >
                  <span class="text-[var(--sy-green)]">
                    <Icon name="check-circle" size={28} />
                  </span>
                  <p class="m-0 fs-15 font-semibold text-[var(--sy-text)]">All caught up</p>
                  <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">
                    No other decisions waiting right now.
                  </p>
                </div>
              }
            >
              <For
                each={currentList()}
                keyed={(item) => item.key}
                fallback={
                  <p class="p-5 fs-12.5 text-[var(--sy-text-muted)]" data-testid="questions-empty">
                    No pending decisions. When an agent anywhere in the fleet needs a decision, it
                    shows up here.
                  </p>
                }
              >
                {(e) => (
                  <div
                    class={['sy-dec-slide p-3 md:p-5', { 'sy-dec-from-left': dir() < 0 }]}
                    data-entry={e().key}
                  >
                    <Switch>
                      <Match when={e().kind === 'question' ? e().question : undefined}>
                        {(q) => (
                          <>
                            <Show
                              when={q().kind === 'permission'}
                              fallback={<QuestionCard question={q()} />}
                            >
                              <PermissionCard question={q()} />
                            </Show>
                            <Show when={!app.questions.threadOpen() && q().messages.length > 0}>
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm mt-2"
                                data-testid="thread-reopen"
                                onClick={() => app.questions.threadOpen.set(true)}
                              >
                                Show side conversation ({q().messages.length})
                              </button>
                            </Show>
                          </>
                        )}
                      </Match>

                      <Match when={e().kind === 'request' ? e().request : undefined}>
                        {(r) => (
                          <article
                            class={[
                              'rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3',
                              { 'ring-1 ring-[var(--sy-amber-soft)]': e().pending },
                            ]}
                            data-testid="decision-request"
                            data-request={e().sid}
                            data-impact={e().impact ?? undefined}
                          >
                            <header class="flex flex-wrap items-center gap-x-2 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
                              <span class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
                                <Icon name={r().orchestrator ? 'orchestrator' : 'hand'} size={13} />
                                <span class="font-medium">
                                  {r().orchestrator ? 'Orchestrator' : 'Agent'}
                                </span>
                              </span>
                              <Show when={r().chat_title}>
                                {(ct) => (
                                  <>
                                    <span>·</span>
                                    <Tooltip text={r().chat_sid || ''}>
                                      <span class="truncate max-w-[220px]">{ct()}</span>
                                    </Tooltip>
                                  </>
                                )}
                              </Show>
                              <Show when={requestMachine(r())}>
                                {(machine) => (
                                  <>
                                    <span>·</span>
                                    <span>{machine()}</span>
                                  </>
                                )}
                              </Show>
                              <span class="flex-1" />
                              <Show when={e().pending}>
                                <span
                                  class="inline-flex items-center gap-1 text-[var(--sy-amber)]"
                                  data-testid="request-blocked"
                                >
                                  <Icon name="clock" size={11} />
                                  blocked {since(r().created_at)}
                                </span>
                              </Show>
                            </header>
                            <div class="space-y-1">
                              <div class="flex items-center gap-1.5 fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
                                <Icon name="hand" size={12} />
                                Action requested
                                <span class="font-mono-ide normal-case tracking-normal text-[var(--sy-text-muted)]">
                                  {displayId(e().sid)}
                                </span>
                              </div>
                              <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]">
                                {r().description}
                              </h3>
                              <p
                                class="m-0 fs-12 text-[var(--sy-text-secondary)]"
                                data-testid="request-impact"
                              >
                                {requestImpactLine(r())}
                              </p>
                            </div>
                            <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">
                              Mark it done once you&apos;ve done it and the agent carries on;
                              decline and it is told you won&apos;t.
                            </p>
                            <Show
                              when={e().pending}
                              fallback={
                                <p
                                  class="m-0 fs-12.5 text-[var(--sy-green)]"
                                  role="status"
                                  data-testid="request-resolved"
                                >
                                  {resolved()[e().key] === 'declined' ? 'Declined' : 'Done'}: the
                                  agent was told.
                                </p>
                              }
                            >
                              <div class="flex flex-wrap gap-2">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-primary h-10"
                                  data-testid={`request-done-${e().sid}`}
                                  disabled={app.control.isBusy(r().id)}
                                  onClick={() => void resolveRequest(e(), 'done')}
                                >
                                  <Icon name="check" size={12} />
                                  Mark done
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-soft h-10"
                                  data-testid={`request-decline-${e().sid}`}
                                  disabled={app.control.isBusy(r().id)}
                                  onClick={() => void resolveRequest(e(), 'declined')}
                                >
                                  Decline
                                </button>
                              </div>
                            </Show>
                          </article>
                        )}
                      </Match>

                      <Match when={e().kind === 'policy' ? e().policy : undefined}>
                        {(p) => (
                          <article
                            class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3"
                            data-testid="decision-policy"
                            data-policy={e().sid}
                          >
                            <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
                              The orchestrator wants to change policy · {displayId(e().sid)}
                            </div>
                            <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]">
                              {p().summary || e().title}
                            </h3>
                            <Show when={p().reason}>
                              {(reason) => (
                                <p
                                  class="m-0 fs-12.5 text-[var(--sy-text-secondary)]"
                                  data-testid="policy-reason"
                                >
                                  {reason()}
                                </p>
                              )}
                            </Show>
                            <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
                              Approving applies it, attributed to you via Orchestrator. You can undo
                              it from Actions.
                            </p>
                            <Show
                              when={e().pending}
                              fallback={
                                <p
                                  class="m-0 fs-12.5 text-[var(--sy-green)]"
                                  role="status"
                                  data-testid="policy-decided"
                                >
                                  {decided()[e().key] === 'deny' ? 'Denied' : 'Approved'}: the
                                  change{' '}
                                  {decided()[e().key] === 'deny'
                                    ? 'was not applied'
                                    : 'is in effect'}
                                  .
                                </p>
                              }
                            >
                              <div class="flex flex-wrap gap-2">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-primary h-10"
                                  data-testid="policy-approve"
                                  disabled={app.control.isBusy(p().id)}
                                  onClick={() => void decidePolicy(e(), 'approve')}
                                >
                                  <Icon name="check" size={12} />
                                  Approve
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-soft h-10"
                                  data-testid="policy-deny"
                                  disabled={app.control.isBusy(p().id)}
                                  onClick={() => void decidePolicy(e(), 'deny')}
                                >
                                  Deny
                                </button>
                              </div>
                            </Show>
                          </article>
                        )}
                      </Match>

                      <Match when={e().kind === 'override' ? e().override : undefined}>
                        {(o) => (
                          <article
                            class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3"
                            data-testid="decision-override"
                            data-override={e().sid}
                          >
                            <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
                              The orchestrator asks for an override · {displayId(e().sid)}
                            </div>
                            <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]">
                              {e().title}
                            </h3>
                            <dl class="sy-dec-facts m-0 fs-12.5">
                              <dt>Scope</dt>
                              <dd data-testid="override-scope">{scope(e())}</dd>
                              <dt>Duration</dt>
                              <dd data-testid="override-duration">
                                {formatDuration(o().duration_seconds)} from when you approve, then
                                it expires by itself
                              </dd>
                              <dt>Reason</dt>
                              <dd data-testid="override-reason">{o().reason}</dd>
                              <dt>If you approve</dt>
                              <dd data-testid="override-consequences">{o().consequences}</dd>
                            </dl>
                            <Show
                              when={e().pending}
                              fallback={
                                <p
                                  class="m-0 fs-12.5 text-[var(--sy-green)]"
                                  role="status"
                                  data-testid="override-decided"
                                >
                                  {decided()[e().key] === 'deny' ? 'Denied' : 'Approved'}: the
                                  orchestrator was told.
                                </p>
                              }
                            >
                              <input
                                type="text"
                                class="sy-field w-full fs-12.5"
                                placeholder="Note for the orchestrator (optional)"
                                aria-label="Note for the orchestrator (optional)"
                                data-testid="override-note"
                                value={noteFor(e().key)}
                                onInput={(ev) => setNote(e().key, ev.currentTarget.value)}
                              />
                              <div class="flex flex-wrap gap-2">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-primary h-10"
                                  data-testid="override-approve"
                                  disabled={app.control.isBusy(o().id)}
                                  onClick={() => void decideOverride(e(), 'approve')}
                                >
                                  <Icon name="check" size={12} />
                                  Approve for {formatDuration(o().duration_seconds)}
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-soft h-10"
                                  data-testid="override-deny"
                                  disabled={app.control.isBusy(o().id)}
                                  onClick={() => void decideOverride(e(), 'deny')}
                                >
                                  Deny
                                </button>
                              </div>
                              <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
                                Syre enforces an approved override until it expires, counts whether
                                it was used, and tells the orchestrator your decision either way.
                              </p>
                            </Show>
                          </article>
                        )}
                      </Match>

                      <Match when={e().kind === 'veto' ? e().veto : undefined}>
                        {(v) => {
                          const late = createMemo(() => escalated(v()));
                          const details = createMemo(() => veto(e()));
                          return (
                            <article
                              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-red-soft)] p-4 space-y-3"
                              data-testid="decision-veto"
                              data-veto={v().sid}
                              data-veto-status={late() ? 'escalated' : v().status}
                            >
                              <div class="flex items-center gap-2">
                                <span class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-red)]">
                                  Veto · {details().reason}
                                </span>
                                <Show when={late() && e().pending}>
                                  <span
                                    class="sy-badge sy-dec-late"
                                    data-testid="veto-escalated"
                                  >
                                    Not acknowledged
                                  </span>
                                </Show>
                              </div>
                              <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]">
                                {e().title}
                              </h3>
                              <Show when={details().note}>
                                <p class="m-0 fs-13 text-[var(--sy-text-secondary)]">
                                  “{details().note}”
                                </p>
                              </Show>
                              <ol
                                class="m-0 p-0 list-none space-y-1 fs-12.5"
                                data-testid="veto-steps"
                              >
                                <li>
                                  <span class="text-[var(--sy-green)]" aria-hidden="true">
                                    ✓
                                  </span>{' '}
                                  Sent and enforced: its processes were stopped and it is on hold
                                </li>
                                <Show
                                  when={v().delivered_at}
                                  fallback={
                                    <li>
                                      <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                                        ○
                                      </span>{' '}
                                      Waiting to tell the orchestrator (or the vetoed chat) on its
                                      next turn
                                    </li>
                                  }
                                >
                                  {(deliveredAt) => (
                                    <li>
                                      <span class="text-[var(--sy-green)]" aria-hidden="true">
                                        ✓
                                      </span>{' '}
                                      Told to {v().delivered_to || 'the agent'} at{' '}
                                      {clock(deliveredAt())}
                                    </li>
                                  )}
                                </Show>
                                <Switch
                                  fallback={
                                    <li data-testid="veto-waiting">
                                      <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                                        ○
                                      </span>{' '}
                                      Waiting for the agent to acknowledge it on its next turn; this
                                      resolves by itself (escalates at {clock(v().ack_deadline)})
                                    </li>
                                  }
                                >
                                  <Match when={!e().pending}>
                                    <li data-testid="veto-resolved">
                                      <span class="text-[var(--sy-green)]" aria-hidden="true">
                                        ✓
                                      </span>{' '}
                                      {dismissedHere()[e().key]
                                        ? 'Dismissed by you'
                                        : 'Acknowledged by the agent on its next turn'}
                                    </li>
                                  </Match>
                                  <Match when={late()}>
                                    <li>
                                      <span class="text-[#f3a3a3]" aria-hidden="true">
                                        !
                                      </span>{' '}
                                      Not acknowledged by {clock(v().ack_deadline)}: the agent has
                                      not finished a turn with the veto yet. Check the session, or
                                      dismiss this once you are sure it got the message.
                                    </li>
                                  </Match>
                                </Switch>
                              </ol>
                              <Show when={e().pending}>
                                <div class="flex flex-wrap gap-2">
                                  <Show when={late()}>
                                    <button
                                      type="button"
                                      class="sy-btn sy-btn-primary h-10"
                                      data-testid="veto-dismiss"
                                      disabled={app.control.isBusy(v().id)}
                                      onClick={() => void dismissVeto(e())}
                                    >
                                      Dismiss
                                    </button>
                                  </Show>
                                  <Show when={e().sessionId && app.work.byId()[e().sessionId!]}>
                                    <button
                                      type="button"
                                      class="sy-btn sy-btn-soft h-10"
                                      onClick={() => openSession(e())}
                                    >
                                      Open the session
                                    </button>
                                  </Show>
                                </div>
                              </Show>
                            </article>
                          );
                        }}
                      </Match>

                      <Match when={e().kind === 'deploy' ? e().deploy : undefined}>
                        {(d) => (
                          <DeployDecisionCard
                            deploy={d()}
                            pending={e().pending}
                            decided={decided()[e().key]}
                            onDecision={(decision) => decidedDeploy(e(), decision)}
                          />
                        )}
                      </Match>

                      <Match when={e().kind === 'shells' ? e().shells : undefined}>
                        {(r) => (
                          <article
                            class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3"
                            data-testid="decision-shells"
                            data-shells={e().sid}
                          >
                            <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
                              Shells left running
                            </div>
                            <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]">
                              {e().title}
                            </h3>
                            <p class="m-0 fs-12.5 text-[var(--sy-text-secondary)]">{e().meta}</p>
                            <Show when={r().shell_list?.length}>
                              <ul
                                class="m-0 p-0 list-none space-y-1 fs-12"
                                data-testid="shells-list"
                              >
                                <For each={r().shell_list ?? []}>
                                  {(s) => (
                                    <li class="flex items-baseline gap-2 min-w-0">
                                      <Tooltip text={s.command}>
                                        <code class="font-mono-ide fs-11.5 text-[var(--sy-text)] truncate">
                                          {s.command}
                                        </code>
                                      </Tooltip>
                                      <span class="shrink-0 text-[var(--sy-text-muted)]">
                                        pid {s.pid}
                                      </span>
                                    </li>
                                  )}
                                </For>
                              </ul>
                            </Show>
                            <Show
                              when={e().pending}
                              fallback={
                                <p class="m-0 fs-12.5 text-[var(--sy-green)]" role="status">
                                  Done.
                                </p>
                              }
                            >
                              <div class="flex flex-wrap gap-2">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-primary h-10"
                                  data-testid="shells-kill"
                                  disabled={app.control.isBusy(r().id)}
                                  onClick={() => void remedyShells(e(), 'kill')}
                                >
                                  Kill all
                                </button>
                                <Show when={r().can_ask}>
                                  <button
                                    type="button"
                                    class="sy-btn sy-btn-soft h-10"
                                    data-testid="shells-ask"
                                    disabled={app.control.isBusy(r().id)}
                                    onClick={() => void remedyShells(e(), 'ask')}
                                  >
                                    Ask agent to clean up
                                  </button>
                                </Show>
                                <Tooltip text="Hides this for a day">
                                  <button
                                    type="button"
                                    class="sy-btn sy-btn-soft h-10"
                                    data-testid="shells-keep"
                                    disabled={app.control.isBusy(r().id)}
                                    onClick={() => void remedyShells(e(), 'keep')}
                                  >
                                    Keep running
                                  </button>
                                </Tooltip>
                              </div>
                              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
                                Change what Syre does about shells left running in Settings → Shells
                                left running.
                              </p>
                            </Show>
                          </article>
                        )}
                      </Match>

                      <Match when={e().kind === 'review'}>
                        <div
                          class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] min-h-[320px] flex flex-col"
                          data-testid="decision-review"
                        >
                          <ReviewDecisionCard
                            item={reviewItem(e())}
                            onDecided={() => app.decisions.advance(e().key)}
                          />
                        </div>
                      </Match>
                    </Switch>
                  </div>
                )}
              </For>
            </Show>
          </main>

          <Show when={app.questions.threadOpen() ? app.decisions.current()?.question : undefined}>
            {(q) => (
              <div class="fixed inset-0 z-50 flex flex-col justify-end md:static md:z-auto md:w-[400px] md:shrink-0 md:border-l md:border-[var(--sy-hairline)]">
                <div
                  class="sy-backdrop flex-1 md:hidden"
                  onClick={() => app.questions.threadOpen.set(false)}
                />
                <aside
                  class="sy-drawer-bottom md:animate-none h-[80vh] md:h-full flex flex-col bg-[var(--sy-surface-1)] rounded-t-[var(--sy-radius-xl)] md:rounded-none shadow-2xl md:shadow-none"
                  aria-label="Side conversation"
                  data-testid="side-conversation"
                >
                  <SideConversation
                    question={q()}
                    onClose={() => app.questions.threadOpen.set(false)}
                  />
                </aside>
              </div>
            )}
          </Show>
        </div>
      </div>
    </ModalDialog>
  );
}

export default DecisionsDialog;
