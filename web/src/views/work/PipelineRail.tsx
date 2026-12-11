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
  untrack,
} from 'solid-js';
import { useApp } from '../../core/app-context';
import type { SubagentState } from '../../core/models/activity.models';
import type { LabeledIssue } from '../../core/models/issue-label';
import type { QueueItem } from '../../core/models/syre.models';
import { type WorkItem, canRenameSession, countWorkerSlots, startOfToday } from '../../core/state/work-logic';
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
} from '../../shared/spinner-logic';
import { Tooltip } from '../../shared/Tooltip';
import {
  SCOREBOARD_CATEGORIES,
  type ScoreboardCategory,
  type ScoreboardItem,
  type StoryLine,
  type StoryMachine,
  type StoryProject,
  buildStory,
  childSections,
  lineSubtitle,
  formatMachineSubtitle,
  formatMachineTooltip,
  formatPredictedPlacement,
  formatWaitBadge,
  nextStoryTransitionAt,
  dormantLabel,
  queuedLabel,
  shownLineKeys,
  storyTotals,
} from './pipeline-logic';
import { Contained } from '../../shared/Contained';
import { PauseEverything } from '../../features/control/PauseEverything';
import './PipelineRail.css';

const ScoreboardDialog = lazy(() => import('./ScoreboardDialog'));

const EXPANDED_ROWS_KEY = 'syre.pipeline.expandedRows';
const MAX_PERSISTED_EXPANDED_ROWS = 200;
const STEER_AGENT_OPTIONS = ['claude', 'codex', 'agy', 'grok', 'copilot', 'muse', 'opencode', 'kiro', 'pi'] as const;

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

/** What every queue line reads and calls, handed down the tree as one object. */
interface LineContext {
  isChildrenCollapsed: (l: StoryLine) => boolean;
  toggleChildren: (key: string, ev: MouseEvent) => void;
  spinnerDetailFor: (l: StoryLine) => SpinnerDetail | null;
  isChildActive: (c: StoryLine) => boolean;
  onOpenLine: (l: StoryLine) => void;
  onOpenDecision: (l: StoryLine) => void;
  onLineContextMenu: (l: StoryLine, ev: MouseEvent) => void;
  /** The session whose title is being edited in its row; '' for none. */
  renamingId: () => string;
  /** Ends the edit: with a title to save it, with null to leave the title as it was. */
  onRenameDone: (l: StoryLine, title: string | null) => void;
}

/**
 * The title of a line being renamed: a text field over the line's title. Enter or leaving
 * the field saves, Escape leaves the title as it was.
 */
function LineRename(props: { line: StoryLine; ctx: LineContext }) {
  const [draft, setDraft] = createSignal(untrack(() => (props.line.untitled ? '' : props.line.title)));
  let done = false;
  const finish = (title: string | null) => {
    if (done) return;
    done = true;
    props.ctx.onRenameDone(props.line, title);
  };
  return (
    <span class="sy-pipeline-rename">
      <input
        type="text"
        class="sy-pipeline-rename-input"
        data-testid="line-rename-input"
        aria-label="Rename session"
        value={draft()}
        ref={(el) =>
          queueMicrotask(() => {
            el.focus();
            el.select();
          })
        }
        onInput={(ev) => setDraft(ev.currentTarget.value)}
        onKeyDown={(ev) => {
          ev.stopPropagation();
          if (ev.key === 'Enter' && !ev.isComposing) {
            ev.preventDefault();
            finish(draft());
          } else if (ev.key === 'Escape') {
            ev.preventDefault();
            finish(null);
          }
        }}
        onBlur={() => finish(draft())}
        onClick={(ev) => ev.stopPropagation()}
        onContextMenu={(ev) => ev.stopPropagation()}
      />
    </span>
  );
}

/** A top-level line also reads the open tab. */
interface TopLineContext extends LineContext {
  activeId: () => string;
  focusedSub: (sessionId: string) => string | null;
  /** Opens the session the line's conversation went on in (StoryLine.continuedIn). */
  onOpenContinued: (l: StoryLine) => void;
}

/** The elapsed time at a line's end, when it has one. */
function LineElapsed(props: { line: StoryLine }) {
  return (
    <Show when={props.line.elapsed}>
      {(el) => (
        <span class="sy-pipeline-elapsed font-mono-ide" data-testid="line-elapsed">
          {el()}
        </span>
      )}
    </Show>
  );
}

