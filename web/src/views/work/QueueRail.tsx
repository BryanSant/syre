import {
  For,
  Loading,
  Show,
  createEffect,
  createMemo,
  createSignal,
  createUniqueId,
  lazy,
  onSettled,
} from 'solid-js';
import { useApp } from '../../core/app-context';
import type { SubagentState } from '../../core/models/activity.models';
import type { LabeledIssue } from '../../core/models/issue-label';
import type { QueueItem } from '../../core/models/syre.models';
import { loadLevelOf } from '../../core/state/activity-logic';
import { type WorkItem, countWorkerSlots, startOfToday } from '../../core/state/work-logic';
import { ActivitySpinner, LoadAvatar } from '../../shared/ActivitySpinner';
import { AGENT_MARKS } from '../../shared/agent-marks';
import type { ContextMenuEntry } from '../../shared/context-menu/context-menu.models';
import { DisclosureButton } from '../../shared/disclosure/Disclosure';
import { Icon } from '../../shared/Icon';
import { IssueId } from '../../shared/IssueId';
import { Collapse } from '../../shared/motion/Collapse';
import { createFlip } from '../../shared/motion/motion';
import { PresenceList } from '../../shared/motion/PresenceList';
import {
  SPINNER_LABEL_COLORS,
  SPINNER_WORDS,
  type SpinnerDetail,
  osMarkIcon,
} from '../../shared/spinner-logic';
import { Tooltip } from '../../shared/Tooltip';
import {
  type MachineOsTooltip,
  type QueueView,
  SCOREBOARD_CATEGORIES,
  type ScoreboardCategory,
  type ScoreboardItem,
  type StoryGroup,
  type StoryLine,
  type StoryMachine,
  type StoryProject,
  buildMachineStory,
  buildStory,
  childSections,
  lineSubtitle,
  formatMachineOsTooltip,
  formatPredictedPlacement,
  formatWaitBadge,
  nextStoryTransitionAt,
  queuedLabel,
  shownLineKeys,
} from './queue-logic';
import './QueueRail.css';

const ScoreboardDialog = lazy(() => import('./ScoreboardDialog'));

const VIEW_KEY = 'syre.queue.view';
const EXPANDED_ROWS_KEY = 'syre.queue.expandedRows';
const MAX_PERSISTED_EXPANDED_ROWS = 200;
const VIEWS: ReadonlyArray<{ id: QueueView; label: string }> = [
  { id: 'project', label: 'Project' },
  { id: 'machine', label: 'Machine' },
];
const STEER_AGENT_OPTIONS = ['claude', 'codex', 'agy', 'grok', 'copilot', 'muse', 'opencode', 'kiro', 'pi'] as const;

function loadView(): QueueView {
  try {
    return localStorage.getItem(VIEW_KEY) === 'machine' ? 'machine' : 'project';
  } catch {
    return 'project';
  }
}

function loadExpandedChildren(): Record<string, boolean> {
  try {
    const raw = JSON.parse(localStorage.getItem(EXPANDED_ROWS_KEY) || '[]') as unknown;
    if (!Array.isArray(raw)) return {};
    const out: Record<string, boolean> = {};
    for (const k of raw) {
      if (typeof k === 'string' && k) out[k] = true;
    }
    return out;
  } catch {
    return {};
  }
}

function saveExpandedChildren(map: Record<string, boolean>): void {
  try {
    const keys = Object.keys(map)
      .filter((k) => map[k])
      .slice(-MAX_PERSISTED_EXPANDED_ROWS);
    if (keys.length === 0) localStorage.removeItem(EXPANDED_ROWS_KEY);
    else localStorage.setItem(EXPANDED_ROWS_KEY, JSON.stringify(keys));
  } catch {
    // storage unavailable: the choice holds for this visit
  }
}

function machineOf(g: StoryGroup): StoryMachine | null {
  return 'status' in g ? g : null;
}

function statusText(m: StoryMachine): string {
  if (m.status === 'offline') return 'offline';
  if (m.status === 'unreported') return 'not reporting';
  if (m.status === 'none') return '';
  const h = m.machine?.load;
  return h == null ? 'online' : `online · ${loadLevelOf(h)} ${Math.round(h * 100)}%`;
}

function agentIconOf(l: StoryLine): string {
  return AGENT_MARKS[l.agent] ? l.agent : 'shell';
}

function labeledIssue(item: QueueItem): LabeledIssue {
  return {
    sid: item.sid,
    slug: item.slug,
    external_id: item.external_id,
    display_id: item.display_id,
  };
}

interface ChildLineProps {
  line: StoryLine;
  activeId: string;
  isChildrenCollapsed: (l: StoryLine) => boolean;
  toggleChildren: (key: string, ev: MouseEvent) => void;
  spinnerDetailFor: (l: StoryLine) => SpinnerDetail | null;
  isChildActive: (c: StoryLine) => boolean;
  onOpenLine: (l: StoryLine) => void;
  onOpenDecision: (l: StoryLine) => void;
  onLineContextMenu: (l: StoryLine, ev: MouseEvent) => void;
}

function QueueChildrenTree(props: {
  lines: readonly StoryLine[];
  activeId: string;
  isChildrenCollapsed: (l: StoryLine) => boolean;
  toggleChildren: (key: string, ev: MouseEvent) => void;
  spinnerDetailFor: (l: StoryLine) => SpinnerDetail | null;
  isChildActive: (c: StoryLine) => boolean;
  onOpenLine: (l: StoryLine) => void;
  onOpenDecision: (l: StoryLine) => void;
  onLineContextMenu: (l: StoryLine, ev: MouseEvent) => void;
}) {
  const sections = createMemo(() => childSections(props.lines));
  const hdrId = `sy-queue-sec-${createUniqueId()}`;

  return (
    <div class="sy-queue-children" data-testid="child-lines">
      <For each={sections()} keyed={(s) => s.id}>
        {(sec) => (
          <div class="sy-queue-child-section" data-section={sec().id}>
            <div class="sy-queue-child-section-hdr" id={`${hdrId}-${sec().id}`}>
              {sec().label}
            </div>
            <ul
              class="m-0 p-0 list-none"
              aria-labelledby={`${hdrId}-${sec().id}`}
            >
              <PresenceList each={sec().lines} keyOf={(c) => c.key} flipId={(c) => c.key} gap={0.25}>
                {(c) => (
                  <QueueChildLine
                    line={c()}
                    activeId={props.activeId}
                    isChildrenCollapsed={props.isChildrenCollapsed}
                    toggleChildren={props.toggleChildren}
                    spinnerDetailFor={props.spinnerDetailFor}
                    isChildActive={props.isChildActive}
                    onOpenLine={props.onOpenLine}
                    onOpenDecision={props.onOpenDecision}
                    onLineContextMenu={props.onLineContextMenu}
                  />
                )}
              </PresenceList>
            </ul>
          </div>
        )}
      </For>
    </div>
  );
}

