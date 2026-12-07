import { useInRouter, useNavigate } from '@solidjs/router';
import { Loading, Show, createEffect, createMemo, lazy, onSettled } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../core/app-context';
import { isExitedShellTask } from '../core/state/taken-control.store';
import { ConfirmDialogHost } from '../shared/confirm-dialog/ConfirmDialogHost';
import { ContextMenuHost } from '../shared/context-menu/ContextMenuHost';
import { Icon } from '../shared/Icon';
import { ModalDialog } from '../shared/ModalDialog';
import { machineContext, repoContext } from './session-entry';
import type { WorkTab } from './work/work-tabs.store';

// Every global modal is strictly lazy-loaded so mobile /inbox cold start downloads ZERO modal JS.
const ReloginDialog = lazy(() => import('../features/chat/ReloginDialog'));
const FileViewerHost = lazy(() => import('../shared/file-viewer/FileViewerHost'));
const DecisionsDialog = lazy(() => import('../features/decisions/DecisionsDialog'));
const MachinesDialog = lazy(() => import('../shared/machines/MachinesDialog'));
const AddMachinePanel = lazy(() => import('../layout/AddMachinePanel'));
const SettingsModal = lazy(() => import('../layout/SettingsModal'));
const SessionDispatchModal = lazy(() => import('../layout/SessionDispatchModal'));
const MachineDetailModal = lazy(() => import('../layout/MachineDetailModal'));
const QuickPalette = lazy(() => import('./QuickPalette'));
const ProjectsDialog = lazy(() => import('../features/projects/ProjectsDialog'));
const ProjectOnboardingModal = lazy(() => import('../features/projects/ProjectOnboardingModal'));
const AuditLog = lazy(() => import('../layout/AuditLog'));
const DecisionsAuditLog = lazy(() => import('../features/questions/DecisionsAuditLog'));
const DevicesDialog = lazy(() => import('../features/auth/DevicesDialog'));
const UpdateDialog = lazy(() => import('../features/update/UpdateDialog'));

export interface WorkspaceRootProps {
  children?: JSX.Element;
}

/**
 * Everything authenticated: starts the live connection and the stores, and hosts the
 * global modals (all lazy-loaded) that every view and the mobile inbox can open.
 */
