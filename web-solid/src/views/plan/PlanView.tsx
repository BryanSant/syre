import { useInRouter, useNavigate, useParams } from '@solidjs/router';
import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { routeSid } from '../../core/routing/sid-links';
import type { WorkColumn } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import { isApplePlatform, shortcutLabel } from '../../layout/hotkey.service';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { IssueId } from '../../shared/IssueId';
import { ControlLabel } from '../ControlLabel';
import { ItemSpinner } from '../ItemSpinner';
import { PaneSash } from '../PaneSash';
import { isPhoneWidth } from '../media';
import { type EntryContext, boardContext } from '../session-entry';
import { MIN_MAIN_WIDTH, VIEW_PANELS, fitSidePanels } from '../view-ui.store';
import { AutopilotControl } from './AutopilotControl';
import {
  type BoardCard,
  type BoardColumn,
  type SwimlaneBy,
  buildIssueBoard,
  defaultLaneBy,
} from './board-logic';
import { IssuePanel } from './IssuePanel';
import { NewIssueDialog } from './NewIssueDialog';
import { ReviewPanel } from './ReviewPanel';
import './PlanView.css';

export const COLUMN_LABELS: Record<BoardColumn, string> = {
  backlog: 'Backlog',
  queued: 'Queued',
  running: 'Running',
  awaiting_decision: 'Awaiting decision',
  review: 'Review',
  done: 'Done',
};

const VIEW_KEY = 'syre.plan.view';
const LANE_KEY = 'syre.plan.lanes';
const FLIP_EASE_OUT = 'cubic-bezier(0.16, 1, 0.3, 1)';

function loadView(): 'board' | 'list' {
  try {
    return localStorage.getItem(VIEW_KEY) === 'list' ? 'list' : 'board';
  } catch {
    return 'board';
  }
}

function loadLane(): SwimlaneBy | null {
  try {
    const v = localStorage.getItem(LANE_KEY);
    if (v === 'epic' || v === 'initiative' || v === 'project') return v;
  } catch {
    // ignore
  }
  return null;
}

function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia('(prefers-reduced-motion: reduce)').matches
    : false;
}

function leaseLine(card: BoardCard): string {
  return [card.leaseMachine, card.leaseAgent].filter(Boolean).join(' · ');
}

function cardSub(card: BoardCard): string {
  const it = card.work;
  if (!it) return card.now;
  const who = it.sessionKind === 'terminal' ? 'terminal' : it.agent;
  const tail = it.stale
    ? 'machine not reporting'
    : it.column === 'running' || it.column === 'awaiting_decision' || it.column === 'queued'
      ? it.now
      : '';
  return [who, it.machine, tail].filter(Boolean).join(' · ');
}

/**
 * 2 Plan: the flow board. Columns follow issue status. Swimlanes are Expedite plus
 * one per epic, initiative or project. Ad-hoc tasks and chats with no issue stay
 * on the board. ⌘B toggles board and list; a phone opens on the list.
 */
