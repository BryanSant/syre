import { Injectable, computed, inject, signal } from '@angular/core';
import { Router } from '@angular/router';
import { SessionKind, Worker } from '../core/models/syre.models';
import { FleetStore } from '../core/state/fleet.store';
import { WorkItem } from '../core/state/work-logic';
import { SessionDispatchRequest } from '../layout/session-dispatch-modal.component';
import type { DevicesView } from '../features/auth/devices-dialog.component';
import type { MachinesDialogState, MachinesMode } from '../shared/machines/machines-dialog.component';
import { QuickShellService } from './quick-shell.service';
import { wantsDialog } from './session-entry';

export type PanelSide = 'left' | 'right';

/** A mode's side panel and the narrowest breakpoint it shows at. */
export interface ModePanel {
  label: string;
  min: 'md' | 'lg';
}

/**
 * The side panels each mode has, like VS Code's primary (left) and secondary (right)
 * side bars. The header's layout buttons show and hide them.
 */
export const MODE_PANELS: Readonly<Record<string, Partial<Record<PanelSide, ModePanel>>>> = {
  command: { left: { label: 'Live work', min: 'lg' }, right: { label: 'Needs you', min: 'md' } },
  work: { right: { label: 'Review', min: 'lg' } },
};

const HIDDEN_PANELS_KEY = 'syre.panels.hidden';

function loadHiddenPanels(): ReadonlySet<string> {
  try {
    const v = JSON.parse(localStorage.getItem(HIDDEN_PANELS_KEY) || '[]') as unknown;
    return new Set(Array.isArray(v) ? v.filter((k): k is string => typeof k === 'string') : []);
  } catch {
    return new Set();
  }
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
  /** Settings → Devices, opened on a view (list, Add a device, Connect an MCP client). */
  readonly devicesOpen = signal<DevicesView | null>(null);
  /** Side panels the user hid, as "<mode>:<side>"; remembered across visits. */
  readonly hiddenPanels = signal<ReadonlySet<string>>(loadHiddenPanels());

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

  /** Opens the New session dialog; `context` is what the entry point knows about the work. */
  newSession(kind: SessionKind, worker: Worker | null = null, context?: SessionDispatchRequest['context']): void {
    this.sessionRequest.set({ kind, worker, ...(context ? { context } : {}) });
  }

  /**
   * A Terminal button: a plain click opens a home-folder shell at once (on `worker`, else
   * the session-defaults machine); ⌥-click opens the New session dialog with `context`.
   * When the shell can't start (no machine, the hub refused) the dialog opens instead, so
   * the user can see why and pick another machine.
   */
  terminal(ev: { altKey?: boolean } | null = null, worker: Worker | null = null, context?: SessionDispatchRequest['context']): void {
    if (wantsDialog(ev)) {
      this.newSession('terminal', worker, context);
      return;
    }
    void this.shell.open(worker?.id ?? context?.workerId ?? '').then((ok) => {
      if (!ok) this.newSession('terminal', worker, context);
    });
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
    this.devicesOpen.set(null);
    this.updatesOpen.set(false);
  }
}
