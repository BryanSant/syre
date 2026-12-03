import { ChangeDetectionStrategy, Component, OnDestroy, OnInit, computed, effect, inject, untracked } from '@angular/core';
import { Router, RouterOutlet } from '@angular/router';
import { SyreSocketService } from '../core/services/syre-socket.service';
import { ControlStore } from '../core/state/control.store';
import { FleetStore } from '../core/state/fleet.store';
import { ProjectDiscoveryStore } from '../core/state/project-discovery.store';
import { TicketStore } from '../core/state/ticket.store';
import { QuestionsStore } from '../core/state/questions.store';
import { SetupStore } from '../core/state/setup.store';
import { TakenControlStore, isExitedShellTask } from '../core/state/taken-control.store';
import { ExecutorStore } from '../core/state/executor.store';
import { SessionNavService } from '../core/services/session-nav.service';
import { FileViewerHostComponent } from '../shared/file-viewer/file-viewer-host.component';
import { ToastHostComponent } from '../shared/toast/toast-host.component';
import { CommandTab, CommandTabsStore } from './command/command-tabs.store';
import { ReloginDialogComponent } from '../features/chat/relogin-dialog.component';
import { NeedsYouDialogComponent } from '../features/needs-you/needs-you-dialog.component';
import { NeedsYouStore } from '../core/state/needs-you.store';
import { MachinesDialogComponent } from '../shared/machines/machines-dialog.component';
import { HotkeyService } from '../layout/hotkey.service';
import { MachineDetailModalComponent } from '../layout/machine-detail-modal.component';
import { SessionDispatchModalComponent } from '../layout/session-dispatch-modal.component';
import { SettingsModalComponent } from '../layout/settings-modal.component';
import { ModePaletteComponent } from './mode-palette.component';
import { ProjectsDialogComponent } from '../features/projects/projects-dialog.component';
import { ProjectOnboardingModalComponent } from '../features/projects/project-onboarding-modal.component';
import { AuditLogComponent } from '../layout/audit-log.component';
import { DecisionsAuditLogComponent } from '../features/questions/decisions-audit-log.component';
import { DevicesDialogComponent } from '../features/auth/devices-dialog.component';
import { ModalDialogComponent } from '../shared/modal-dialog.component';
import { IconComponent } from '../shared/icon.component';
import { ModeUiStore } from './mode-ui.store';
import { UpdateDialogComponent } from '../features/update/update-dialog.component';
import { UpdateStore } from '../core/state/update.store';
import { machineContext, repoContext } from './session-entry';

/**
 * Everything authenticated: starts the live connection and the
 * stores, and hosts the dialogs every mode (and the mobile inbox) can open.
 */