export function PlanView() {
  const app = useApp();
  const inRouter = useInRouter();
  const params = inRouter ? useParams<{ sid?: string }>() : ({} as { sid?: string });
  const routerNavigate = inRouter ? useNavigate() : null;

  const navigateTo = (path: string) => {
    if (routerNavigate) {
      routerNavigate(path);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', path);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
  };

  const toggleViewShortcut = shortcutLabel('b', false, isApplePlatform());
  const reviewSpec = VIEW_PANELS['plan'].right!;

  const sid = createMemo(() => routeSid(params.sid ?? ''));
  const [view, setViewState] = createSignal<'board' | 'list'>(
    isPhoneWidth() ? 'list' : loadView(),
  );
  const [laneChoice, setLaneChoice] = createSignal<SwimlaneBy | null>(loadLane());
  const [showBacklog, setShowBacklog] = createSignal(false);
  const [showClosed, setShowClosed] = createSignal(false);
  const [creating, setCreating] = createSignal(false);
  const [containerWidth, setContainerWidth] = createSignal(0);

  const laneBy = createMemo(() => laneChoice() ?? defaultLaneBy(app.issues.issues()));

  const discoveryPreviewNames = createMemo(() => {
    const names = app.projectDiscovery.proposals().map((p) => p.suggested_name || p.key);
    return names.length <= 3
      ? names.join(', ')
      : `${names.slice(0, 3).join(', ')} +${names.length - 3} more`;
  });

  const board = createMemo(() =>
    buildIssueBoard({
      issues: app.issues.issues(),
      edges: app.issues.edges(),
      digests: app.issues.digests(),
      projects: app.fleet.projects(),
      workers: app.fleet.workersById(),
      tasks: app.fleet.tasks(),
      adHoc: app.work.items(),
      taskActivity: (id) => app.work.taskActivity(id),
      issueStall: (tk) =>
        (tk.lease?.task_id ? app.stalls.forTask(tk.lease.task_id) : undefined) ??
        app.stalls.byIssue()[tk.id],
      now: app.stalls.now(),
      expedited: (id) => app.work.isExpedited(id),
      laneBy: laneBy(),
      showBacklog: showBacklog(),
      showClosed: showClosed(),
    }),
  );

  const selectedIssue = createMemo(() => {
    const s = sid();
    if (!s) return null;
    return app.issues.bySid(s) ?? null;
  });

  const selectedWork = createMemo(() => {
    if (selectedIssue()) return null;
    const s = sid();
    return s ? (app.work.bySid(s) ?? null) : null;
  });

  const missingSid = createMemo(() => {
    const s = sid();
    if (!s || selectedIssue() || selectedWork()) return '';
    if (!app.ui.workLoaded() || !app.issues.loaded()) return '';
    return s;
  });

  const reviewWidth = createMemo(
    () =>
      fitSidePanels(containerWidth(), null, {
        preferred: app.ui.panelWidth('plan', 'right'),
        min: reviewSpec.minWidth,
        max: reviewSpec.maxWidth,
      }).right,
  );

  const reviewMaxWidth = createMemo(() => {
    const cw = containerWidth();
    if (cw <= 0) return reviewSpec.maxWidth;
    return Math.max(
      reviewSpec.minWidth,
      Math.min(reviewSpec.maxWidth, Math.floor(cw - MIN_MAIN_WIDTH)),
    );
  });

  const countOf = (c: BoardColumn): number =>
    board().lanes.reduce((n, l) => n + l.cells[c].length, 0);

  const columnCards = (c: BoardColumn): BoardCard[] =>
    board().lanes.flatMap((l) => l.cells[c]);

  const empty = createMemo(() => board().columns.every((c) => countOf(c) === 0));

  const setView = (v: 'board' | 'list') => {
    setViewState(v);
    try {
      localStorage.setItem(VIEW_KEY, v);
    } catch {
      // ignore
    }
  };

  const setLane = (v: SwimlaneBy) => {
    setLaneChoice(v);
    try {
      localStorage.setItem(LANE_KEY, v);
    } catch {
      // ignore
    }
  };

  // Opening a card reveals the Review panel if the user hid it (as VS Code reveals a view).
  createEffect(
    () => sid(),
    (currentSid) => {
      if (currentSid) app.ui.setPanel('plan', 'right', true);
    },
  );

  // ⌘B / Ctrl+B toggles between Board and List views.
  onSettled(() => {
    if (typeof document === 'undefined') return;
    const onKey = (ev: KeyboardEvent) => {
      const target = ev.target as HTMLElement | null;
      const typing =
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable);
      if (typing) return;
      if ((ev.metaKey || ev.ctrlKey) && !ev.altKey && ev.key.toLowerCase() === 'b') {
        ev.preventDefault();
        setView(view() === 'board' ? 'list' : 'board');
      }
    };
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  });

  // Track split row width to clamp the right Review pane without crushing the board.
  let splitRowEl: HTMLDivElement | undefined;
  onSettled(() => {
    const row = splitRowEl;
    if (!row) return;
    const measure = () => setContainerWidth(row.clientWidth);
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(row);
    return () => observer.disconnect();
  });

  // Lightweight FLIP animation for cards moving between columns/lanes on the board.
  let boardEl: HTMLDivElement | undefined;
  let prevPositions = new Map<string, { left: number; top: number }>();
  const activeAnims = new WeakMap<HTMLElement, Animation>();
  let lastReset: SwimlaneBy | null = null;
  let flipInitialized = false;

  createEffect(
    () => ({ b: board(), lane: laneBy(), v: view() }),
    ({ lane, v }) => {
      if (v !== 'board' || !boardEl) {
        prevPositions.clear();
        flipInitialized = false;
        return;
      }
      if (lastReset !== null && lane !== lastReset) {
        prevPositions.clear();
        flipInitialized = false;
      }
      lastReset = lane;

      const host = boardEl;
      const hostRect = host.getBoundingClientRect();
      const scrollLeft = host.scrollLeft;
      const scrollTop = host.scrollTop;
      const toPos = (r: DOMRect) => ({
        left: r.left - hostRect.left + scrollLeft,
        top: r.top - hostRect.top + scrollTop,
      });

      const nodes = host.querySelectorAll<HTMLElement>('[data-flip-id]');
      const nextPositions = new Map<string, { left: number; top: number }>();
      const moves: Array<{ el: HTMLElement; dx: number; dy: number }> = [];
      const entered: HTMLElement[] = [];
      const shouldAnimate = flipInitialized && !prefersReducedMotion();

      for (const node of nodes) {
        const id = node.dataset['flipId'];
        if (!id) continue;
        const running = activeAnims.get(node);
        const visualPos = running ? toPos(node.getBoundingClientRect()) : null;
        if (running) {
          running.cancel();
          activeAnims.delete(node);
        }
        const rect = node.getBoundingClientRect();
        if (rect.width === 0 && rect.height === 0) continue;
        const pos = toPos(rect);
        nextPositions.set(id, pos);
        if (!shouldAnimate) continue;
        const prev = visualPos ?? prevPositions.get(id);
        if (prev) {
          const dx = prev.left - pos.left;
          const dy = prev.top - pos.top;
          if (Math.abs(dx) > 1 || Math.abs(dy) > 1) moves.push({ el: node, dx, dy });
        } else {
          entered.push(node);
        }
      }

      prevPositions = nextPositions;
      flipInitialized = true;

      for (const { el, dx, dy } of moves) {
        if (typeof el.animate !== 'function') continue;
        const anim = el.animate(
          [
            { transform: `translate3d(${dx}px, ${dy}px, 0)` },
            { transform: 'translate3d(0, 0, 0)' },
          ],
          { duration: 210, easing: FLIP_EASE_OUT },
        );
        activeAnims.set(el, anim);
        anim.onfinish = () => {
          if (activeAnims.get(el) === anim) activeAnims.delete(el);
        };
      }
      for (const el of entered) {
        if (typeof el.animate !== 'function') continue;
        const anim = el.animate(
          [
            { opacity: 0, transform: 'scale(0.98)' },
            { opacity: 1, transform: 'scale(1)' },
          ],
          { duration: 160, easing: FLIP_EASE_OUT },
        );
        activeAnims.set(el, anim);
        anim.onfinish = () => {
          if (activeAnims.get(el) === anim) activeAnims.delete(el);
        };
      }
    },
  );

  /** New task: the project the board is showing (docs/design/work-context.md). */
  const newTaskContext = (): EntryContext => boardContext(selectedIssue());

  const isSelected = (card: BoardCard): boolean => {
    const s = sid();
    return !!s && (s === card.sid || s === card.id);
  };

  const selectCard = (card: BoardCard) => {
    if (card.kind !== 'issue' && card.work) {
      const it = card.work;
      const e =
        (it.column === 'awaiting_decision' || it.column === 'review') &&
        (it.column as WorkColumn)
          ? app.decisions.entryFor(it.id)
          : undefined;
      if (e) {
        app.decisions.open(e.key);
        return;
      }
    }
    navigateTo(`/plan/${encodeURIComponent(card.sid)}`);
  };

  const clear = () => {
    navigateTo('/plan');
  };

  return (
    <div class="flex flex-col h-full min-h-0">
      <div class="flex flex-wrap items-center gap-3 px-4 pt-3 pb-2 fs-12.5 shrink-0">
        <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-muted)]">
          Lanes
          <select
            class="sy-field sy-field-sm"
            data-testid="lane-by"
            aria-label="Swimlanes"
            value={laneBy()}
            onChange={(ev) => setLane(ev.currentTarget.value as SwimlaneBy)}
          >
            <option value="epic" selected={laneBy() === 'epic'}>
              Epic
            </option>
            <option value="initiative" selected={laneBy() === 'initiative'}>
              Initiative
            </option>
            <option value="project" selected={laneBy() === 'project'}>
              Project
            </option>
          </select>
        </label>

        <div
          class="inline-flex rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-0.5"
          role="group"
          aria-label="View"
        >
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            aria-pressed={view() === 'board' ? 'true' : 'false'}
            data-testid="view-board"
            onClick={() => setView('board')}
          >
            Board
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            aria-pressed={view() === 'list' ? 'true' : 'false'}
            data-testid="view-list"
            onClick={() => setView('list')}
          >
            List
          </button>
        </div>

        <span class="sy-kbd" aria-hidden="true">
          {toggleViewShortcut}
        </span>

        <button
          type="button"
          class="sy-btn sy-btn-sm"
          aria-pressed={showBacklog() ? 'true' : 'false'}
          data-testid="show-backlog"
          onClick={() => setShowBacklog((v) => !v)}
        >
          Backlog
        </button>

        <button
          type="button"
          class="sy-btn sy-btn-sm"
          aria-pressed={showClosed() ? 'true' : 'false'}
          data-testid="show-closed"
          onClick={() => setShowClosed((v) => !v)}
        >
          Failed &amp; canceled
        </button>

        <AutopilotControl />

        <span class="ml-auto hidden xl:inline text-[var(--sy-text-secondary)]">
          Syre moves the cards; you review and decide.
        </span>

        <button
          type="button"
          class="sy-btn sy-btn-sm"
          data-testid="open-projects"
          onClick={() => app.ui.projectsOpen.set(true)}
        >
          <Icon name="project" size={12} />
          Projects
        </button>

        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft"
          data-testid="new-issue"
          onClick={() => setCreating(true)}
        >
          <Icon name="plus" size={12} />
          New issue
        </button>

        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft"
          data-testid="new-task"
          onClick={() => app.ui.newSession('chat', null, newTaskContext())}
        >
          <Icon name="plus" size={12} />
          New task
        </button>
      </div>

      <Show when={missingSid()}>
        {(missing) => (
          <div
            class="mx-4 mb-2 flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3 py-2 fs-12.5 text-[var(--sy-text-secondary)] shrink-0"
            role="status"
            data-testid="work-not-found"
          >
            <span>No work item {displayId(missing())} here (it may have been removed).</span>
            <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" onClick={clear}>
              Clear
            </button>
          </div>
        )}
      </Show>

      <Show
        when={
          app.projectDiscovery.proposals().length > 0 &&
          !app.projectDiscovery.onboardingRecommended() &&
          !app.projectDiscovery.dismissedBanner()
        }
      >
        <div
          class="mx-4 mb-2 flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3 py-2 fs-12 text-[var(--sy-text-secondary)] shrink-0"
          role="status"
          data-testid="work-discovery-banner"
        >
          <span>
            Found {app.projectDiscovery.proposals().length} new{' '}
            {app.projectDiscovery.proposals().length === 1 ? 'repository' : 'repositories'} in your
            workspace ({discoveryPreviewNames()}).
          </span>
          <div class="flex items-center gap-1.5">
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              onClick={() => app.projectDiscovery.openWizard(2)}
            >
              Review &amp; add
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              onClick={() => app.projectDiscovery.dismissBanner()}
            >
              Dismiss
            </button>
          </div>
        </div>
      </Show>

      <div
        ref={(el) => {
          splitRowEl = el;
        }}
        class="flex flex-1 min-h-0"
      >
        <main class="flex-1 min-w-0 overflow-auto px-4 pb-4" aria-label="Work board">
          <Show
            when={view() === 'board'}
            fallback={
              <table class="sy-work-list w-full fs-12.5" data-testid="work-list">
                <caption class="sy-sr-only">Work by state</caption>
                <thead>
                  <tr>
                    <th scope="col">State</th>
                    <th scope="col">Work</th>
                    <th scope="col">Lane</th>
                    <th scope="col">Agent</th>
                    <th scope="col">Machine</th>
                    <th scope="col">Now</th>
                  </tr>
                </thead>
                <For each={board().columns}>
                  {(c) => (
                    <tbody>
                      <tr>
                        <th colspan={6} scope="rowgroup" class="sy-list-group">
                          {COLUMN_LABELS[c]} · {countOf(c)}
                        </th>
                      </tr>
                      <For each={columnCards(c)}>
                        {(card) => (
                          <tr
                            class={[
                              'cursor-pointer hover:bg-[var(--sy-raised)]',
                              {
                                'bg-[var(--sy-blue-soft)]': isSelected(card),
                                'opacity-55': card.blocked,
                              },
                            ]}
                            data-row={card.sid}
                            data-blocked={card.blocked ? 'true' : undefined}
                            onClick={() => selectCard(card)}
                          >
                            <td>
                              <Show
                                when={card.work}
                                fallback={
                                  <span class="text-[var(--sy-text-secondary)]">
                                    {card.priority}
                                  </span>
                                }
                              >
                                {(w) => <ControlLabel label={w().control} fixed={true} />}
                              </Show>
                            </td>
                            <td>
                              <button
                                type="button"
                                class="sy-focusable text-left text-[var(--sy-text)] rounded-sm"
                                onClick={(ev) => {
                                  ev.stopPropagation();
                                  selectCard(card);
                                }}
                              >
                                <IssueId
                                  class="fs-10.5 text-[var(--sy-text-muted)] mr-1.5"
                                  label={card.label}
                                  note={card.labelNote}
                                />
                                {card.title}
                              </button>
                              <For each={card.blockers}>
                                {(b) => (
                                  <span
                                    class="ml-1.5 inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-1)] px-1.5 py-0.5 fs-10 text-[var(--sy-text-secondary)]"
                                    data-testid="blocker-chip"
                                  >
                                    blocked by <IssueId label={b.label} />
                                  </span>
                                )}
                              </For>
                            </td>
                            <td class="text-[var(--sy-text-secondary)]">
                              {card.priority === 'P0' ||
                              (card.work && app.work.isExpedited(card.id))
                                ? '⚑ '
                                : ''}
                              {card.laneName}
                            </td>
                            <td class="text-[var(--sy-text-secondary)]">{card.agent}</td>
                            <td class="text-[var(--sy-text-secondary)]">
                              {card.machine || card.leaseMachine}
                            </td>
                            <td class="text-[var(--sy-text-muted)] max-w-[320px] truncate">
                              {card.waiting
                                ? 'Waiting for you'
                                : card.stall || card.digest || card.now}
                            </td>
                          </tr>
                        )}
                      </For>
                    </tbody>
                  )}
                </For>
              </table>
            }
          >
            <div
              ref={(el) => {
                boardEl = el;
              }}
              class="sy-board"
              role="table"
              aria-label="Work by lane and state"
              data-testid="work-board"
              style={{ '--board-cols': String(board().columns.length) }}
            >
              <div role="row" class="contents">
                <div role="columnheader" class="sy-board-head">
                  <span class="sy-sr-only">Lane</span>
                </div>
                <For each={board().columns}>
                  {(c) => (
                    <div
                      role="columnheader"
                      class={[
                        'sy-board-head',
                        { 'text-[var(--sy-amber)]': c === 'awaiting_decision' && countOf(c) > 0 },
                      ]}
                      data-column={c}
                    >
                      {COLUMN_LABELS[c]}{' '}
                      <span
                        class="font-mono-ide normal-case tracking-normal"
                        data-testid={`count-${c}`}
                      >
                        {countOf(c)}
                      </span>
                    </div>
                  )}
                </For>
              </div>

              <For each={board().lanes}>
                {(lane) => (
                  <div role="row" class="contents" data-lane={lane.name}>
                    <div
                      role="rowheader"
                      class={[
                        'pt-2.5 fs-12.5 font-medium',
                        {
                          'text-[var(--sy-amber)]': lane.expedite,
                          'text-[var(--sy-text)]': !lane.expedite,
                        },
                      ]}
                    >
                      <div class="truncate">{lane.expedite ? '⚑ Expedite' : lane.name}</div>
                      <Show when={lane.rollup}>
                        {(roll) => (
                          <div
                            class="mt-0.5 fs-10.5 font-normal text-[var(--sy-text-muted)]"
                            data-testid="lane-rollup"
                          >
                            {roll().done}/{roll().total} · {roll().running} running ·{' '}
                            {roll().blocked} blocked
                          </div>
                        )}
                      </Show>
                    </div>

                    <For each={board().columns}>
                      {(c) => (
                        <div
                          role="cell"
                          class="pt-1.5 min-h-[44px] flex flex-col gap-1.5"
                          data-cell={c}
                        >
                          <For each={lane.cells[c]}>
                            {(card) => (
                              <button
                                type="button"
                                class={[
                                  'sy-work-card',
                                  {
                                    'sy-work-card-selected': isSelected(card),
                                    'sy-work-card-blocked': card.blocked,
                                  },
                                ]}
                                aria-current={isSelected(card) ? 'true' : undefined}
                                data-card={card.sid}
                                data-flip-id={card.id}
                                data-blocked={card.blocked ? 'true' : undefined}
                                onClick={() => selectCard(card)}
                              >
                                <span class="flex items-center gap-1.5 w-full">
                                  <Show when={card.work}>
                                    {(w) => (
                                      <ItemSpinner
                                        item={w()}
                                        size={20}
                                        wordless={true}
                                        class="shrink-0"
                                      />
                                    )}
                                  </Show>
                                  <span
                                    class="inline-flex items-center shrink-0 fs-10.5 text-[var(--sy-text-muted)]"
                                    data-testid="card-label"
                                  >
                                    <IssueId label={card.label} note={card.labelNote} />
                                  </span>
                                  <Show when={card.priority}>
                                    {(pri) => (
                                      <span
                                        class={[
                                          'fs-10 font-semibold text-[var(--sy-text-secondary)]',
                                          { 'text-[var(--sy-amber)]': pri() === 'P0' },
                                        ]}
                                      >
                                        {pri()}
                                      </span>
                                    )}
                                  </Show>
                                  <span class="flex-1" />
                                  <Show when={card.work}>
                                    {(w) => <ControlLabel label={w().control} />}
                                  </Show>
                                  <Show when={card.acceptanceTotal > 0}>
                                    <span
                                      class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)]"
                                      data-testid="acceptance-progress"
                                    >
                                      {card.acceptanceDone}/{card.acceptanceTotal}
                                    </span>
                                  </Show>
                                </span>

                                <span class="block mt-1 fs-12.5 text-[var(--sy-text)] line-clamp-2">
                                  {card.title}
                                </span>

                                <Show
                                  when={card.kind === 'issue'}
                                  fallback={
                                    <span
                                      class={[
                                        'block mt-0.5 fs-11 truncate',
                                        {
                                          'text-[var(--sy-amber)]': !!card.work?.stale,
                                          'text-[var(--sy-text-muted)]': !card.work?.stale,
                                        },
                                      ]}
                                    >
                                      {cardSub(card)}
                                    </span>
                                  }
                                >
                                  <Show
                                    when={card.waiting}
                                    fallback={
                                      <Show when={card.stall}>
                                        {(stall) => (
                                          <span
                                            class="block mt-0.5 fs-11 text-[var(--sy-amber)] line-clamp-2"
                                            data-testid="card-stall"
                                            title={card.stallTitle}
                                          >
                                            {stall()}
                                          </span>
                                        )}
                                      </Show>
                                    }
                                  >
                                    <span
                                      class="block mt-0.5 fs-11 text-[var(--sy-amber)]"
                                      data-testid="card-waiting"
                                    >
                                      Waiting for you
                                    </span>
                                  </Show>
                                  <Show when={card.leaseMachine || card.leaseAgent}>
                                    <span
                                      class="block mt-0.5 fs-11 text-[var(--sy-text-muted)] truncate"
                                      data-testid="lease"
                                    >
                                      {leaseLine(card)}
                                    </span>
                                  </Show>
                                  <Show when={card.attempt > 1}>
                                    <span
                                      class="block mt-0.5 fs-11 text-[var(--sy-text-muted)]"
                                      data-testid="attempt-count"
                                    >
                                      attempt {card.attempt}
                                    </span>
                                  </Show>
                                  <Show when={card.digest}>
                                    {(d) => (
                                      <span
                                        class="block mt-0.5 fs-11 text-[var(--sy-text-muted)] truncate"
                                        data-testid="digest-line"
                                      >
                                        {d()}
                                      </span>
                                    )}
                                  </Show>
                                  <Show when={card.blockers.length > 0}>
                                    <span class="mt-1 flex flex-wrap gap-1">
                                      <For each={card.blockers}>
                                        {(b) => (
                                          <span
                                            class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-1)] px-1.5 py-0.5 fs-10 text-[var(--sy-text-secondary)]"
                                            data-testid="blocker-chip"
                                          >
                                            blocked by <IssueId label={b.label} />
                                          </span>
                                        )}
                                      </For>
                                    </span>
                                  </Show>
                                </Show>
                              </button>
                            )}
                          </For>
                        </div>
                      )}
                    </For>
                  </div>
                )}
              </For>
            </div>
            <Show when={empty()}>
              <p
                class="mt-6 text-center fs-12.5 text-[var(--sy-text-muted)]"
                data-testid="plan-empty"
              >
                Nothing on the board. Create an issue, or queue a task from Work.
              </p>
            </Show>
          </Show>
        </main>

        <Show when={app.ui.panelOpen('plan', 'right')}>
          <aside
            class="relative hidden lg:flex flex-col shrink-0 bg-[var(--sy-bg-chrome)] border-l border-[var(--sy-hairline)]"
            style={{ width: `${reviewWidth()}px` }}
            aria-label="Review"
          >
            <PaneSash
              side="right"
              label="Review"
              width={reviewWidth()}
              minWidth={reviewSpec.minWidth}
              maxWidth={reviewMaxWidth()}
              onResize={(w) => app.ui.setPanelWidth('plan', 'right', w, false)}
              onResizeEnd={() => app.ui.persistPanelWidths()}
              onReset={() => app.ui.resetPanelWidth('plan', 'right')}
            />
            <Show
              when={selectedIssue()}
              fallback={<ReviewPanel class="flex-1" item={selectedWork()} />}
            >
              {(tk) => <IssuePanel class="flex-1" issue={tk()} />}
            </Show>
          </aside>
        </Show>
      </div>

      <Show
        when={selectedIssue()}
        fallback={
          <Show when={selectedWork()}>
            {(it) => (
              <div
                class="lg:hidden fixed inset-0 z-40 flex justify-end"
                role="dialog"
                aria-modal="true"
                aria-label="Review"
              >
                <div class="sy-backdrop absolute inset-0" onClick={clear} />
                <div class="sy-drawer-bottom relative z-10 w-full max-w-[440px] h-full bg-[var(--sy-bg-chrome)] flex flex-col">
                  <ReviewPanel class="flex-1" item={it()} />
                </div>
              </div>
            )}
          </Show>
        }
      >
        {(tk) => (
          <div
            class="lg:hidden fixed inset-0 z-40 flex justify-end"
            role="dialog"
            aria-modal="true"
            aria-label="Issue"
          >
            <div class="sy-backdrop absolute inset-0" onClick={clear} />
            <div class="sy-drawer-bottom relative z-10 w-full max-w-[440px] h-full bg-[var(--sy-bg-chrome)] flex flex-col">
              <IssuePanel class="flex-1" issue={tk()} />
            </div>
          </div>
        )}
      </Show>

      <Show when={creating()}>
        <NewIssueDialog onClose={() => setCreating(false)} />
      </Show>
    </div>
  );
}

export default PlanView;
