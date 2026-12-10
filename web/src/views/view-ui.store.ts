import { createMemo, type Accessor } from 'solid-js';
import type { Repo, SessionKind, Worker } from '../core/models/syre.models';
import type { FleetStore } from '../core/state/fleet.store';
import { writableSignal, type WritableSignal } from '../core/state/orchestrator.store';
import type { WorkItem } from '../core/state/work-logic';
import type { WorkContext } from '../shared/work-context/work-context-logic';
import type { PanelMetricsService } from './panel-metrics.service';
import type { QuickShellService } from './quick-shell.service';

/** What the New Session modal was opened for. */
export interface SessionDispatchRequest {
  kind: SessionKind;
  worker: Worker | null;
  repo?: Repo | null;
  /** What the entry point knows about the work (docs/design/work-context.md). */
  context?: Partial<WorkContext>;
}

/** Settings -> Devices dialog sub-view. */
export type DevicesView = 'list' | 'add' | 'mcp';

/** Mode of the fleet Machines dialog. */
export type MachinesMode = 'browse' | 'select' | 'add';

/** What the Machines dialog opens on (`ViewUiStore.machinesDialog`). */
export interface MachinesDialogState {
  mode: MachinesMode;
  /** Select mode: machines checked at the start. */
  preselect?: readonly string[];
  /** Select mode opened from a picker: "Use selection" hands the machines back. */
  onApply?: (ids: string[]) => void;
}

export type PanelSide = 'left' | 'right';

/** A view's side panel, the narrowest breakpoint it shows at, and its width bounds (px). */
export interface ViewPanel {
  label: string;
  min: 'md' | 'lg';
  defaultWidth: number;
  minWidth: number;
  maxWidth: number;
  /** False for fixed-width rails that cannot be dragged wider or narrower. Defaults to true. */
  resizable?: boolean;
}

/** Minimum width (px) the center/main pane keeps when side panes are widened. */
export const MIN_MAIN_WIDTH = 360;

/**
 * The side panels each view has, like VS Code's primary (left) and secondary (right)
 * side bars. The header's layout buttons show and hide them, and their inward edges drag
 * to resize them.
 */
export const VIEW_PANELS: Readonly<Record<string, Partial<Record<PanelSide, ViewPanel>>>> = {
  work: {
    left: { label: 'Work Pipeline', min: 'lg', defaultWidth: 340, minWidth: 340, maxWidth: 340, resizable: false },
    right: { label: 'Decisions', min: 'md', defaultWidth: 320, minWidth: 240, maxWidth: 560 },
  },
  plan: {
    right: { label: 'Review', min: 'lg', defaultWidth: 400, minWidth: 300, maxWidth: 720 },
  },
};

const HIDDEN_PANELS_KEY = 'syre.panels.hidden';
export const PANEL_WIDTHS_KEY = 'syre.panels.widths';

function defaultNavigate(to: string): void {
  if (typeof window === 'undefined') return;
  window.history.pushState({}, '', to);
  window.dispatchEvent(new PopStateEvent('popstate'));
}

function loadHiddenPanels(): ReadonlySet<string> {
  try {
    const v = JSON.parse(localStorage.getItem(HIDDEN_PANELS_KEY) || '[]') as unknown;
    return new Set(Array.isArray(v) ? v.filter((k): k is string => typeof k === 'string') : []);
  } catch {
    return new Set();
  }
}

function panelSpec(view: string, side: PanelSide): ViewPanel | null {
  return VIEW_PANELS[view]?.[side] ?? null;
}

function clampToSpec(spec: ViewPanel, width: number): number {
  return Math.round(Math.max(spec.minWidth, Math.min(spec.maxWidth, width)));
}

function loadPanelWidths(): Readonly<Record<string, number>> {
  try {
    const raw = JSON.parse(localStorage.getItem(PANEL_WIDTHS_KEY) || '{}') as unknown;
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
    const out: Record<string, number> = {};
    for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
      if (typeof v !== 'number' || !Number.isFinite(v)) continue;
      const [view, side] = k.split(':');
      if (side !== 'left' && side !== 'right') continue;
      const spec = panelSpec(view, side);
      if (!spec || spec.resizable === false) continue;
      out[k] = clampToSpec(spec, v);
    }
    return out;
  } catch {
    return {};
  }
}

/**
 * Fits one or two open side panels into `containerWidth` without letting the main pane
 * drop below `minMain` or any side panel drop below its `minWidth`. Saved preferences
 * stay untouched when the window is temporarily narrower.
 */