@Component({
  selector: 'sy-workspace-root',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterOutlet,
    NeedsYouDialogComponent,
    ReloginDialogComponent,
    MachinesDialogComponent,
    SettingsModalComponent,
    SessionDispatchModalComponent,
    MachineDetailModalComponent,
    ModePaletteComponent,
    ProjectsDialogComponent,
    ProjectOnboardingModalComponent,
    AuditLogComponent,
    DecisionsAuditLogComponent,
    DevicesDialogComponent,
    ModalDialogComponent,
    IconComponent,
    FileViewerHostComponent,
    ToastHostComponent,
    UpdateDialogComponent,
  ],
  host: { class: 'block h-dvh w-screen overflow-hidden bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]' },
  template: `
    <router-outlet />

    <sy-relogin-dialog />
    <sy-file-viewer-host />
    <sy-toast-host />
    @if (needsYou.isOpen()) {
      <sy-needs-you-dialog />
    }
    @if (ui.machinesDialog(); as md) {
      <sy-machines-dialog
        [state]="md"
        [firstRun]="setup.needsSetup()"
        (closed)="closeMachines($event.sawAdd)"
        (inspectMachine)="closeMachines(false); ui.inspectedWorkerId.set($event)"
      />
    }
    @if (ui.settingsOpen()) {
      <app-settings-modal
        [focusSection]="ui.settingsSection()"
        (close)="ui.closeSettings()"
        (openDevices)="ui.closeSettings(); ui.devicesOpen.set($event)"
        (openUpdates)="ui.closeSettings(); ui.updatesOpen.set(true)"
      />
    }
    @if (ui.sessionRequest(); as req) {
      <app-session-dispatch-modal [request]="req" (close)="ui.sessionRequest.set(null)" (started)="onStarted($event)" />
    }
    @if (inspectedWorker(); as w) {
      <app-machine-detail-modal
        [worker]="w"
        (close)="ui.inspectedWorkerId.set(null)"
        (removed)="ui.inspectedWorkerId.set(null)"
        (startChat)="ui.inspectedWorkerId.set(null); ui.newSession('chat', $event, machineContext($event))"
        (startTerminal)="ui.inspectedWorkerId.set(null); ui.openTerminal($event.id)"
      />
    }
    @if (ui.projectsOpen()) {
      <sy-projects-dialog (close)="ui.projectsOpen.set(false)" (chat)="ui.projectsOpen.set(false); ui.newSession('chat', null, repoContext($event.repo, $event.projectId))" />
    }
    @if (discovery.wizardOpen()) {
      <sy-project-onboarding-modal [initialStep]="discovery.wizardInitialStep()" />
    }
    @if (ui.auditOpen()) {
      <app-modal-dialog label="Audit log" panelClass="w-full max-w-3xl h-[min(760px,88vh)] flex flex-col rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] overflow-hidden" (close)="ui.auditOpen.set(false)">
        <div data-dialog-header class="flex items-center gap-2 px-4 h-12 shrink-0 border-b border-[var(--sy-hairline)]">
          <h2 class="m-0 flex-1 fs-14 font-semibold">Audit log</h2>
          <button type="button" class="sy-icon-btn" aria-label="Close" (click)="ui.auditOpen.set(false)"><app-icon name="close" [size]="15" /></button>
        </div>
        <app-audit-log class="flex-1 min-h-0" />
      </app-modal-dialog>
    }
    @if (ui.decisionsOpen()) {
      <app-modal-dialog label="Decisions audit log" panelClass="w-full max-w-3xl h-[min(760px,88vh)] flex flex-col rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] overflow-hidden" (close)="ui.decisionsOpen.set(false)">
        <div data-dialog-header class="flex items-center gap-2 px-4 h-12 shrink-0 border-b border-[var(--sy-hairline)]">
          <h2 class="m-0 flex-1 fs-14 font-semibold">Decisions &amp; Autopilot Audit Log</h2>
          <button type="button" class="sy-icon-btn" aria-label="Close" (click)="ui.decisionsOpen.set(false)"><app-icon name="close" [size]="15" /></button>
        </div>
        <sy-decisions-audit-log class="flex-1 min-h-0" (navigated)="ui.decisionsOpen.set(false)" />
      </app-modal-dialog>
    }
    @if (ui.devicesOpen(); as view) {
      <sy-devices-dialog [initialView]="view" (close)="ui.devicesOpen.set(null)" />
    }
    @if (ui.paletteOpen()) {
      <sy-mode-palette (close)="ui.paletteOpen.set(false)" />
    }
    @if (ui.updatesOpen()) {
      <sy-update-dialog (close)="ui.updatesOpen.set(false)" />
    }
  `,
})
export class WorkspaceRootComponent implements OnInit, OnDestroy {
  readonly ui = inject(ModeUiStore);
  readonly machineContext = machineContext;
  readonly repoContext = repoContext;
  readonly fleet = inject(FleetStore);
  readonly discovery = inject(ProjectDiscoveryStore);
  private lastOnlineWorkerCount = -1;
  private readonly tickets = inject(TicketStore);
  readonly setup = inject(SetupStore);
  readonly questions = inject(QuestionsStore);
  readonly needsYou = inject(NeedsYouStore);
  private readonly control = inject(ControlStore);
  private readonly socket = inject(SyreSocketService);
  private readonly taken = inject(TakenControlStore);
  private readonly orch = inject(ExecutorStore);
  private readonly commandTabs = inject(CommandTabsStore);
  private readonly nav = inject(SessionNavService);
  private readonly router = inject(Router);
  private readonly updates = inject(UpdateStore);