/** "→ Decisions" on a line that is asking. */
function LineAsk(props: { line: StoryLine; ctx: LineContext }) {
  return (
    <Show when={props.line.state === 'asking'}>
      <button
        type="button"
        class="sy-focusable sy-pipeline-ask"
        data-testid="line-decisions"
        aria-label={`Decisions: ${props.line.title}`}
        onClick={() => props.ctx.onOpenDecision(props.line)}
      >
        → Decisions
      </button>
    </Show>
  );
}

/**
 * A line's children. The children it shuts with stay showing while it shuts: the last
 * child to go, or all of them when the row is collapsed, shrink out with the region, once.
 */
function LineChildren(props: { line: StoryLine; collapsed: boolean; ctx: LineContext }) {
  const children = () => props.line.children ?? [];
  return (
    <Collapse when={!props.collapsed && children().length > 0 && children()}>
      {(shown) => <PipelineChildrenTree lines={shown()} ctx={props.ctx} />}
    </Collapse>
  );
}

function PipelineChildrenTree(props: { lines: readonly StoryLine[]; ctx: LineContext }) {
  const sections = createMemo(() => childSections(props.lines));
  const hdrId = `sy-pipeline-sec-${createUniqueId()}`;

  return (
    <div class="sy-pipeline-children" data-testid="child-lines">
      <For each={sections()} keyed={(s) => s.id}>
        {(sec) => (
          <div class="sy-pipeline-child-section" data-section={sec().id}>
            <div class="sy-pipeline-child-section-hdr" id={`${hdrId}-${sec().id}`}>
              {sec().label}
            </div>
            <ul
              class="m-0 p-0 list-none"
              aria-labelledby={`${hdrId}-${sec().id}`}
            >
              <PresenceList each={sec().lines} keyOf={(c) => c.key} flipId={(c) => c.key} gap={0.25}>
                {(c) => (
                  <PipelineChildLine line={c()} ctx={props.ctx} />
                )}
              </PresenceList>
            </ul>
          </div>
        )}
      </For>
    </div>
  );
}