export function WorkspaceRoot(props: WorkspaceRootProps) {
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

  let lastOnlineWorkerCount = -1;

  const inspectedWorker = createMemo(() => {
    const id = app.ui.inspectedWorkerId();
    return id ? (app.fleet.workersById()[id] ?? null) : null;
  });

  const navigateToWorkTab = (tab: WorkTab | null) => {
    if (!tab) {
      navigateTo('/work');
      return;
    }
    if (tab.kind === 'file') {
      navigateTo(`/work?file=${encodeURIComponent(tab.key)}`);
      return;
    }
    const sid =
      app.fleet.tasksById()[tab.id]?.sid ??
      app.orchestrator.sessions().find((s) => s.id === tab.id)?.sid ??
      '';
    navigateTo(sid ? `/work/${encodeURIComponent(sid)}` : '/work');
  };

  /** Closing after the add pane showed dismisses first run (a control-plane-only hub). */
  const closeMachines = (sawAdd: boolean) => {
    app.ui.machinesDialog.set(null);
    if (sawAdd) void app.setup.dismiss();
  };

  const onStarted = (ref: string) => {
    const t = app.fleet.tasksById()[ref];
    if (t) {
      app.ui.openInWork(t.sid);
      return;
    }
    const c = app.orchestrator.sessions().find((s) => s.id === ref || s.sid === ref);
    if (c) {
      app.ui.openInWork(c.sid);
      return;
    }
    if (ref) app.ui.openInWork(ref);
  };

  // Connect socket, boot stores, and wire global hotkeys on mount.
  onSettled(() => {
    const unregHotkeys = app.hotkeys.register((action) => {
      if (action.kind === 'palette') {
        app.ui.paletteOpen.set(true);
        return true;
      }
      if (action.kind === 'escape') app.ui.paletteOpen.set(false);
      return false;
    });

    void app.fleet
      .refresh()
      .catch(() => undefined)
      .finally(() => app.ui.fleetLoaded.set(true));
    void app.fleet.loadSettings().catch(() => undefined);
    void app.issues
      .load()
      .catch(() => undefined)
      .finally(() => app.issues.setLoaded(true));
    void app.control.load().catch(() => undefined);
    void app.questions.load().catch(() => undefined);
    void app.orchestrator
      .init()
      .catch(() => undefined)
      .finally(() => app.ui.chatsLoaded.set(true));
    void app.setup.load().catch(() => undefined);
    void app.updates.load().catch(() => undefined);
    void app.people.load().catch(() => undefined);
    void app.agentAccounts.load().catch(() => undefined);
    void app.agentProfiles.refresh().catch(() => undefined);
    void app.vault.refresh().catch(() => undefined);
    void app.deploys.loadAwaiting().catch(() => undefined);
    app.agentUse.start();
    app.socket.connect();

    return () => {
      unregHotkeys();
      app.socket.disconnect();
    };
  });

  // Trigger project discovery when online workers appear.
  createEffect(
    () => ({
      onlineCount: app.fleet.workers().filter((w) => w.status === 'online').length,
      needsSetup: app.setup.needsSetup(),
      loaded: app.ui.fleetLoaded(),
    }),
    ({ onlineCount, needsSetup, loaded }) => {
      if (!loaded || onlineCount === lastOnlineWorkerCount) return;
      lastOnlineWorkerCount = onlineCount;
      if (onlineCount > 0) {
        void app.projectDiscovery.refresh({ autoOpenOnboarding: !needsSetup });
      }
    },
  );

  // Close exited manual shell tabs and drop their Take Control automatically.
  createEffect(
    () => app.fleet.tasks(),
    (tasks) => {
      const exitedIds = new Set(app.takenControl.exitedShells(tasks));
      const byId = app.fleet.tasksById();
      for (const tab of app.workTabs.tabs()) {
        if (tab.kind === 'file') continue;
        const t = byId[tab.id];
        if (t && isExitedShellTask(t)) exitedIds.add(tab.id);
      }
      if (exitedIds.size === 0) return;
      let openId = '';
      for (const id of exitedIds) {
        if (app.takenControl.isInteractive(id)) app.takenControl.setInteractiveMode(id, false);
        const sid = byId[id]?.sid ?? '';
        if (app.sessionNav.isOpen(sid)) {
          openId = id;
          continue;
        }
        app.workTabs.closeTab(id);
      }
      if (openId) {
        const next = app.workTabs.closeTab(openId);
        navigateToWorkTab(next);
      }
    },
  );

  return (
    <div class="block h-dvh w-screen overflow-hidden bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]">
      {props.children}

      <ConfirmDialogHost />
      <ContextMenuHost />

      <Show when={app.relogin.request() !== null}>
        <Loading fallback={null}>
          <ReloginDialog />
        </Loading>
      </Show>

      <Show when={app.fileViewer.modal() !== null}>
        <Loading fallback={null}>
          <FileViewerHost />
        </Loading>
      </Show>

      <Show when={app.decisions.isOpen()}>
        <Loading fallback={null}>
          <DecisionsDialog />
        </Loading>
      </Show>

      <Show when={app.ui.machinesDialog()}>
        {(md) => (
          <Loading fallback={null}>
            <MachinesDialog
              state={md()}
              firstRun={app.setup.needsSetup()}
              onClosed={(ev) => closeMachines(ev.sawAdd)}
              onInspectMachine={(id) => {
                closeMachines(false);
                app.ui.inspectedWorkerId.set(id);
              }}
              renderAddPanel={(opts) => (
                <Loading fallback={null}>
                  <AddMachinePanel
                    firstRun={opts.firstRun}
                    onInspectMachine={opts.onInspectMachine}
                  />
                </Loading>
              )}
            />
          </Loading>
        )}
      </Show>

      <Show when={app.ui.settingsOpen()}>
        <Loading fallback={null}>
          <SettingsModal
            focusSection={app.ui.settingsSection()}
            onClose={() => app.ui.closeSettings()}
            onOpenDevices={(v) => {
              app.ui.closeSettings();
              app.ui.devicesOpen.set(v);
            }}
            onOpenUpdates={() => {
              app.ui.closeSettings();
              app.ui.updatesOpen.set(true);
            }}
          />
        </Loading>
      </Show>

      <Show when={app.ui.sessionRequest()}>
        {(req) => (
          <Loading fallback={null}>
            <SessionDispatchModal
              request={req()}
              onClose={() => app.ui.sessionRequest.set(null)}
              onStarted={onStarted}
            />
          </Loading>
        )}
      </Show>

      <Show when={inspectedWorker()}>
        {(w) => (
          <Loading fallback={null}>
            <MachineDetailModal
              worker={w()}
              onClose={() => app.ui.inspectedWorkerId.set(null)}
              onRemoved={() => app.ui.inspectedWorkerId.set(null)}
              onStartChat={(worker) => {
                app.ui.inspectedWorkerId.set(null);
                app.ui.newSession('chat', worker, machineContext(worker));
              }}
              onStartTerminal={(worker) => {
                app.ui.inspectedWorkerId.set(null);
                app.ui.openTerminal(worker.id);
              }}
            />
          </Loading>
        )}
      </Show>

      <Show when={app.ui.projectsOpen()}>
        <Loading fallback={null}>
          <ProjectsDialog
            onClose={() => app.ui.projectsOpen.set(false)}
            onChat={(ev) => {
              app.ui.projectsOpen.set(false);
              app.ui.newSession('chat', null, repoContext(ev.repo, ev.projectId));
            }}
          />
        </Loading>
      </Show>

      <Show when={app.projectDiscovery.wizardOpen()}>
        <Loading fallback={null}>
          <ProjectOnboardingModal initialStep={app.projectDiscovery.wizardInitialStep()} />
        </Loading>
      </Show>

      <Show when={app.ui.auditOpen()}>
        <ModalDialog
          open={true}
          onOpenChange={(open) => {
            if (!open) app.ui.auditOpen.set(false);
          }}
          label="Audit log"
          panelClass="w-full max-w-3xl h-[min(760px,88vh)] flex flex-col rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] overflow-hidden"
        >
          <div
            data-dialog-header=""
            class="flex items-center gap-2 px-4 h-12 shrink-0 border-b border-[var(--sy-hairline)]"
          >
            <h2 class="m-0 flex-1 fs-14 font-semibold">Audit log</h2>
            <button
              type="button"
              class="sy-icon-btn"
              aria-label="Close"
              onClick={() => app.ui.auditOpen.set(false)}
            >
              <Icon name="close" size={15} />
            </button>
          </div>
          <Loading fallback={null}>
            <AuditLog class="flex-1 min-h-0" />
          </Loading>
        </ModalDialog>
      </Show>

      <Show when={app.ui.decisionsOpen()}>
        <ModalDialog
          open={true}
          onOpenChange={(open) => {
            if (!open) app.ui.decisionsOpen.set(false);
          }}
          label="Decisions audit log"
          panelClass="w-full max-w-3xl h-[min(760px,88vh)] flex flex-col rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] overflow-hidden"
        >
          <div
            data-dialog-header=""
            class="flex items-center gap-2 px-4 h-12 shrink-0 border-b border-[var(--sy-hairline)]"
          >
            <h2 class="m-0 flex-1 fs-14 font-semibold">Decisions &amp; Autopilot Audit Log</h2>
            <button
              type="button"
              class="sy-icon-btn"
              aria-label="Close"
              onClick={() => app.ui.decisionsOpen.set(false)}
            >
              <Icon name="close" size={15} />
            </button>
          </div>
          <Loading fallback={null}>
            <DecisionsAuditLog
              class="flex-1 min-h-0"
              onNavigated={() => app.ui.decisionsOpen.set(false)}
            />
          </Loading>
        </ModalDialog>
      </Show>

      <Show when={app.ui.devicesOpen()}>
        {(view) => (
          <Loading fallback={null}>
            <DevicesDialog
              initialView={view()}
              onClose={() => app.ui.devicesOpen.set(null)}
            />
          </Loading>
        )}
      </Show>

      <Show when={app.ui.paletteOpen()}>
        <Loading fallback={null}>
          <QuickPalette onClose={() => app.ui.paletteOpen.set(false)} />
        </Loading>
      </Show>

      <Show when={app.ui.updatesOpen()}>
        <Loading fallback={null}>
          <UpdateDialog onClose={() => app.ui.updatesOpen.set(false)} />
        </Loading>
      </Show>
    </div>
  );
}

export default WorkspaceRoot;