export function fitSidePanels(
  containerWidth: number,
  left: { preferred: number; min: number; max: number } | null,
  right: { preferred: number; min: number; max: number } | null,
  minMain = MIN_MAIN_WIDTH,
): { left: number; right: number } {
  const lPref = left ? Math.round(Math.max(left.min, Math.min(left.max, left.preferred))) : 0;
  const rPref = right ? Math.round(Math.max(right.min, Math.min(right.max, right.preferred))) : 0;
  if (containerWidth <= 0) return { left: lPref, right: rPref };

  const minSum = (left?.min ?? 0) + (right?.min ?? 0);
  const budget = Math.max(minSum, Math.floor(containerWidth - minMain));
  if (lPref + rPref <= budget) return { left: lPref, right: rPref };

  if (left && !right) return { left: Math.max(left.min, budget), right: 0 };
  if (!left && right) return { left: 0, right: Math.max(right.min, budget) };
  if (!left || !right) return { left: 0, right: 0 };

  const extraBudget = Math.max(0, budget - minSum);
  const lExtra = lPref - left.min;
  const rExtra = rPref - right.min;
  const totalExtra = lExtra + rExtra;
  if (totalExtra <= 0) return { left: left.min, right: right.min };

  const lAlloc = Math.floor((extraBudget * lExtra) / totalExtra);
  const rAlloc = extraBudget - lAlloc;
  return { left: left.min + lAlloc, right: right.min + rAlloc };
}

/**
 * Page-level UI state shared by the views: which global dialogs are open and whether the
 * first fleet snapshot has arrived (so first run never flashes for a fleet that exists).
 */
export class ViewUiStore {
  readonly fleetLoaded = writableSignal(false);
  readonly chatsLoaded = writableSignal(false);
  /** Both fleet (workers/tasks) and chat session lists have finished their initial load. */
  readonly workLoaded: Accessor<boolean>;
  readonly paletteOpen = writableSignal(false);
  readonly settingsOpen = writableSignal(false);
  /** The Update dialog (Check for Updates…; SYR-AXR9K). */
  readonly updatesOpen = writableSignal(false);
  readonly settingsSection = writableSignal<'forges' | 'orchestrator' | 'environments' | null>(null);
  /** The Machines dialog and the mode it shows (browse, select, add); null when closed. */
  readonly machinesDialog = writableSignal<MachinesDialogState | null>(null);
  readonly sessionRequest = writableSignal<SessionDispatchRequest | null>(null);
  readonly inspectedWorkerId = writableSignal<string | null>(null);
  readonly projectsOpen = writableSignal(false);
  readonly auditOpen = writableSignal(false);
  readonly decisionsOpen = writableSignal(false);
  /** Settings → Devices, opened on a view (list, Add a device, Connect an MCP client). */
  readonly devicesOpen = writableSignal<DevicesView | null>(null);
  /** Side panels the user hid, as "<view>:<side>"; remembered across visits. */
  readonly hiddenPanels: WritableSignal<ReadonlySet<string>>;
  /** User-resized side panel widths in px, keyed by "<view>:<side>"; remembered across visits. */
  readonly panelWidths: WritableSignal<Readonly<Record<string, number>>>;
  /** Focused sub-agent job id per session id (null/absent = main conversation). */
  readonly focusedSubagent = writableSignal<Readonly<Record<string, string | null>>>({});

  /** No machines at all once the fleet has loaded: first run. */
  readonly firstRun: Accessor<boolean>;
  readonly onlineCount: Accessor<number>;

  private latestHiddenPanels: ReadonlySet<string>;
  private latestPanelWidths: Readonly<Record<string, number>>;

  constructor(
    private readonly fleet: FleetStore,
    private readonly shell: QuickShellService,
    private readonly metrics: PanelMetricsService,
    private readonly navigate: (to: string) => void = defaultNavigate,
  ) {
    this.latestHiddenPanels = loadHiddenPanels();
    this.hiddenPanels = writableSignal<ReadonlySet<string>>(this.latestHiddenPanels);

    this.latestPanelWidths = loadPanelWidths();
    this.panelWidths = writableSignal<Readonly<Record<string, number>>>(this.latestPanelWidths);

    this.workLoaded = createMemo(() => this.fleetLoaded() && this.chatsLoaded());
    this.firstRun = createMemo(() => this.fleetLoaded() && this.fleet.workers().length === 0);
    this.onlineCount = createMemo(() => this.fleet.workers().filter((w) => w.status === 'online').length);
  }

  /** Focus a specific sub-agent (or null for main) inside a session's chat view. */
  focusSubagent(sessionId: string, jobId: string | null): void {
    if (!sessionId) return;
    this.focusedSubagent.update((m) => {
      if ((m[sessionId] ?? null) === jobId) return m;
      return { ...m, [sessionId]: jobId };
    });
  }

  /** Whether `view`'s `side` panel is showing (it has one and the user hasn't hidden it). */
  panelOpen(view: string, side: PanelSide): boolean {
    return !!VIEW_PANELS[view]?.[side] && !this.hiddenPanels().has(`${view}:${side}`);
  }

  togglePanel(view: string, side: PanelSide): void {
    const isOpen = !!VIEW_PANELS[view]?.[side] && !this.latestHiddenPanels.has(`${view}:${side}`);
    this.setPanel(view, side, !isOpen);
  }

