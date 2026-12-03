import { Injectable, computed, inject, signal } from '@angular/core';
import { Router } from '@angular/router';
import { SessionKind, Worker } from '../core/models/syre.models';
import { FleetStore } from '../core/state/fleet.store';
import { WorkItem } from '../core/state/work-logic';
import { SessionDispatchRequest } from '../layout/session-dispatch-modal.component';
import type { DevicesView } from '../features/auth/devices-dialog.component';
import type { MachinesDialogState, MachinesMode } from '../shared/machines/machines-dialog.component';
import { QuickShellService } from './quick-shell.service';
import { PanelMetricsService } from './panel-metrics.service';

export type PanelSide = 'left' | 'right';

/** A mode's side panel, the narrowest breakpoint it shows at, and its width bounds (px). */
export interface ModePanel {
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
 * The side panels each mode has, like VS Code's primary (left) and secondary (right)
 * side bars. The header's layout buttons show and hide them, and their inward edges drag
 * to resize them.
 */
export const MODE_PANELS: Readonly<Record<string, Partial<Record<PanelSide, ModePanel>>>> = {
  command: {
    left: { label: 'Live work', min: 'lg', defaultWidth: 340, minWidth: 340, maxWidth: 340, resizable: false },
    right: { label: 'Needs you', min: 'md', defaultWidth: 320, minWidth: 240, maxWidth: 560 },
  },
  work: {
    right: { label: 'Review', min: 'lg', defaultWidth: 400, minWidth: 300, maxWidth: 720 },
  },
};

const HIDDEN_PANELS_KEY = 'syre.panels.hidden';
export const PANEL_WIDTHS_KEY = 'syre.panels.widths';

function loadHiddenPanels(): ReadonlySet<string> {
  try {
    const v = JSON.parse(localStorage.getItem(HIDDEN_PANELS_KEY) || '[]') as unknown;
    return new Set(Array.isArray(v) ? v.filter((k): k is string => typeof k === 'string') : []);
  } catch {
    return new Set();
  }
}

function panelSpec(mode: string, side: PanelSide): ModePanel | null {
  return MODE_PANELS[mode]?.[side] ?? null;
}

function clampToSpec(spec: ModePanel, width: number): number {
  return Math.round(Math.max(spec.minWidth, Math.min(spec.maxWidth, width)));
}

function loadPanelWidths(): Readonly<Record<string, number>> {
  try {
    const raw = JSON.parse(localStorage.getItem(PANEL_WIDTHS_KEY) || '{}') as unknown;
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
    const out: Record<string, number> = {};
    for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
      if (typeof v !== 'number' || !Number.isFinite(v)) continue;
      const [mode, side] = k.split(':');
      if (side !== 'left' && side !== 'right') continue;
      const spec = panelSpec(mode, side);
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
 * Page-level UI state shared by the modes: which global dialogs are open and whether the
 * first fleet snapshot has arrived (so first run never flashes for a fleet that exists).
 */
@Injectable({ providedIn: 'root' })
export class ModeUiStore {
  private readonly router = inject(Router);
  private readonly fleet = inject(FleetStore);
  private readonly shell = inject(QuickShellService);
  private readonly metrics = inject(PanelMetricsService);

  readonly fleetLoaded = signal(false);
  readonly chatsLoaded = signal(false);
  /** Both fleet (workers/tasks) and chat session lists have finished their initial load. */
  readonly workLoaded = computed(() => this.fleetLoaded() && this.chatsLoaded());
  readonly paletteOpen = signal(false);
  readonly settingsOpen = signal(false);
  /** The Update dialog (Check for Updates…; SYR-AXR9K). */
  readonly updatesOpen = signal(false);
  readonly settingsSection = signal<'forges' | 'executor' | null>(null);
  /** The Machines dialog and the mode it shows (browse, select, add); null when closed. */
  readonly machinesDialog = signal<MachinesDialogState | null>(null);
  readonly sessionRequest = signal<SessionDispatchRequest | null>(null);
  readonly inspectedWorkerId = signal<string | null>(null);
  readonly projectsOpen = signal(false);
  readonly auditOpen = signal(false);
  readonly decisionsOpen = signal(false);
  /** Settings → Devices, opened on a view (list, Add a device, Connect an MCP client). */
  readonly devicesOpen = signal<DevicesView | null>(null);
  /** Side panels the user hid, as "<mode>:<side>"; remembered across visits. */
  readonly hiddenPanels = signal<ReadonlySet<string>>(loadHiddenPanels());
  /** User-resized side panel widths in px, keyed by "<mode>:<side>"; remembered across visits. */
  readonly panelWidths = signal<Readonly<Record<string, number>>>(loadPanelWidths());

  /** No machines at all once the fleet has loaded: first run. */
  readonly firstRun = computed(() => this.fleetLoaded() && this.fleet.workers().length === 0);
  readonly onlineCount = computed(() => this.fleet.workers().filter((w) => w.status === 'online').length);

  /** Whether `mode`'s `side` panel is showing (it has one and the user hasn't hidden it). */
  panelOpen(mode: string, side: PanelSide): boolean {
    return !!MODE_PANELS[mode]?.[side] && !this.hiddenPanels().has(`${mode}:${side}`);
  }

  togglePanel(mode: string, side: PanelSide): void {
    this.setPanel(mode, side, !this.panelOpen(mode, side));
  }

  setPanel(mode: string, side: PanelSide, open: boolean): void {
    const key = `${mode}:${side}`;
    if (open === !this.hiddenPanels().has(key)) return;
    const next = new Set(this.hiddenPanels());
    if (open) next.delete(key);
    else next.add(key);
    this.hiddenPanels.set(next);
    try {
      localStorage.setItem(HIDDEN_PANELS_KEY, JSON.stringify([...next]));
    } catch {
      // storage unavailable: the choice holds for this visit
    }
  }

  /** Effective bounds (px) for `mode`'s `side` panel, incorporating live platform/font/DPI metrics. */
  panelBounds(mode: string, side: PanelSide): ModePanel | null {
    const spec = panelSpec(mode, side);
    if (!spec) return null;
    if (mode === 'command' && side === 'left') {
      const w = this.metrics.liveWorkWidth();
      return { ...spec, defaultWidth: w, minWidth: w, maxWidth: w };
    }
    if (mode === 'command' && side === 'right') {
      const minWidth = Math.min(spec.maxWidth, Math.max(spec.minWidth, this.metrics.needsYouMinWidth()));
      const defaultWidth = Math.max(spec.defaultWidth, minWidth);
      return { ...spec, minWidth, defaultWidth };
    }
    return spec;
  }

  /** Preferred width (px) for `mode`'s `side` panel, falling back to its default. */
  panelWidth(mode: string, side: PanelSide): number {
    const spec = this.panelBounds(mode, side);
    if (!spec) return 0;
    if (spec.resizable === false) return spec.defaultWidth;
    const saved = this.panelWidths()[`${mode}:${side}`];
    return saved !== undefined ? clampToSpec(spec, saved) : spec.defaultWidth;
  }

  /** Updates a panel's preferred width (clamped to its spec). Pass `persist = false` while dragging. */
  setPanelWidth(mode: string, side: PanelSide, width: number, persist = true): void {
    const spec = this.panelBounds(mode, side);
    if (!spec || spec.resizable === false || !Number.isFinite(width)) return;
    const key = `${mode}:${side}`;
    const clamped = clampToSpec(spec, width);
    if (this.panelWidths()[key] !== clamped) {
      this.panelWidths.set({ ...this.panelWidths(), [key]: clamped });
    }
    if (persist) this.persistPanelWidths();
  }

  /** Restores a panel's width to its default and persists the change. */
  resetPanelWidth(mode: string, side: PanelSide): void {
    const key = `${mode}:${side}`;
    if (!(key in this.panelWidths())) return;
    const next = { ...this.panelWidths() };
    delete next[key];
    this.panelWidths.set(next);
    this.persistPanelWidths();
  }

  persistPanelWidths(): void {
    try {
      const current = this.panelWidths();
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

  /** Opens a manual shell on `workerId` in `cwd` (default `~`) as a Command utility tab. */
  openTerminal(workerId: string, cwd = '~'): void {
    void this.shell.open(workerId, cwd);
  }

  /** Opens a session in Command (a tab next to the executor). */
  openInCommand(item: Pick<WorkItem, 'sid'> | string): void {
    const sid = typeof item === 'string' ? item : item.sid;
    void this.router.navigate(['/command', sid]);
  }

  /** Opens the Machines dialog: browse by default, 'add' for every "Add machine" link. */
  openMachines(mode: MachinesMode = 'browse', opts: Omit<MachinesDialogState, 'mode'> = {}): void {
    this.machinesDialog.set({ mode, ...opts });
  }

  openSettings(section: 'forges' | 'executor' | null = null): void {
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