  readonly inspectedWorker = computed(() => {
    const id = this.ui.inspectedWorkerId();
    return id ? (this.fleet.workersById()[id] ?? null) : null;
  });

  constructor() {
    inject(HotkeyService).register((action) => {
      if (action.kind === 'palette') {
        this.ui.paletteOpen.set(true);
        return true;
      }
      if (action.kind === 'escape') this.ui.paletteOpen.set(false);
      return false;
    });
    effect(() => {
      const onlineCount = this.fleet.workers().filter((w) => w.status === 'online').length;
      const needsSetup = this.setup.needsSetup();
      const loaded = this.ui.fleetLoaded();
      if (!loaded || onlineCount === this.lastOnlineWorkerCount) return;
      this.lastOnlineWorkerCount = onlineCount;
      if (onlineCount > 0) {
        untracked(() => {
          void this.discovery.refresh({ autoOpenOnboarding: !needsSetup });
        });
      }
    });
    // A shell that exits closes its tab (and its Take Control), like a desktop terminal.
    // Also drop any closed/exited terminal tab that lingered (e.g. from localStorage or
    // exited while disconnected), selecting the neighbour tab just like clicking "X".
    effect(() => {
      const tasks = this.fleet.tasks();
      untracked(() => {
        const exitedIds = new Set(this.taken.exitedShells(tasks));
        const byId = this.fleet.tasksById();
        for (const tab of this.commandTabs.tabs()) {
          if (tab.kind === 'file') continue;
          const t = byId[tab.id];
          if (t && isExitedShellTask(t)) exitedIds.add(tab.id);
        }
        if (exitedIds.size === 0) return;
        let openId = '';
        for (const id of exitedIds) {
          if (this.taken.isInteractive(id)) this.taken.setInteractiveMode(id, false);
          const sid = byId[id]?.sid ?? '';
          if (this.nav.isOpen(sid)) {
            openId = id;
            continue;
          }
          this.commandTabs.closeTab(id);
        }
        if (openId) {
          const next = this.commandTabs.closeTab(openId);
          this.navigateToCommandTab(next);
        }
      });
    });
  }

  ngOnInit(): void {
    void this.fleet
      .refresh()
      .catch(() => undefined)
      .finally(() => this.ui.fleetLoaded.set(true));
    void this.tickets.load().catch(() => undefined).finally(() => this.tickets.loaded.set(true));
    void this.fleet.loadSettings();
    void this.control.load();
    void this.questions.load();
    void this.orch
      .loadSessions()
      .catch(() => undefined)
      .finally(() => this.ui.chatsLoaded.set(true));
    void this.setup.load();
    void this.updates.load();
    this.socket.connect();
  }

  ngOnDestroy(): void {
    this.socket.disconnect();
  }

  /** Closing after the add pane showed dismisses first run (a control-plane-only hub). */
  closeMachines(sawAdd: boolean): void {
    this.ui.machinesDialog.set(null);
    if (sawAdd) void this.setup.dismiss();
  }

  onStarted(ref: string): void {
    const t = this.fleet.tasksById()[ref];
    if (t) {
      this.ui.openInCommand(t.sid);
      return;
    }
    const c = this.orch.sessions().find((s) => s.id === ref || s.sid === ref);
    if (c) {
      this.ui.openInCommand(c.sid);
      return;
    }
    if (ref) this.ui.openInCommand(ref);
  }

  private navigateToCommandTab(tab: CommandTab | null): void {
    if (!tab) {
      void this.router.navigate(['/command']);
      return;
    }
    if (tab.kind === 'file') {
      void this.router.navigate(['/command'], { queryParams: { file: tab.key } });
      return;
    }
    const sid =
      this.fleet.tasksById()[tab.id]?.sid ??
      this.orch.sessions().find((s) => s.id === tab.id)?.sid ??
      '';
    void this.router.navigate(sid ? ['/command', sid] : ['/command']);
  }
}
