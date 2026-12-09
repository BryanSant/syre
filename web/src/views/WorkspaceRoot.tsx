import { useInRouter, useNavigate } from '@solidjs/router';
import { Loading, Show, createEffect, createMemo, createSignal, lazy, onSettled } from 'solid-js';
import { Contained } from '../shared/Contained';
import type { JSX } from '@solidjs/web';
import { useApp } from '../core/app-context';
import { isExitedShellTask } from '../core/state/taken-control.store';
import { ConfirmDialogHost } from '../shared/confirm-dialog/ConfirmDialogHost';
import { ToastHost } from '../shared/toast/ToastHost';
import { Icon } from '../shared/Icon';
import { ModalDialog } from '../shared/ModalDialog';
import { shouldOfferAddAgent } from '../features/agents/add-agent-logic';
import { machineContext, repoContext } from './session-entry';
import type { WorkTab } from './work/work-tabs.store';

// Every global modal is strictly lazy-loaded so mobile /inbox cold start downloads ZERO modal JS.
const ReloginDialog = lazy(() => import('../features/chat/ReloginDialog'));
const FileViewerHost = lazy(() => import('../shared/file-viewer/FileViewerHost'));
const ChangesHost = lazy(() => import('../features/changes/ChangesHost'));
const DecisionsDialog = lazy(() => import('../features/decisions/DecisionsDialog'));
const MachinesDialog = lazy(() => import('../shared/machines/MachinesDialog'));
const AddMachinePanel = lazy(() => import('../layout/AddMachinePanel'));
const AddAgentWizard = lazy(() => import('../features/agents/AddAgentWizard'));