function QueueChildLine(props: ChildLineProps) {
  const children = () => props.line.children ?? [];
  const collapsed = () => props.isChildrenCollapsed(props.line);
  const childCount = () => props.line.childSummary || String(children().length);
  const subtitle = () => lineSubtitle(props.line, collapsed());
  /** A named server's command line, which its tooltip shows under the name. */
  const serverCommand = () =>
    props.line.nodeKind === 'server' && props.line.nowTitle && props.line.nowTitle !== props.line.title
      ? props.line.nowTitle
      : undefined;

  return (
    <>
      <div
        class={[
          'sy-queue-line sy-queue-child-line',
          { 'sy-queue-active': props.isChildActive(props.line) },
        ]}
        data-work-item={props.line.sid}
        data-state={props.line.state}
        data-node={props.line.nodeId ?? undefined}
        data-node-kind={props.line.nodeKind ?? undefined}
        data-testid="child-line"
        onContextMenu={(ev) => props.onLineContextMenu(props.line, ev)}
      >
        <Show
          when={children().length > 0}
          fallback={<span class="sy-queue-chevron-spacer" aria-hidden="true" />}
        >
          <DisclosureButton
            class="sy-queue-chevron"
            expanded={!collapsed()}
            aria-label={childCount()}
            data-testid="children-toggle"
            onClick={(ev) => props.toggleChildren(props.line.key, ev)}
          />
        </Show>
        <button
          type="button"
          class="sy-focusable sy-queue-open sy-queue-child-open"
          aria-current={props.isChildActive(props.line) ? 'true' : undefined}
          disabled={!props.line.item}
          onClick={() => props.onOpenLine(props.line)}
        >
          <Show
            when={props.line.nodeKind !== 'shell' && props.line.nodeKind !== 'server'}
            fallback={
              <Show
                when={props.line.nodeKind === 'shell'}
                fallback={
                  <span
                    class="sy-queue-node-icon sy-queue-node-server"
                    aria-hidden="true"
                    data-testid="server-node-icon"
                  >
                    <Icon name="bolt" size={13} />
                  </span>
                }
              >
                <span
                  class={[
                    'sy-queue-node-icon sy-queue-node-shell',
                    { 'sy-queue-node-busy': props.line.state === 'working' },
                  ]}
                  aria-hidden="true"
                  data-testid="shell-node-icon"
                >
                  <Icon name="shell" size={13} />
                </span>
              </Show>
            }
          >
            <ActivitySpinner
              state={props.line.state}
              machines={props.line.machines}
              agent={agentIconOf(props.line)}
              agentMark={true}
              coarse={props.line.coarse}
              tps={props.line.tps}
              size={22}
              detail={props.spinnerDetailFor(props.line)}
              fading={props.line.doneFading}
            />
          </Show>
          <span class="flex-1 min-w-0 flex flex-col">
            <Tooltip
              title={serverCommand() ? props.line.title : undefined}
              text={serverCommand() ?? props.line.title}
              triggerClass="block min-w-0"
            >
              <span
                class={[
                  'block truncate fs-12 text-[var(--sy-text-secondary)]',
                  { italic: props.line.untitled, 'font-mono-ide': !!props.line.titleMono },
                ]}
              >
                {props.line.title}
              </span>
            </Tooltip>
            <Show when={subtitle()}>
              <Tooltip
                title={props.line.nowTooltipTitle}
                text={props.line.nowTitle}
                wrap={!!props.line.nowWrap}
                triggerClass="block min-w-0"
              >
                <span
                  class={[
                    'sy-queue-now block truncate fs-11',
                    {
                      'sy-queue-now-fading': !!props.line.doneFading,
                      'font-mono-ide': !!props.line.nowMono,
                    },
                  ]}
                  style={{ color: SPINNER_LABEL_COLORS[props.line.state] }}
                  data-testid="child-now"
                >
                  <span class="sy-sr-only">{SPINNER_WORDS[props.line.state]}: </span>
                  {subtitle()}
                </span>
              </Tooltip>
            </Show>
          </span>
          <Show when={props.line.elapsed}>
            {(el) => (
              <span class="sy-queue-elapsed font-mono-ide" data-testid="line-elapsed">
                {el()}
              </span>
            )}
          </Show>
        </button>
        <Show when={props.line.state === 'asking'}>
          <button
            type="button"
            class="sy-focusable sy-queue-ask"
            data-testid="line-decisions"
            aria-label={`Decisions: ${props.line.title}`}
            onClick={() => props.onOpenDecision(props.line)}
          >
            → Decisions
          </button>
        </Show>
      </div>
      {/* The children it shuts with stay showing while it shuts: the last child to go, or
          all of them when the row is collapsed, shrink out with the region, once. */}
      <Collapse when={!collapsed() && children().length > 0 && children()}>
        {(shown) => (
          <QueueChildrenTree
            lines={shown()}
            activeId={props.activeId}
            isChildrenCollapsed={props.isChildrenCollapsed}
            toggleChildren={props.toggleChildren}
            spinnerDetailFor={props.spinnerDetailFor}
            isChildActive={props.isChildActive}
            onOpenLine={props.onOpenLine}
            onOpenDecision={props.onOpenDecision}
            onLineContextMenu={props.onLineContextMenu}
          />
        )}
      </Collapse>
    </>
  );
}