  setPanel(view: string, side: PanelSide, open: boolean): void {
    const key = `${view}:${side}`;
    if (open === !this.latestHiddenPanels.has(key)) return;
    const next = new Set(this.latestHiddenPanels);
    if (open) next.delete(key);
    else next.add(key);
    this.latestHiddenPanels = next;
    this.hiddenPanels.set(next);
    try {
      localStorage.setItem(HIDDEN_PANELS_KEY, JSON.stringify([...next]));
    } catch {
      // storage unavailable: the choice holds for this visit
    }
  }

  /** Effective bounds (px) for `view`'s `side` panel, incorporating live platform/font/DPI metrics. */
  panelBounds(view: string, side: PanelSide): ViewPanel | null {
    const spec = panelSpec(view, side);
    if (!spec) return null;
    if (view === 'work' && side === 'left') {
      const w = this.metrics.queueWidth();
      return { ...spec, defaultWidth: w, minWidth: w, maxWidth: w };
    }
    if (view === 'work' && side === 'right') {
      const minWidth = Math.min(spec.maxWidth, Math.max(spec.minWidth, this.metrics.decisionsMinWidth()));
      const defaultWidth = Math.max(spec.defaultWidth, minWidth);
      return { ...spec, minWidth, defaultWidth };
    }
    return spec;
  }

  /** Preferred width (px) for `view`'s `side` panel, falling back to its default. */
  panelWidth(view: string, side: PanelSide): number {
    const spec = this.panelBounds(view, side);
    if (!spec) return 0;
    if (spec.resizable === false) return spec.defaultWidth;
    const saved = this.panelWidths()[`${view}:${side}`];
    return saved !== undefined ? clampToSpec(spec, saved) : spec.defaultWidth;
  }

  /** Updates a panel's preferred width (clamped to its spec). Pass `persist = false` while dragging. */
  setPanelWidth(view: string, side: PanelSide, width: number, persist = true): void {
    const spec = this.panelBounds(view, side);
    if (!spec || spec.resizable === false || !Number.isFinite(width)) return;
    const key = `${view}:${side}`;
    const clamped = clampToSpec(spec, width);
    if (this.latestPanelWidths[key] !== clamped) {
      const next = { ...this.latestPanelWidths, [key]: clamped };
      this.latestPanelWidths = next;
      this.panelWidths.set(next);
    }
    if (persist) this.persistPanelWidths();
  }

  /** Restores a panel's width to its default and persists the change. */
  resetPanelWidth(view: string, side: PanelSide): void {
    const key = `${view}:${side}`;
    if (!(key in this.latestPanelWidths)) return;
    const next = { ...this.latestPanelWidths };
    delete next[key];
    this.latestPanelWidths = next;
    this.panelWidths.set(next);
    this.persistPanelWidths();
  }

  persistPanelWidths(): void {
    try {
      const current = this.latestPanelWidths;
      if (Object.keys(current).length === 0) localStorage.removeItem(PANEL_WIDTHS_KEY);
      else localStorage.setItem(PANEL_WIDTHS_KEY, JSON.stringify(current));
    } catch {
      // storage unavailable: the choice holds for this visit
    }
  }

  /** Opens the New session dialog; `context` is what the entry point knows about the work. */
  newSession(kind: SessionKind, worker: Worker | null = null, context?: SessionDispatchRequest['context']): void {
    this.sessionRequest.set({ kind, worker, ...(context ? { context } : {}) });
  }

  /** Opens a manual shell on `workerId` in `cwd` (default `~`) as a Work utility tab. */
  openTerminal(workerId: string, cwd = '~'): void {
    void this.shell.open(workerId, cwd);
  }

  /** Opens a session in Work (a tab next to the orchestrator). */
  openInWork(item: Pick<WorkItem, 'sid'> | string): void {
    const sid = typeof item === 'string' ? item : item.sid;
    this.navigate(`/work/${encodeURIComponent(sid)}`);
  }

  /** Opens the Machines dialog: browse by default, 'add' for every "Add machine" link. */
  openMachines(mode: MachinesMode = 'browse', opts: Omit<MachinesDialogState, 'mode'> = {}): void {
    this.machinesDialog.set({ mode, ...opts });
  }

  openSettings(section: 'forges' | 'orchestrator' | 'environments' | null = null): void {
    this.settingsSection.set(section);
    this.settingsOpen.set(true);
  }

  closeSettings(): void {
    this.settingsOpen.set(false);
    this.settingsSection.set(null);
  }

  closeAll(): void {
    this.paletteOpen.set(false);
    this.settingsOpen.set(false);
    this.settingsSection.set(null);
    this.machinesDialog.set(null);
    this.sessionRequest.set(null);
    this.inspectedWorkerId.set(null);
    this.projectsOpen.set(false);
    this.auditOpen.set(false);
    this.decisionsOpen.set(false);
    this.devicesOpen.set(null);
    this.updatesOpen.set(false);
  }
}