/** How long first run lets connected machines' sign-ins be found before offering Add Agent. */
const ADD_AGENT_SETTLE_MS = 6000;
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
  /** This load found the hub needing setup: first run's dialogs open by themselves. */
  const [firstRunLoad, setFirstRunLoad] = createSignal(false);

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

    // A load that fails at startup is said, once for all of them, instead of leaving an
    // empty view that looks like "nothing yet".
    const failedLoads: string[] = [];
    let firstError = '';
    const bootFailed = (what: string) => (err: unknown) => {
      console.warn(`Syre could not load ${what}`, err);
      if (!failedLoads.length) {
        firstError = err instanceof Error ? err.message : String(err);
        // The other loads fail about together (the hub is down): one notice names them.
        setTimeout(() => {
          app.toast.error(`Could not load ${failedLoads.join(', ')}`, firstError, 12_000);
        }, 1500);
      }
      failedLoads.push(what);
    };

    void app.fleet
      .refresh()
      .catch(bootFailed('the fleet'))
      .finally(() => app.ui.fleetLoaded.set(true));
    void app.fleet.loadSettings().catch(bootFailed('settings'));
    void app.issues
      .load()
      .catch(bootFailed('issues'))
      .finally(() => app.issues.setLoaded(true));
    void app.control.load().catch(bootFailed('holds and requests'));
    void app.questions.load().catch(bootFailed('questions'));
    void app.orchestrator
      .init()
      .catch(bootFailed('chats'))
      .finally(() => app.ui.chatsLoaded.set(true));
    void app.setup
      .load()
      .then((st) => {
        // First run: pick the machines of the fleet before anything else.
        if (!st?.needs_setup) return;
        setFirstRunLoad(true);
        app.ui.openMachines('add');
      })
      .catch(bootFailed('setup'));
    void app.updates.load().catch(bootFailed('updates'));
    void app.people.load().catch(bootFailed('people'));
    void app.agentAccounts.load().catch(bootFailed('agent accounts'));
    void app.agentProfiles.refresh().catch(bootFailed('agent profiles'));
    void app.subscriptions.refresh().catch(bootFailed('the subscriptions'));
    void app.deploys.loadAwaiting().catch(bootFailed('deploys awaiting approval'));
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

  // First run with no agent signed in on any machine (once the machines are picked and
  // their sign-ins had time to be found): offer the Add Agent wizard, once.
  let offeredAddAgent = false;
  createEffect(
    () =>
      shouldOfferAddAgent({
        loaded:
          firstRunLoad() &&
          app.ui.fleetLoaded() &&
          app.subscriptions.loaded() &&
          app.setup.status() !== null &&
          !app.setup.needsSetup() &&
          !app.ui.machinesDialog(),
        onlineMachines: app.fleet.workers().filter((w) => w.status === 'online').length,
        subscriptions: app.subscriptions.list().length,
      }),
    (offer) => {
      if (!offer || offeredAddAgent) return;
      const t = setTimeout(() => {
        offeredAddAgent = true;
        app.subscriptions.openAddAgent();
      }, ADD_AGENT_SETTLE_MS);
      return () => clearTimeout(t);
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
      <ToastHost />

      <Show when={app.relogin.request() !== null}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <ReloginDialog />
          </Loading>
        </Contained>
      </Show>

      <Show when={app.fileViewer.modal() !== null}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <FileViewerHost />
          </Loading>
        </Contained>
      </Show>

      <Show when={app.changes.drawer() !== null}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <ChangesHost />
          </Loading>
        </Contained>
      </Show>

      <Show when={app.decisions.isOpen()}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <DecisionsDialog />
          </Loading>
        </Contained>
      </Show>

      <Show when={app.ui.machinesDialog()}>
        {(md) => (
          <Contained name="This dialog">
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
          </Contained>
        )}
      </Show>

      <Show when={app.subscriptions.addAgentOpen()}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <AddAgentWizard onClose={() => app.subscriptions.closeAddAgent()} />
          </Loading>
        </Contained>
      </Show>

      <Show when={app.ui.settingsOpen()}>
        <Contained name="This dialog">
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
        </Contained>
      </Show>

      <Show when={app.ui.sessionRequest()}>
        {(req) => (
          <Contained name="This dialog">
            <Loading fallback={null}>
              <SessionDispatchModal
                request={req()}
                onClose={() => app.ui.sessionRequest.set(null)}
                onStarted={onStarted}
              />
            </Loading>
          </Contained>
        )}
      </Show>

      <Show when={inspectedWorker()}>
        {(w) => (
          <Contained name="This dialog">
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
          </Contained>
        )}
      </Show>

      <Show when={app.ui.projectsOpen()}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <ProjectsDialog
              onClose={() => app.ui.projectsOpen.set(false)}
              onChat={(ev) => {
                app.ui.projectsOpen.set(false);
                app.ui.newSession('chat', null, repoContext(ev.repo, ev.projectId));
              }}
            />
          </Loading>
        </Contained>
      </Show>

      <Show when={app.projectDiscovery.wizardOpen()}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <ProjectOnboardingModal initialStep={app.projectDiscovery.wizardInitialStep()} />
          </Loading>
        </Contained>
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
          <Contained name="This dialog">
            <Loading fallback={null}>
              <AuditLog class="flex-1 min-h-0" />
            </Loading>
          </Contained>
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
          <Contained name="This dialog">
            <Loading fallback={null}>
              <DecisionsAuditLog
                class="flex-1 min-h-0"
                onNavigated={() => app.ui.decisionsOpen.set(false)}
              />
            </Loading>
          </Contained>
        </ModalDialog>
      </Show>

      <Show when={app.ui.devicesOpen()}>
        {(view) => (
          <Contained name="This dialog">
            <Loading fallback={null}>
              <DevicesDialog
                initialView={view()}
                onClose={() => app.ui.devicesOpen.set(null)}
              />
            </Loading>
          </Contained>
        )}
      </Show>

      <Show when={app.ui.paletteOpen()}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <QuickPalette onClose={() => app.ui.paletteOpen.set(false)} />
          </Loading>
        </Contained>
      </Show>

      <Show when={app.ui.updatesOpen()}>
        <Contained name="This dialog">
          <Loading fallback={null}>
            <UpdateDialog onClose={() => app.ui.updatesOpen.set(false)} />
          </Loading>
        </Contained>
      </Show>
    </div>
  );
}

export default WorkspaceRoot;