function PipelineChildLineBody(props: { line: StoryLine; ctx: LineContext }) {
  const children = () => props.line.children ?? [];
  const collapsed = () => props.ctx.isChildrenCollapsed(props.line);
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
          'sy-pipeline-line sy-pipeline-child-line',
          { 'sy-pipeline-active': props.ctx.isChildActive(props.line) },
        ]}
        data-work-item={props.line.sid}
        data-state={props.line.state}
        data-node={props.line.nodeId ?? undefined}
        data-node-kind={props.line.nodeKind ?? undefined}
        data-testid="child-line"
        onContextMenu={(ev) => props.ctx.onLineContextMenu(props.line, ev)}
      >
        <Show when={props.ctx.renamingId() === props.line.id}>
          <LineRename line={props.line} ctx={props.ctx} />
        </Show>
        <Show
          when={children().length > 0}
          fallback={<span class="sy-pipeline-chevron-spacer" aria-hidden="true" />}
        >
          <DisclosureButton
            class="sy-pipeline-chevron"
            expanded={!collapsed()}
            aria-label={childCount()}
            data-testid="children-toggle"
            onClick={(ev) => props.ctx.toggleChildren(props.line.key, ev)}
          />
        </Show>
        <button
          type="button"
          class="sy-focusable sy-pipeline-open sy-pipeline-child-open"
          aria-current={props.ctx.isChildActive(props.line) ? 'true' : undefined}
          disabled={!props.line.item}
          onClick={() => props.ctx.onOpenLine(props.line)}
        >
          <Show
            when={props.line.nodeKind !== 'shell' && props.line.nodeKind !== 'server'}
            fallback={
              <Show
                when={props.line.nodeKind === 'shell'}
                fallback={
                  <span
                    class="sy-pipeline-node-icon sy-pipeline-node-server"
                    aria-hidden="true"
                    data-testid="server-node-icon"
                  >
                    <Icon name="bolt" size={13} />
                  </span>
                }
              >
                <span
                  class={[
                    'sy-pipeline-node-icon sy-pipeline-node-shell',
                    { 'sy-pipeline-node-busy': props.line.state === 'working' },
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
              detail={props.ctx.spinnerDetailFor(props.line)}
              usage={props.line.usage}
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
                    'sy-pipeline-now block truncate fs-11',
                    {
                      'sy-pipeline-now-fading': !!props.line.doneFading,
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
          <LineElapsed line={props.line} />
        </button>
        <LineAsk line={props.line} ctx={props.ctx} />
      </div>
      <LineChildren line={props.line} collapsed={collapsed()} ctx={props.ctx} />
    </>
  );
}

function PipelineLineBody(props: { line: StoryLine; ctx: TopLineContext }) {
  const isActive = () =>
    props.ctx.activeId() === props.line.id && !props.ctx.focusedSub(props.line.id);
  const children = () => props.line.children ?? [];
  const collapsed = () => props.ctx.isChildrenCollapsed(props.line);
  const childCount = () => props.line.childSummary || String(children().length);
  const subtitle = () => lineSubtitle(props.line, collapsed());

  return (
    <>
      <div
        class={['sy-pipeline-line', { 'sy-pipeline-active': isActive() }]}
        data-work-item={props.line.sid}
        data-state={props.line.state}
        onContextMenu={(ev) => props.ctx.onLineContextMenu(props.line, ev)}
      >
        <Show when={props.ctx.renamingId() === props.line.id}>
          <LineRename line={props.line} ctx={props.ctx} />
        </Show>
        <Show
          when={children().length > 0}
          fallback={<span class="sy-pipeline-chevron-spacer" aria-hidden="true" />}
        >
          <Tooltip text={`${collapsed() ? 'Show ' : 'Hide '}${childCount()}`}>
            <DisclosureButton
              class="sy-pipeline-chevron"
              expanded={!collapsed()}
              aria-label={childCount()}
              data-testid="children-toggle"
              onClick={(ev) => props.ctx.toggleChildren(props.line.key, ev)}
            />
          </Tooltip>
        </Show>
        <button
          type="button"
          class="sy-focusable sy-pipeline-open"
          aria-current={isActive() ? 'true' : undefined}
          disabled={!props.line.item}
          onClick={() => props.ctx.onOpenLine(props.line)}
        >
          <ActivitySpinner
            state={props.line.state}
            machines={props.line.machines}
            agent={agentIconOf(props.line)}
            agentMark={true}
            coarse={props.line.coarse}
            tps={props.line.tps}
            detail={props.ctx.spinnerDetailFor(props.line)}
            usage={props.line.usage}
            fading={props.line.doneFading}
          />
          <span class="flex-1 min-w-0 flex flex-col">
            <Tooltip text={props.line.title} triggerClass="block min-w-0">
              <span class={['block truncate fs-12.5 text-[var(--sy-text)]', { italic: props.line.untitled }]}>
                {props.line.title}
              </span>
            </Tooltip>
            <Tooltip
              title={props.line.nowTooltipTitle}
              text={props.line.nowTitle}
              wrap={!!props.line.nowWrap}
              triggerClass="block min-w-0"
            >
              <span
                class={['sy-pipeline-now block truncate fs-11.5', { 'sy-pipeline-now-fading': !!props.line.doneFading }]}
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
          <LineElapsed line={props.line} />
        </button>
        <LineAsk line={props.line} ctx={props.ctx} />
        <Show when={props.line.continuedIn && (props.line.state === 'idle' || props.line.state === 'done')}>
          <button
            type="button"
            class="sy-focusable sy-pipeline-ask"
            data-testid="line-continued"
            aria-label={`Open the session it continued in: ${props.line.continuedIn?.title ?? ''}`}
            onClick={() => props.ctx.onOpenContinued(props.line)}
          >
            → Continued
          </button>
        </Show>
      </div>
      <LineChildren line={props.line} collapsed={collapsed()} ctx={props.ctx} />
    </>
  );
}

/** A queue line in its own boundary: one that cannot be drawn does not take the queue with it. */
function PipelineLine(props: { line: StoryLine; ctx: TopLineContext }) {
  return (
    <Contained name="This item" inline as="li">
      <PipelineLineBody {...props} />
    </Contained>
  );
}

function PipelineChildLine(props: { line: StoryLine; ctx: LineContext }) {
  return (
    <Contained name="This item" inline as="li">
      <PipelineChildLineBody {...props} />
    </Contained>
  );
}

export interface PipelineRailProps {
  activeId?: string;
  onOpen: (item: WorkItem) => void;
  class?: string;
}

/**
 * Work's left pane, the Work Pipeline: one strip of 24h status counts for all the work,
 * then one hierarchy, project > machine > agent row. Per project its name and the
 * orchestrator's headline (✦ marks orchestrator-written text); under it each machine
 * with work of the project (its load orb, name and state) and that machine's lines
 * (spinner, title, the 'now' line coloured by state, the agent), done lines fading
 * out; then the project's queue, collapsed. A machine with work in several projects is
 * under each; the Fleet view is the one arranged by machine.
 */
export function PipelineRail(props: PipelineRailProps) {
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
  const [scoreboardOpen, setScoreboardOpen] = createSignal(false);
  const [scoreboardCategory, setScoreboardCategory] = createSignal<ScoreboardCategory>('done');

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

  /** Every project's counts and items together: the one status strip at the top. */
  const totals = createMemo(() => storyTotals(story()));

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

  const isExpanded = (key: string) => !!expanded()[key];

  const toggleExpanded = (key: string) =>
    setExpanded((m) => ({ ...m, [key]: !m[key] }));

  /** A machine's dormant sessions show when opened, and while the open session is one of them. */
  const dormantKey = (m: StoryMachine) => `dormant:${m.key}`;
  const dormantOpen = (m: StoryMachine) =>
    isExpanded(dormantKey(m)) || (!!props.activeId && m.dormant.some((l) => l.id === props.activeId));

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
  let pipelineEl: HTMLElement | undefined;
  createFlip({
    host: () => pipelineEl,
    keys: () => [
      ...story().flatMap((g) => [
        `group:${g.key}`,
        ...g.machines.map((m) => `machine:${m.key}`),
        ...shownLineKeys(g.inFlight, isChildrenCollapsed),
        ...(isExpanded(g.key) ? shownLineKeys(g.queued, isChildrenCollapsed) : []),
        ...shownLineKeys(g.done, isChildrenCollapsed),
        ...g.machines.flatMap((m) => (dormantOpen(m) ? shownLineKeys(m.dormant, isChildrenCollapsed) : [])),
      ]),
      ...(upNextOpen() ? upNext().map((it) => `upnext:${it.issue_id}`) : []),
    ],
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

  const [renamingId, setRenamingId] = createSignal('');

  /** Saves a row's new title (the hub tells every page, so its tab follows) and gives the row back the focus. */
  const onRenameDone = (l: StoryLine, title: string | null) => {
    setRenamingId('');
    const row = document.querySelector<HTMLElement>(`.sy-pipeline-line[data-work-item="${l.sid}"] .sy-pipeline-open`);
    queueMicrotask(() => row?.focus());
    const next = (title ?? '').trim();
    if (!next || next === (l.item?.chat?.title ?? '').trim()) return;
    void app.orchestrator.renameSession(l.id, next).catch(() => {
      // The title stays as it was.
    });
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
    if (canRenameSession(l.item)) {
      items.push({
        id: 'pl-rename',
        label: 'Rename',
        icon: 'edit',
        action: () => {
          setRenamingId(l.id);
        },
      });
    }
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

  /** A machine header's hover: its load, what runs on it and what it has free. */
  const machineTip = (m: StoryMachine) => {
    const w = m.workerId ? app.fleet.workersById()[m.workerId] : undefined;
    const h = w && w.status === 'online' ? app.fleet.loadByWorker()[w.id] : undefined;
    const active = w ? (slotsByWorker().get(w.id) ?? w.active_tasks ?? 0) : 0;
    return formatMachineTooltip(w, h, active);
  };

  const lineCtx: TopLineContext = {
    activeId: () => props.activeId ?? '',
    focusedSub,
    isChildrenCollapsed,
    toggleChildren,
    spinnerDetailFor,
    isChildActive,
    onOpenLine: openLine,
    onOpenDecision: openDecision,
    onOpenContinued: openContinued,
    onLineContextMenu,
    renamingId,
    onRenameDone,
  };

  const formatBadgeCount = (n: number) => n.toLocaleString('en-US');

  const openScoreboard = (category: ScoreboardCategory) => {
    setScoreboardCategory(category);
    setScoreboardOpen(true);
  };

  const closeScoreboard = () => {
    setScoreboardOpen(false);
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
          id="sy-pipeline-heading"
        >
          Work Pipeline
        </h2>
        <Show when={!app.ui.firstRun()}>
          <PauseEverything />
        </Show>
      </div>

      <Show when={!app.ui.firstRun()}>
        <div
          class="sy-pipeline-cats shrink-0"
          role="group"
          aria-label="Status counts across every project (last 24 hours)"
          data-testid="pipeline-scoreboard-strip"
        >
          <For each={SCOREBOARD_CATEGORIES}>
            {(cat) => {
              const count = () => totals().counts[cat.id];
              return (
                <button
                  type="button"
                  class={[
                    'sy-focusable sy-pipeline-cat',
                    `sy-pipeline-cat-${cat.id}`,
                    count() > 0 ? 'sy-pipeline-cat-nonzero' : 'sy-pipeline-cat-zero',
                  ]}
                  data-category={cat.id}
                  aria-label={`${cat.label}: ${count()} in the last 24 hours`}
                  onClick={() => openScoreboard(cat.id)}
                >
                  <span class="sy-pipeline-cat-label">{cat.label}</span>
                  <Show when={count() > 0}>
                    <span
                      class="sy-pipeline-cat-badge font-mono-ide"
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
      </Show>

      <Show
        when={!app.ui.firstRun()}
        fallback={
          <p class="px-4 fs-13 leading-relaxed text-[var(--sy-text-secondary)]" data-testid="pipeline-empty">
            Every agent session on your machines shows up here, whether the orchestrator started it
            or you did, by project and then by machine.
          </p>
        }
      >
        <Show
          when={story().length > 0 || upNext().length > 0}
          fallback={
            <>
              <p class="px-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="pipeline-empty">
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
              pipelineEl = el;
            }}
            class="sy-pipeline-scroll flex-1 min-h-0 overflow-y-auto px-2 pb-3"
            aria-labelledby="sy-pipeline-heading"
            data-testid="pipeline"
          >
            <Show when={story().length > 0}>
              <div class="sy-pipeline-band-hdr" data-testid="pipeline-running-section">
                <span class="sy-pipeline-band-title">Running</span>
              </div>
            </Show>

            <For each={story()} keyed={(g) => g.key}>
              {(p) => {
                return (
                  <section
                    class="sy-pipeline-project"
                    data-flip-id={`group:${p().key}`}
                    aria-labelledby={`sy-pipeline-${p().key}`}
                    data-project={p().name}
                  >
                    <div class="px-2 flex flex-col gap-[3px]">
                      <div class="flex items-center gap-2">
                        <h3
                          class="m-0 fs-13.5 font-semibold text-[var(--sy-text)] truncate"
                          id={`sy-pipeline-${p().key}`}
                        >
                          {p().name}
                        </h3>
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
                    </div>

                    <For each={p().machines} keyed={(m) => m.key}>
                      {(m) => {
                        const worker = createMemo(() =>
                          m().workerId ? app.fleet.workersById()[m().workerId] : undefined,
                        );
                        // The machine's load ticks every few seconds; the tooltip and subtitle change only when their text/color does.
                        const tip = createMemo(() => machineTip(m()), {
                          equals: (a, b) => a.title === b.title && a.body === b.body,
                        });
                        const sub = createMemo(() => formatMachineSubtitle(m(), worker()), {
                          equals: (a, b) => a.text === b.text && a.color === b.color,
                        });
                        return (
                          <div
                            class="sy-pipeline-machine"
                            data-flip-id={`machine:${m().key}`}
                            data-machine={m().name}
                            data-testid="pipeline-machine"
                          >
                            <Tooltip title={tip().title} text={tip().body} triggerClass="block min-w-0">
                              <div class="sy-pipeline-machine-hdr">
                                <Show
                                  when={m().machine}
                                  fallback={
                                    <span
                                      class="sy-pipeline-machine-orb-empty"
                                      aria-hidden="true"
                                      data-testid="machine-orb-empty"
                                    >
                                      <Icon name="monitor" size={14} />
                                    </span>
                                  }
                                >
                                  {(mach) => (
                                    <LoadAvatar
                                      machine={mach()}
                                      size={30}
                                      shape="round"
                                      osMark={true}
                                      fallbackIcon="monitor"
                                      tooltip={false}
                                    />
                                  )}
                                </Show>
                                <span class="flex-1 min-w-0 flex flex-col">
                                  <h4 class="m-0 block truncate fs-12.5 font-semibold text-[var(--sy-text)]">
                                    {m().name}
                                  </h4>
                                  <span
                                    class="block truncate fs-11.5"
                                    style={{ color: sub().color }}
                                    data-testid="machine-status"
                                  >
                                    {sub().text}
                                  </span>
                                </span>
                              </div>
                            </Tooltip>
                            <ul class="m-0 p-0 list-none">
                              <PresenceList
                                each={m().inFlight}
                                gap={0.25}
                                keyOf={(l) => l.key}
                                flipId={(l) => l.key}
                              >
                                {(l) => <PipelineLine line={l()} ctx={lineCtx} />}
                              </PresenceList>
                              <PresenceList
                                each={m().done}
                                gap={0.25}
                                keyOf={(l) => l.key}
                                flipId={(l) => l.key}
                                itemTestId="done-line"
                              >
                                {(l) => (
                                  <div style={{ opacity: l().opacity }}>
                                    <PipelineLine line={l()} ctx={lineCtx} />
                                  </div>
                                )}
                              </PresenceList>
                              <Show when={m().dormant.length > 0}>
                                <li>
                                  <DisclosureButton
                                    class="sy-pipeline-more"
                                    expanded={dormantOpen(m())}
                                    aria-controls={`sy-pipeline-d-${m().key}`}
                                    data-testid="dormant-toggle"
                                    onClick={() => toggleExpanded(dormantKey(m()))}
                                  >
                                    <span class="truncate">
                                      {dormantOpen(m()) ? 'hide dormant' : dormantLabel(m())}
                                    </span>
                                  </DisclosureButton>
                                </li>
                                <li id={`sy-pipeline-d-${m().key}`}>
                                  <Collapse when={dormantOpen(m())}>
                                    <ul class="m-0 p-0 list-none">
                                      <PresenceList
                                        each={m().dormant}
                                        gap={0.25}
                                        keyOf={(l) => l.key}
                                        flipId={(l) => l.key}
                                        itemTestId="dormant-line"
                                      >
                                        {(l) => <PipelineLine line={l()} ctx={lineCtx} />}
                                      </PresenceList>
                                    </ul>
                                  </Collapse>
                                </li>
                              </Show>
                            </ul>
                          </div>
                        );
                      }}
                    </For>

                    <ul class="m-0 mt-1 p-0 list-none">
                      <Show when={p().queued.length > 0}>
                        <li>
                          <DisclosureButton
                            class="sy-pipeline-more"
                            expanded={isExpanded(p().key)}
                            aria-controls={`sy-pipeline-q-${p().key}`}
                            data-testid="queued-toggle"
                            onClick={() => toggleExpanded(p().key)}
                          >
                            <span class="truncate">
                              {isExpanded(p().key) ? 'hide queued' : queuedLabel(p())}
                            </span>
                          </DisclosureButton>
                        </li>
                        <li id={`sy-pipeline-q-${p().key}`}>
                          <Collapse when={isExpanded(p().key)}>
                            <ul class="m-0 p-0 list-none">
                              <PresenceList
                                each={p().queued}
                                gap={0.25}
                                keyOf={(l) => l.key}
                                flipId={(l) => l.key}
                              >
                                {(l) => (
                                  <PipelineLine line={l()} ctx={lineCtx} />
                                )}
                              </PresenceList>
                            </ul>
                          </Collapse>
                        </li>
                      </Show>

                    </ul>
                  </section>
                );
              }}
            </For>

            <Show when={upNext().length > 0}>
              <section
                class="sy-pipeline-upnext"
                aria-labelledby="sy-pipeline-upnext-heading"
                data-testid="queue-up-next-section"
              >
                <DisclosureButton
                  class="sy-pipeline-upnext-toggle"
                  expanded={upNextOpen()}
                  aria-controls="sy-pipeline-upnext-list"
                  data-testid="up-next-toggle"
                  onClick={() => setUpNextOpen((v) => !v)}
                >
                  <span id="sy-pipeline-upnext-heading" class="sy-pipeline-band-title">
                    Up next
                  </span>
                  <span class="sy-pipeline-upnext-count font-mono-ide" data-testid="up-next-count">
                    {upNext().length}
                  </span>
                </DisclosureButton>

                <Collapse when={upNextOpen()}>
                  <ul
                    id="sy-pipeline-upnext-list"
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
                            class={['sy-pipeline-un-item', { 'sy-pipeline-un-held': !!item().held }]}
                            data-issue-sid={item().sid}
                            data-testid="up-next-item"
                          >
                            <div class="sy-pipeline-un-top">
                              <IssueId
                                class="sy-pipeline-un-sid"
                                issue={labeledIssue(item())}
                              />
                              <span class="sy-pipeline-un-prio font-mono-ide">{item().priority}</span>
                              <Show when={item().requeued}>
                                <span
                                  class="sy-pipeline-un-pill sy-pipeline-un-pill-muted"
                                  data-testid="up-next-requeued"
                                >
                                  re-queued
                                </span>
                              </Show>
                              <Show when={item().queue_rank && item().queue_rank! > 0}>
                                <span
                                  class="sy-pipeline-un-pill sy-pipeline-un-pill-blue"
                                  data-testid="up-next-pinned"
                                >
                                  #{item().queue_rank}
                                </span>
                              </Show>
                              <Tooltip text={item().title} triggerClass="flex-1 min-w-0">
                                <span
                                  class="sy-pipeline-un-title truncate block w-full"
                                  data-testid="up-next-title"
                                >
                                  {item().title}
                                </span>
                              </Tooltip>
                            </div>

                            <div class="sy-pipeline-un-meta">
                              <Show when={placement()}>
                                {(pl) => (
                                  <Tooltip text={`Predicted placement: ${pl()}`}>
                                    <span
                                      class="sy-pipeline-un-placement truncate"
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
                                        'sy-pipeline-un-pill',
                                        {
                                          'sy-pipeline-un-pill-amber': w().tone === 'amber',
                                          'sy-pipeline-un-pill-muted': w().tone === 'muted',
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
                                  class="sy-pipeline-un-note truncate"
                                  data-testid="up-next-steering-note"
                                >
                                  Steer: {item().steering_note}
                                </div>
                              </Tooltip>
                            </Show>

                            <div class="sy-pipeline-un-actions">
                              <button
                                type="button"
                                class="sy-focusable sy-pipeline-un-btn"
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
                                    class="sy-focusable sy-pipeline-un-btn"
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
                                  class="sy-focusable sy-pipeline-un-btn sy-pipeline-un-btn-amber"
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
                                  'sy-focusable sy-pipeline-un-btn',
                                  { 'sy-pipeline-un-btn-active': steeringIssueId() === item().issue_id },
                                ]}
                                data-testid="up-next-steer"
                                onClick={() => toggleSteerForm(item())}
                              >
                                Steer
                              </button>
                            </div>

                            <Show when={steeringIssueId() === item().issue_id}>
                              <form
                                class="sy-pipeline-un-form"
                                data-testid="up-next-steer-form"
                                onSubmit={(ev) => void saveSteer(item(), ev)}
                              >
                                <div class="sy-pipeline-un-grid">
                                  <label class="sy-pipeline-un-field">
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
                                  <label class="sy-pipeline-un-field">
                                    <span>Model</span>
                                    <input
                                      type="text"
                                      value={steerModel()}
                                      placeholder="Policy default"
                                      data-testid="steer-model"
                                      onInput={(ev) => setSteerModel(ev.currentTarget.value)}
                                    />
                                  </label>
                                  <label class="sy-pipeline-un-field">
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
                                  <label class="sy-pipeline-un-field">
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
                                <label class="sy-pipeline-un-field">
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
                                <label class="sy-pipeline-un-field">
                                  <span>Steering note</span>
                                  <input
                                    type="text"
                                    value={steerNote()}
                                    placeholder="e.g. Build and test on Windows"
                                    data-testid="steer-note"
                                    onInput={(ev) => setSteerNote(ev.currentTarget.value)}
                                  />
                                </label>
                                <div class="sy-pipeline-un-form-actions">
                                  <button
                                    type="submit"
                                    class="sy-focusable sy-pipeline-un-btn sy-pipeline-un-btn-primary"
                                    disabled={queueBusy()}
                                    data-testid="steer-save"
                                  >
                                    Save
                                  </button>
                                  <button
                                    type="button"
                                    class="sy-focusable sy-pipeline-un-btn"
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

      <Show when={scoreboardOpen()}>
        <Loading fallback={null}>
          <ScoreboardDialog
            group={totals()}
            initialCategory={scoreboardCategory()}
            now={now()}
            onClose={closeScoreboard}
            onSelectItem={onScoreboardSelect}
          />
        </Loading>
      </Show>
    </div>
  );
}

export default PipelineRail;