interface TopLineProps {
  line: StoryLine;
  view: QueueView;
  activeId: string;
  focusedSub: (sessionId: string) => string | null;
  osIcon: (l: StoryLine) => string;
  osTip: (l: StoryLine) => MachineOsTooltip;
  isChildrenCollapsed: (l: StoryLine) => boolean;
  toggleChildren: (key: string, ev: MouseEvent) => void;
  spinnerDetailFor: (l: StoryLine) => SpinnerDetail | null;
  isChildActive: (c: StoryLine) => boolean;
  onOpenLine: (l: StoryLine) => void;
  onOpenDecision: (l: StoryLine) => void;
  /** Opens the session the line's conversation went on in (StoryLine.continuedIn). */
  onOpenContinued: (l: StoryLine) => void;
  onLineContextMenu: (l: StoryLine, ev: MouseEvent) => void;
}

function QueueLine(props: TopLineProps) {
  const isActive = () => props.activeId === props.line.id && !props.focusedSub(props.line.id);
  // The machine's load ticks every few seconds; the tooltip changes only when its words do.
  const tip = createMemo(() => props.osTip(props.line), {
    equals: (a, b) => a.title === b.title && a.body === b.body,
  });
  const icon = createMemo(() => props.osIcon(props.line));
  const children = () => props.line.children ?? [];
  const collapsed = () => props.isChildrenCollapsed(props.line);
  const childCount = () => props.line.childSummary || String(children().length);
  const subtitle = () => lineSubtitle(props.line, collapsed());

  return (
    <>
      <div
        class={['sy-queue-line', { 'sy-queue-active': isActive() }]}
        data-work-item={props.line.sid}
        data-state={props.line.state}
        onContextMenu={(ev) => props.onLineContextMenu(props.line, ev)}
      >
        <Show
          when={children().length > 0}
          fallback={<span class="sy-queue-chevron-spacer" aria-hidden="true" />}
        >
          <Tooltip text={`${collapsed() ? 'Show ' : 'Hide '}${childCount()}`}>
            <DisclosureButton
              class="sy-queue-chevron"
              expanded={!collapsed()}
              aria-label={childCount()}
              data-testid="children-toggle"
              onClick={(ev) => props.toggleChildren(props.line.key, ev)}
            />
          </Tooltip>
        </Show>
        <button
          type="button"
          class="sy-focusable sy-queue-open"
          aria-current={isActive() ? 'true' : undefined}
          disabled={!props.line.item}
          onClick={() => props.onOpenLine(props.line)}
        >
          <Tooltip title={tip().title} text={tip().body}>
            <span class="sy-queue-os" data-testid="live-os">
              <Show
                when={icon()}
                fallback={<Icon name="monitor" size={14} class="opacity-45" />}
              >
                {(ic) => <Icon name={ic()} size={15} />}
              </Show>
              <span class="sy-sr-only">{tip().title}:</span>
            </span>
          </Tooltip>
          <ActivitySpinner
            state={props.line.state}
            machines={props.line.machines}
            agent={agentIconOf(props.line)}
            agentMark={true}
            coarse={props.line.coarse}
            tps={props.line.tps}
            detail={props.spinnerDetailFor(props.line)}
            fading={props.line.doneFading}
          />
          <span class="flex-1 min-w-0 flex flex-col">
            <Tooltip text={props.line.title} triggerClass="block min-w-0">
              <span class={['block truncate fs-12.5 text-[var(--sy-text)]', { italic: props.line.untitled }]}>
                {props.line.title}
              </span>
            </Tooltip>
            <Show when={props.view === 'machine' && props.line.project}>
              <span class="block truncate fs-11 text-[var(--sy-text-muted)]" data-testid="live-project">
                {props.line.project}
              </span>
            </Show>
            <Tooltip
              title={props.line.nowTooltipTitle}
              text={props.line.nowTitle}
              wrap={!!props.line.nowWrap}
              triggerClass="block min-w-0"
            >
              <span
                class={['sy-queue-now block truncate fs-11.5', { 'sy-queue-now-fading': !!props.line.doneFading }]}
                data-done-fading={props.line.doneFading ? 'true' : undefined}
                style={{ color: SPINNER_LABEL_COLORS[props.line.state] }}
                data-testid="live-now"
              >
                <span class="sy-sr-only">{SPINNER_WORDS[props.line.state]}: </span>
                {subtitle()}
                <Show when={props.line.nowByOrchestrator}>
                  <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                    {' '}
                    ✦
                  </span>
                </Show>
              </span>
            </Tooltip>
          </span>
          <Show when={props.line.elapsed}>
            {(el) => (
              <span class="sy-queue-elapsed font-mono-ide" data-testid="line-elapsed">
                {el()}
              </span>
            )}
          </Show>
        </button>
        <Show when={props.line.state === 'asking'}>
          <button
            type="button"
            class="sy-focusable sy-queue-ask"
            data-testid="line-decisions"
            aria-label={`Decisions: ${props.line.title}`}
            onClick={() => props.onOpenDecision(props.line)}
          >
            → Decisions
          </button>
        </Show>
        <Show when={props.line.continuedIn && (props.line.state === 'idle' || props.line.state === 'done')}>
          <button
            type="button"
            class="sy-focusable sy-queue-ask"
            data-testid="line-continued"
            aria-label={`Open the session it continued in: ${props.line.continuedIn?.title ?? ''}`}
            onClick={() => props.onOpenContinued(props.line)}
          >
            → Continued
          </button>
        </Show>
      </div>
      {/* The children it shuts with stay showing while it shuts: the last child to go, or
          all of them when the row is collapsed, shrink out with the region, once. */}
      <Collapse when={!collapsed() && children().length > 0 && children()}>
        {(shown) => (
          <QueueChildrenTree
            lines={shown()}
            activeId={props.activeId}
            isChildrenCollapsed={props.isChildrenCollapsed}
            toggleChildren={props.toggleChildren}
            spinnerDetailFor={props.spinnerDetailFor}
            isChildActive={props.isChildActive}
            onOpenLine={props.onOpenLine}
            onOpenDecision={props.onOpenDecision}
            onLineContextMenu={props.onLineContextMenu}
          />
        )}
      </Collapse>
    </>
  );
}

export interface QueueRailProps {
  activeId?: string;
  onOpen: (item: WorkItem) => void;
  class?: string;
}

/**
 * Work's left pane, "Queue": the project story. Per project its name, the
 * orchestrator's headline (✦ marks orchestrator-written text), 24h status badges,
 * the in-flight lines (spinner, title, the 'now' line coloured by state, the agent),
 * the queue collapsed, and done lines fading out.
 */
export function QueueRail(props: QueueRailProps) {
  const app = useApp();

  const [upNext, setUpNext] = createSignal<QueueItem[]>([]);
  const [upNextOpen, setUpNextOpen] = createSignal(true);
  const [queueBusy, setQueueBusy] = createSignal(false);
  const [steeringIssueId, setSteeringIssueId] = createSignal<string | null>(null);
  const [steerAgent, setSteerAgent] = createSignal('');
  const [steerModel, setSteerModel] = createSignal('');
  const [steerEffort, setSteerEffort] = createSignal('');
  const [steerOS, setSteerOS] = createSignal('');
  const [steerMachine, setSteerMachine] = createSignal('');
  const [steerNote, setSteerNote] = createSignal('');

  const [now, setNow] = createSignal(Date.now());
  const [expanded, setExpanded] = createSignal<Record<string, boolean>>({});
  const [expandedChildren, setExpandedChildren] = createSignal<Record<string, boolean>>(
    loadExpandedChildren(),
  );
  const [scoreboardGroupKey, setScoreboardGroupKey] = createSignal<string | null>(null);
  const [scoreboardCategory, setScoreboardCategory] = createSignal<ScoreboardCategory>('done');
  const [view, setViewState] = createSignal<QueueView>(loadView());

  const story = createMemo<StoryProject[]>(() => {
    const t = now();
    return buildStory({
      groups: app.work.projectGroups(),
      items: app.work.byId(),
      allItems: app.work.items(),
      workers: app.fleet.workersById(),
      load: app.fleet.loadByWorker(),
      now: t,
      today: startOfToday(t),
      terminalActivity: (id) => app.work.taskActivity(id),
      stallOf: (key) => app.work.stallOf(key),
    });
  });

  const groups = createMemo<StoryGroup[]>(() =>
    view() === 'machine'
      ? buildMachineStory(story(), {
          workers: app.fleet.workersById(),
          load: app.fleet.loadByWorker(),
        })
      : story(),
  );

  const activeScoreboardGroup = createMemo<StoryGroup | null>(() => {
    const key = scoreboardGroupKey();
    if (!key) return null;
    return groups().find((g) => g.key === key) ?? null;
  });

  const slotsByWorker = createMemo(() =>
    countWorkerSlots(app.fleet.tasks(), app.work.items()),
  );

  /** Bumped by every queue read or write, so only the newest response lands. */
  let upNextSeq = 0;
  const refreshUpNext = async () => {
    const seq = ++upNextSeq;
    try {
      const res = await app.api.getQueue();
      if (seq === upNextSeq) setUpNext(res.items ?? []);
    } catch {
      // Keep last known queue on transient network errors.
    }
  };

  /** What of the fleet the queue's placement reads; a heartbeat alone changes none of it. */
  const queueFleetKey = createMemo(() =>
    app.fleet
      .workers()
      .map((w) => `${w.id}:${w.status}:${w.drained ? 1 : 0}:${w.active_tasks ?? 0}:${w.policy_refusing ? 1 : 0}`)
      .join(','),
  );

  onSettled(() => {
    const t = setInterval(() => setNow(Date.now()), 20_000);
    return () => clearInterval(t);
  });

  // Schedule an exact wakeup for the earliest upcoming 1-minute done-hold or fade-out boundary.
  createEffect(
    () => nextStoryTransitionAt(story()),
    (nextAt) => {
      if (nextAt == null) return;
      const delay = Math.max(16, nextAt - Date.now());
      const timer = setTimeout(() => setNow(Date.now()), delay);
      return () => clearTimeout(timer);
    },
  );

  // Refresh the "Up next" conveyor-belt queue whenever issues, holds, or workers change.
  createEffect(
    () => [app.issues.issues(), app.control.holds(), queueFleetKey()] as const,
    () => {
      void refreshUpNext();
    },
  );

  const setView = (v: QueueView) => {
    setViewState(v);
    try {
      localStorage.setItem(VIEW_KEY, v);
    } catch {
      // storage unavailable: the choice holds for this visit
    }
  };

  const isExpanded = (key: string) => !!expanded()[key];

  const toggleExpanded = (key: string) =>
    setExpanded((m) => ({ ...m, [key]: !m[key] }));

  /**
   * Every row with children starts collapsed by default; clicking its chevron toggles
   * expansion and persists the state so new sub-items stay visible even after all prior
   * sub-items disappear.
   */
  const isChildrenCollapsed = (l: StoryLine) => !expandedChildren()[l.key];
  const toggleChildren = (key: string, ev: MouseEvent) => {
    ev.stopPropagation();
    setExpandedChildren((m) => {
      const next = { ...m };
      if (next[key]) delete next[key];
      else next[key] = true;
      saveExpandedChildren(next);
      return next;
    });
  };

  // Lines glide when they change place (a task starting moves it from queued to running,
  // a project with news moves up); PresenceList handles smooth height+fade enter and exit.
  let queueEl: HTMLElement | undefined;
  createFlip({
    host: () => queueEl,
    keys: () => [
      ...groups().flatMap((g) => [
        `group:${g.key}`,
        ...shownLineKeys(g.inFlight, isChildrenCollapsed),
        ...(isExpanded(g.key) ? shownLineKeys(g.queued, isChildrenCollapsed) : []),
        ...shownLineKeys(g.done, isChildrenCollapsed),
      ]),
      ...(upNextOpen() ? upNext().map((it) => `upnext:${it.issue_id}`) : []),
    ],
    reset: () => view(),
    enter: false,
    leave: false,
  });

  const spinnerDetailFor = (l: StoryLine): SpinnerDetail | null => {
    const base = l.detail;
    if (!l.children?.length || !isChildrenCollapsed(l)) return base;
    const childDots: SubagentState[] = [];
    for (const c of l.children) {
      if (c.nodeId) continue;
      if (
        c.state === 'thinking' ||
        c.state === 'working' ||
        c.state === 'speaking' ||
        c.state === 'asking'
      ) {
        childDots.push(c.state);
      }
    }
    if (!childDots.length) return base;
    return {
      shells: base?.shells ?? 0,
      shellsBusy: base?.shellsBusy ?? 0,
      subs: [...(base?.subs ?? []), ...childDots],
    };
  };

  const focusedSub = (sessionId: string): string | null =>
    app.ui.focusedSubagent()[sessionId] ?? null;

  const isChildActive = (c: StoryLine): boolean => {
    if ((props.activeId ?? '') !== c.id) return false;
    if (c.nodeId) return focusedSub(c.id) === c.nodeId;
    return !focusedSub(c.id);
  };

  const openLine = (l: StoryLine) => {
    if (l.item) {
      app.ui.focusSubagent(
        l.id,
        l.nodeKind === 'subagent' || l.nodeKind === 'agent' ? (l.nodeId ?? null) : null,
      );
      props.onOpen(l.item);
    }
  };

  const openContinued = (l: StoryLine) => {
    const next = l.continuedIn;
    if (next) {
      app.ui.focusSubagent(next.id, null);
      props.onOpen(next);
    }
  };

  const openDecision = (l: StoryLine) => {
    const e = app.decisions.entryFor(l.id);
    if (e) app.decisions.open(e.key);
    else openLine(l);
  };

  const onLineContextMenu = (l: StoryLine, ev: MouseEvent) => {
    if (ev.defaultPrevented) return;
    if (app.host.isDesktopApp && app.host.info?.platform === 'macos' && ev.altKey) {
      app.contextMenu.close();
      return;
    }
    const items: ContextMenuEntry[] = [
      {
        id: 'pl-open',
        label: 'Open Session',
        disabled: !l.item,
        action: () => openLine(l),
      },
    ];
    if (l.state === 'asking') {
      items.push({
        id: 'pl-decisions',
        label: 'Respond (Decisions)',
        icon: 'bell',
        action: () => openDecision(l),
      });
    }
    items.push(
      { type: 'separator' },
      {
        id: 'pl-copy-title',
        label: 'Copy Title',
        icon: 'copy',
        action: () => app.contextMenu.copyText(l.title),
      },
    );
    if (l.sid) {
      const sid = l.sid;
      items.push({
        id: 'pl-copy-sid',
        label: 'Copy Session ID',
        icon: 'link',
        action: () => app.contextMenu.copyText(sid),
      });
    }
    ev.preventDefault();
    app.contextMenu.open(ev.clientX, ev.clientY, items, 'Session');
  };

  const osIcon = (l: StoryLine) => osMarkIcon(l.machines[0]?.os);

  const osTip = (l: StoryLine): MachineOsTooltip => {
    const w = l.workerId ? app.fleet.workersById()[l.workerId] : undefined;
    const h = w && w.status === 'online' ? app.fleet.loadByWorker()[w.id] : undefined;
    const active = w ? (slotsByWorker().get(w.id) ?? w.active_tasks ?? 0) : 0;
    return formatMachineOsTooltip(w, h, l.agent, active);
  };

  const formatBadgeCount = (n: number) => n.toLocaleString('en-US');

  const openScoreboard = (g: StoryGroup, category: ScoreboardCategory) => {
    setScoreboardGroupKey(g.key);
    setScoreboardCategory(category);
  };

  const closeScoreboard = () => {
    setScoreboardGroupKey(null);
  };

  const onScoreboardSelect = (it: ScoreboardItem) => {
    closeScoreboard();
    if (it.category === 'needsYou') {
      const e = app.decisions.entryFor(it.id);
      if (e) {
        app.decisions.open(e.key);
        return;
      }
    }
    if (it.item) props.onOpen(it.item);
  };

  /** Runs a queue change with the rail busy; a failure is shown, never left unhandled. */
  const queueAction = async (failure: string, fn: () => Promise<void>): Promise<void> => {
    setQueueBusy(true);
    try {
      await fn();
    } catch (err) {
      app.toast.error(failure, err instanceof Error ? err.message : String(err));
    } finally {
      setQueueBusy(false);
    }
  };

  const bumpToTop = (item: QueueItem) =>
    queueAction('Could not move it to the top', async () => {
      const seq = ++upNextSeq;
      const res = await app.api.reorderQueue({ bump_issue_id: item.issue_id });
      if (seq === upNextSeq) setUpNext(res.items ?? []);
    });

  const holdIssue = (item: QueueItem) =>
    queueAction('Could not hold it', async () => {
      await app.api.createHold({ issue_id: item.issue_id });
      await refreshUpNext();
    });

  const resumeIssue = (item: QueueItem) => {
    const holdId = item.hold_id;
    if (!holdId) return Promise.resolve();
    return queueAction('Could not resume it', async () => {
      await app.api.releaseHold(holdId);
      await refreshUpNext();
    });
  };

  const closeSteerForm = () => {
    setSteeringIssueId(null);
  };

  const toggleSteerForm = (item: QueueItem) => {
    if (steeringIssueId() === item.issue_id) {
      closeSteerForm();
      return;
    }
    setSteeringIssueId(item.issue_id);
    setSteerAgent(item.hints?.agent ?? '');
    setSteerModel(item.hints?.model ?? '');
    setSteerEffort(item.hints?.effort ?? '');
    setSteerOS(item.hints?.os ?? '');
    setSteerMachine(item.hints?.machine ?? '');
    setSteerNote(item.steering_note ?? '');
  };

  const saveSteer = (item: QueueItem, ev: Event) => {
    ev.preventDefault();
    const steer = {
      agent: steerAgent().trim(),
      model: steerModel().trim(),
      effort: steerEffort().trim(),
      os: steerOS().trim(),
      machine: steerMachine().trim(),
      steering_note: steerNote().trim(),
    };
    return queueAction('Could not save the steering', async () => {
      await app.api.steerIssue(item.issue_id, steer);
      closeSteerForm();
      await refreshUpNext();
    });
  };

  return (
    <div class={['flex flex-col min-h-0', props.class]}>
      <div class="flex items-center justify-between gap-2 px-4 pt-3 pb-2 shrink-0">
        <h2
          class="m-0 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]"
          id="sy-queue-heading"
        >
          Work Queue
        </h2>
        <Show when={!app.ui.firstRun()}>
          <div class="sy-queue-seg" role="group" aria-label="Group queue by" data-testid="queue-view">
            <For each={VIEWS}>
              {(v) => (
                <button
                  type="button"
                  class="sy-focusable sy-queue-seg-btn"
                  aria-pressed={view() === v.id ? 'true' : 'false'}
                  data-view={v.id}
                  onClick={() => setView(v.id)}
                >
                  {v.label}
                </button>
              )}
            </For>
          </div>
        </Show>
      </div>

      <Show
        when={!app.ui.firstRun()}
        fallback={
          <p class="px-4 fs-13 leading-relaxed text-[var(--sy-text-secondary)]" data-testid="queue-empty">
            Every agent session on your machines shows up here, whether the orchestrator started it
            or you did, grouped by project or machine.
          </p>
        }
      >
        <Show
          when={story().length > 0 || upNext().length > 0}
          fallback={
            <>
              <p class="px-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="queue-empty">
                Nothing is running. Ask the orchestrator for something, or start a session.
              </p>
              <div class="px-3 pt-2 flex flex-wrap gap-1.5">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  onClick={() => app.ui.newSession('chat')}
                >
                  <Icon name="plus" size={12} />
                  Agent chat
                </button>
              </div>
            </>
          }
        >
          <nav
            ref={(el) => {
              queueEl = el;
            }}
            class="sy-queue-scroll flex-1 min-h-0 overflow-y-auto px-2 pb-3"
            aria-labelledby="sy-queue-heading"
            data-testid="queue"
          >
            <Show when={groups().length > 0}>
              <div class="sy-queue-band-hdr" data-testid="queue-running-section">
                <span class="sy-queue-band-title">Running</span>
              </div>
            </Show>

            <For each={groups()} keyed={(g) => g.key}>
              {(p) => {
                const m = () => machineOf(p());
                return (
                  <section
                    class="sy-queue-project"
                    data-flip-id={`group:${p().key}`}
                    aria-labelledby={`sy-queue-${p().key}`}
                    data-project={view() === 'project' ? p().name : undefined}
                    data-machine={view() === 'machine' ? p().name : undefined}
                  >
                    <div class="px-2 flex flex-col gap-[3px]">
                      <div class="flex items-center gap-2">
                        <Show when={m()?.machine}>
                          {(mach) => <LoadAvatar machine={mach()} size={16} shape="round" />}
                        </Show>
                        <h3
                          class="m-0 fs-13.5 font-semibold text-[var(--sy-text)] truncate"
                          id={`sy-queue-${p().key}`}
                        >
                          {p().name}
                        </h3>
                        <Show when={m() ? statusText(m()!) : ''}>
                          {(st) => (
                            <span
                              class="fs-11 text-[var(--sy-text-muted)] shrink-0"
                              data-testid="machine-status"
                            >
                              {st()}
                            </span>
                          )}
                        </Show>
                        <Show when={p().total}>
                          <span class="ml-auto font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0">
                            {p().total} {p().total === 1 ? 'task' : 'tasks'}
                          </span>
                        </Show>
                      </div>

                      <Show when={p().headline}>
                        <p
                          class="m-0 fs-12.5 leading-snug text-[var(--sy-text-secondary)]"
                          data-testid="project-headline"
                        >
                          {p().headline}
                          <Show when={p().headlineByOrchestrator}>
                            {' '}
                            <Tooltip text="Headline written by the orchestrator">
                              <span class="fs-11 text-[var(--sy-text-muted)]" aria-hidden="true">
                                ✦
                              </span>
                            </Tooltip>
                            <span class="sy-sr-only">(written by the orchestrator)</span>
                          </Show>
                        </p>
                      </Show>

                      <div
                        class="sy-queue-cats"
                        role="group"
                        aria-label={`${p().name} status counts (last 24 hours)`}
                        data-testid="project-scoreboard-strip"
                      >
                        <For each={SCOREBOARD_CATEGORIES}>
                          {(cat) => {
                            const count = () => p().counts[cat.id];
                            return (
                              <button
                                type="button"
                                class={[
                                  'sy-focusable sy-queue-cat',
                                  `sy-queue-cat-${cat.id}`,
                                  count() > 0 ? 'sy-queue-cat-nonzero' : 'sy-queue-cat-zero',
                                ]}
                                data-category={cat.id}
                                aria-label={`${cat.label}: ${count()} in the last 24 hours`}
                                onClick={() => openScoreboard(p(), cat.id)}
                              >
                                <span class="sy-queue-cat-label">{cat.label}</span>
                                <Show when={count() > 0}>
                                  <span
                                    class="sy-queue-cat-badge font-mono-ide"
                                    data-testid={`cat-count-${cat.id}`}
                                    aria-hidden="true"
                                  >
                                    {formatBadgeCount(count())}
                                  </span>
                                </Show>
                              </button>
                            );
                          }}
                        </For>
                      </div>
                    </div>

                    <ul class="m-0 mt-1 p-0 list-none">
                      <PresenceList
                        each={p().inFlight}
                        gap={0.25}
                        keyOf={(l) => l.key}
                        flipId={(l) => l.key}
                        reset={() => view()}
                      >
                        {(l) => (
                          <QueueLine
                            line={l()}
                            view={view()}
                            activeId={props.activeId ?? ''}
                            focusedSub={focusedSub}
                            osIcon={osIcon}
                            osTip={osTip}
                            isChildrenCollapsed={isChildrenCollapsed}
                            toggleChildren={toggleChildren}
                            spinnerDetailFor={spinnerDetailFor}
                            isChildActive={isChildActive}
                            onOpenLine={openLine}
                            onOpenDecision={openDecision}
                            onOpenContinued={openContinued}
                            onLineContextMenu={onLineContextMenu}
                          />
                        )}
                      </PresenceList>

                      <Show when={p().queued.length > 0}>
                        <li>
                          <DisclosureButton
                            class="sy-queue-more"
                            expanded={isExpanded(p().key)}
                            aria-controls={`sy-queue-q-${p().key}`}
                            data-testid="queued-toggle"
                            onClick={() => toggleExpanded(p().key)}
                          >
                            <span class="truncate">
                              {isExpanded(p().key) ? 'hide queued' : queuedLabel(p())}
                            </span>
                          </DisclosureButton>
                        </li>
                        <li id={`sy-queue-q-${p().key}`}>
                          <Collapse when={isExpanded(p().key)}>
                            <ul class="m-0 p-0 list-none">
                              <PresenceList
                                each={p().queued}
                                gap={0.25}
                                keyOf={(l) => l.key}
                                flipId={(l) => l.key}
                                reset={() => view()}
                              >
                                {(l) => (
                                  <QueueLine
                                    line={l()}
                                    view={view()}
                                    activeId={props.activeId ?? ''}
                                    focusedSub={focusedSub}
                                    osIcon={osIcon}
                                    osTip={osTip}
                                    isChildrenCollapsed={isChildrenCollapsed}
                                    toggleChildren={toggleChildren}
                                    spinnerDetailFor={spinnerDetailFor}
                                    isChildActive={isChildActive}
                                    onOpenLine={openLine}
                                    onOpenDecision={openDecision}
                                    onOpenContinued={openContinued}
                                    onLineContextMenu={onLineContextMenu}
                                  />
                                )}
                              </PresenceList>
                            </ul>
                          </Collapse>
                        </li>
                      </Show>

                      <PresenceList
                        each={p().done}
                        gap={0.25}
                        keyOf={(l) => l.key}
                        flipId={(l) => l.key}
                        itemTestId="done-line"
                        reset={() => view()}
                      >
                        {(l) => (
                          <div style={{ opacity: l().opacity }}>
                            <QueueLine
                              line={l()}
                              view={view()}
                              activeId={props.activeId ?? ''}
                              focusedSub={focusedSub}
                              osIcon={osIcon}
                              osTip={osTip}
                              isChildrenCollapsed={isChildrenCollapsed}
                              toggleChildren={toggleChildren}
                              spinnerDetailFor={spinnerDetailFor}
                              isChildActive={isChildActive}
                              onOpenLine={openLine}
                              onOpenDecision={openDecision}
                              onOpenContinued={openContinued}
                              onLineContextMenu={onLineContextMenu}
                            />
                          </div>
                        )}
                      </PresenceList>
                    </ul>
                  </section>
                );
              }}
            </For>

            <Show when={upNext().length > 0}>
              <section
                class="sy-queue-upnext"
                aria-labelledby="sy-queue-upnext-heading"
                data-testid="queue-up-next-section"
              >
                <DisclosureButton
                  class="sy-queue-upnext-toggle"
                  expanded={upNextOpen()}
                  aria-controls="sy-queue-upnext-list"
                  data-testid="up-next-toggle"
                  onClick={() => setUpNextOpen((v) => !v)}
                >
                  <span id="sy-queue-upnext-heading" class="sy-queue-band-title">
                    Up next
                  </span>
                  <span class="sy-queue-upnext-count font-mono-ide" data-testid="up-next-count">
                    {upNext().length}
                  </span>
                </DisclosureButton>

                <Collapse when={upNextOpen()}>
                  <ul
                    id="sy-queue-upnext-list"
                    class="m-0 mt-1 p-0 list-none"
                    data-testid="up-next-list"
                  >
                    <PresenceList
                      each={upNext()}
                      gap={1}
                      keyOf={(it) => it.issue_id}
                      flipId={(it) => `upnext:${it.issue_id}`}
                    >
                      {(item, idx) => {
                        const placement = () => formatPredictedPlacement(item());
                        const wait = () => formatWaitBadge(item());
                        return (
                          <div
                            class={['sy-queue-un-item', { 'sy-queue-un-held': !!item().held }]}
                            data-issue-sid={item().sid}
                            data-testid="up-next-item"
                          >
                            <div class="sy-queue-un-top">
                              <IssueId
                                class="sy-queue-un-sid"
                                issue={labeledIssue(item())}
                              />
                              <span class="sy-queue-un-prio font-mono-ide">{item().priority}</span>
                              <Show when={item().requeued}>
                                <span
                                  class="sy-queue-un-pill sy-queue-un-pill-muted"
                                  data-testid="up-next-requeued"
                                >
                                  re-queued
                                </span>
                              </Show>
                              <Show when={item().queue_rank && item().queue_rank! > 0}>
                                <span
                                  class="sy-queue-un-pill sy-queue-un-pill-blue"
                                  data-testid="up-next-pinned"
                                >
                                  #{item().queue_rank}
                                </span>
                              </Show>
                              <Tooltip text={item().title} triggerClass="flex-1 min-w-0">
                                <span
                                  class="sy-queue-un-title truncate block w-full"
                                  data-testid="up-next-title"
                                >
                                  {item().title}
                                </span>
                              </Tooltip>
                            </div>

                            <div class="sy-queue-un-meta">
                              <Show when={placement()}>
                                {(pl) => (
                                  <Tooltip text={`Predicted placement: ${pl()}`}>
                                    <span
                                      class="sy-queue-un-placement truncate"
                                      data-testid="up-next-placement"
                                    >
                                      {pl()}
                                    </span>
                                  </Tooltip>
                                )}
                              </Show>
                              <Show when={wait()}>
                                {(w) => (
                                  <Tooltip text={w().title}>
                                    <span
                                      class={[
                                        'sy-queue-un-pill',
                                        {
                                          'sy-queue-un-pill-amber': w().tone === 'amber',
                                          'sy-queue-un-pill-muted': w().tone === 'muted',
                                        },
                                      ]}
                                      data-testid="up-next-wait"
                                    >
                                      {w().label}
                                    </span>
                                  </Tooltip>
                                )}
                              </Show>
                            </div>

                            <Show when={item().steering_note}>
                              <Tooltip text={item().steering_note}>
                                <div
                                  class="sy-queue-un-note truncate"
                                  data-testid="up-next-steering-note"
                                >
                                  Steer: {item().steering_note}
                                </div>
                              </Tooltip>
                            </Show>

                            <div class="sy-queue-un-actions">
                              <button
                                type="button"
                                class="sy-focusable sy-queue-un-btn"
                                disabled={queueBusy() || (idx() === 0 && !!item().queue_rank)}
                                data-testid="up-next-bump"
                                onClick={() => void bumpToTop(item())}
                              >
                                Bump
                              </button>
                              <Show
                                when={item().held && item().hold_id}
                                fallback={
                                  <button
                                    type="button"
                                    class="sy-focusable sy-queue-un-btn"
                                    disabled={queueBusy()}
                                    data-testid="up-next-hold"
                                    onClick={() => void holdIssue(item())}
                                  >
                                    Hold
                                  </button>
                                }
                              >
                                <button
                                  type="button"
                                  class="sy-focusable sy-queue-un-btn sy-queue-un-btn-amber"
                                  disabled={queueBusy()}
                                  data-testid="up-next-resume"
                                  onClick={() => void resumeIssue(item())}
                                >
                                  Resume
                                </button>
                              </Show>
                              <button
                                type="button"
                                class={[
                                  'sy-focusable sy-queue-un-btn',
                                  { 'sy-queue-un-btn-active': steeringIssueId() === item().issue_id },
                                ]}
                                data-testid="up-next-steer"
                                onClick={() => toggleSteerForm(item())}
                              >
                                Steer
                              </button>
                            </div>

                            <Show when={steeringIssueId() === item().issue_id}>
                              <form
                                class="sy-queue-un-form"
                                data-testid="up-next-steer-form"
                                onSubmit={(ev) => void saveSteer(item(), ev)}
                              >
                                <div class="sy-queue-un-grid">
                                  <label class="sy-queue-un-field">
                                    <span>Agent</span>
                                    <select
                                      value={steerAgent()}
                                      data-testid="steer-agent"
                                      onChange={(ev) => setSteerAgent(ev.currentTarget.value)}
                                    >
                                      <option value="">Policy default</option>
                                      <For each={STEER_AGENT_OPTIONS}>
                                        {(ag) => <option value={ag}>{ag}</option>}
                                      </For>
                                    </select>
                                  </label>
                                  <label class="sy-queue-un-field">
                                    <span>Model</span>
                                    <input
                                      type="text"
                                      value={steerModel()}
                                      placeholder="Policy default"
                                      data-testid="steer-model"
                                      onInput={(ev) => setSteerModel(ev.currentTarget.value)}
                                    />
                                  </label>
                                  <label class="sy-queue-un-field">
                                    <span>Effort</span>
                                    <select
                                      value={steerEffort()}
                                      data-testid="steer-effort"
                                      onChange={(ev) => setSteerEffort(ev.currentTarget.value)}
                                    >
                                      <option value="">Default</option>
                                      <option value="low">low</option>
                                      <option value="medium">medium</option>
                                      <option value="high">high</option>
                                    </select>
                                  </label>
                                  <label class="sy-queue-un-field">
                                    <span>OS</span>
                                    <select
                                      value={steerOS()}
                                      data-testid="steer-os"
                                      onChange={(ev) => setSteerOS(ev.currentTarget.value)}
                                    >
                                      <option value="">Any</option>
                                      <option value="linux">linux</option>
                                      <option value="darwin">darwin</option>
                                      <option value="windows">windows</option>
                                    </select>
                                  </label>
                                </div>
                                <label class="sy-queue-un-field">
                                  <span>Machine</span>
                                  <select
                                    value={steerMachine()}
                                    data-testid="steer-machine"
                                    onChange={(ev) => setSteerMachine(ev.currentTarget.value)}
                                  >
                                    <option value="">Auto</option>
                                    <For each={app.fleet.workers()} keyed={(w) => w.id}>
                                      {(w) => (
                                        <option value={w().name}>
                                          {w().name} ({w().os})
                                        </option>
                                      )}
                                    </For>
                                  </select>
                                </label>
                                <label class="sy-queue-un-field">
                                  <span>Steering note</span>
                                  <input
                                    type="text"
                                    value={steerNote()}
                                    placeholder="e.g. Build and test on Windows"
                                    data-testid="steer-note"
                                    onInput={(ev) => setSteerNote(ev.currentTarget.value)}
                                  />
                                </label>
                                <div class="sy-queue-un-form-actions">
                                  <button
                                    type="submit"
                                    class="sy-focusable sy-queue-un-btn sy-queue-un-btn-primary"
                                    disabled={queueBusy()}
                                    data-testid="steer-save"
                                  >
                                    Save
                                  </button>
                                  <button
                                    type="button"
                                    class="sy-focusable sy-queue-un-btn"
                                    onClick={closeSteerForm}
                                    data-testid="steer-cancel"
                                  >
                                    Cancel
                                  </button>
                                </div>
                              </form>
                            </Show>
                          </div>
                        );
                      }}
                    </PresenceList>
                  </ul>
                </Collapse>
              </section>
            </Show>
          </nav>
        </Show>
      </Show>

      <Show when={activeScoreboardGroup()}>
        {(sbGroup) => (
          <Loading fallback={null}>
            <ScoreboardDialog
              group={sbGroup()}
              initialCategory={scoreboardCategory()}
              now={now()}
              onClose={closeScoreboard}
              onSelectItem={onScoreboardSelect}
            />
          </Loading>
        )}
      </Show>
    </div>
  );
}

export default QueueRail;
