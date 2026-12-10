import { createContext, createRoot, useContext } from 'solid-js';
import { ApiClientService } from './services/api-client.service';
import { AppUpdateService } from './services/app-update.service';
import { AuthService } from './services/auth.service';
import { ClientErrorService } from './services/client-error.service';
import { ChatActivityPreferenceService } from './services/chat-activity-preference.service';
import { ChatTransportService } from './services/chat-transport.service';
import { HostService, type HostWindow } from './services/host.service';
import { NotificationService } from './services/notification.service';
import { PushService } from './services/push.service';
import { SessionNavService } from './services/session-nav.service';
import { SyreSocketService } from './services/syre-socket.service';
import { ThemeService } from './services/theme.service';
import { ActivityStore } from './state/activity.store';
import { AgentAccountsStore } from './state/agent-accounts.store';
import { AgentChatStore } from './state/agent-chat.store';
import { AgentProfilesStore } from './state/agent-profiles.store';
import { AgentUseStore } from './state/agent-use.store';
import { AuditStore } from './state/audit.store';
import { ControlStore } from './state/control.store';
import { SubscriptionsStore } from './state/subscriptions.store';
import { DecisionsStore } from './state/decisions.store';
import { DevicesStore } from './state/devices.store';
import { FleetStore } from './state/fleet.store';
import { IssueStore } from './state/issue.store';
import { ObservedTranscriptStore } from './state/observed-transcript.store';
import { OrchestratorStore } from './state/orchestrator.store';
import { PathRootsStore } from './state/path-roots.store';
import { PeopleStore } from './state/people.store';
import { ProjectDiscoveryStore } from './state/project-discovery.store';
import { QuestionsStore } from './state/questions.store';
import { SessionHandoffStore } from './state/session-handoff.store';
import { SetupStore } from './state/setup.store';
import { StallStore } from './state/stall.store';
import { TakenControlStore } from './state/taken-control.store';
import { UpdateStore } from './state/update.store';
import { AgentUpdateStore } from './state/agent-update.store';
import { WorkStore } from './state/work.store';
import { ReloginService } from '../features/chat/relogin.service';
import { DeployApiService } from '../features/deploy/deploy-api.service';
import { DeployStore } from '../features/deploy/deploy.store';
import { IncidentApiService } from '../features/incident/incident-api.service';
import { IncidentStore } from '../features/incident/incident.store';
import { PipelineApiService } from '../features/pipeline/pipeline-api.service';
import { PipelineStore } from '../features/pipeline/pipeline.store';
import { ShipApiService } from '../features/ship/ship-api.service';
import { GithostApiService } from '../features/githost/githost-api.service';
import { RegistryApiService } from '../features/registry/registry-api.service';
import { ShipStore } from '../features/ship/ship.store';
import { RunbookApiService } from '../features/runbook/runbook-api.service';
import { RunbookStore } from '../features/runbook/runbook.store';
import { MaintenanceApiService } from '../features/maintenance/maintenance-api.service';
import { MaintenanceStore } from '../features/maintenance/maintenance.store';
import { AlertApiService, AlertStore } from '../features/alert/alert.store';
import { ReleaseGateStore } from '../features/deploy/release-gate.store';
import { RegistryPushStore } from '../features/registry/registry-push.store';
import { ChangesStore } from '../features/changes/changes.store';
import { EpicApiService } from '../features/epic/epic-api.service';
import { ProvenanceApiService } from '../features/provenance/provenance-api.service';
import { ReviewApiService } from '../features/review/review-api.service';
import { SnapshotApiService } from '../features/snapshot/snapshot-api.service';
import { HotkeyService } from '../layout/hotkey.service';
import { ConfirmDialogService } from '../shared/confirm-dialog/confirm-dialog.service';
import { ContextMenuService } from '../shared/context-menu/context-menu.service';
import { FileViewerService } from '../shared/file-viewer/file-viewer.service';
import { ToastService } from '../shared/toast/toast.service';
import { ObserveStore } from '../views/observe/observe.store';
import { PanelMetricsService } from '../views/panel-metrics.service';
import { QuickShellService } from '../views/quick-shell.service';
import { TakeControlService } from '../views/take-control.service';
import { ViewUiStore } from '../views/view-ui.store';
import { WorkTabsStore } from '../views/work/work-tabs.store';

export interface AppContainer {
  // Core services
  readonly api: ApiClientService;
  readonly auth: AuthService;
  readonly host: HostService;
  readonly appUpdate: AppUpdateService;
  /** Reports parts that failed to render to the hub's log. */
  readonly clientErrors: ClientErrorService;
  readonly push: PushService;
  readonly notifications: NotificationService;
  readonly theme: ThemeService;
  readonly sessionNav: SessionNavService;
  readonly chatActivityPref: ChatActivityPreferenceService;
  readonly chatTransport: ChatTransportService;
  readonly socket: SyreSocketService;

  // Core stores
  readonly activity: ActivityStore;
  readonly stalls: StallStore;
  readonly control: ControlStore;
  readonly fleet: FleetStore;
  readonly agentAccounts: AgentAccountsStore;
  readonly agentProfiles: AgentProfilesStore;
  readonly agentUse: AgentUseStore;
  readonly audit: AuditStore;
  readonly subscriptions: SubscriptionsStore;
  readonly devices: DevicesStore;
  readonly issues: IssueStore;
  readonly pathRoots: PathRootsStore;
  readonly people: PeopleStore;
  readonly projectDiscovery: ProjectDiscoveryStore;
  readonly handoff: SessionHandoffStore;
  readonly setup: SetupStore;
  readonly takenControl: TakenControlStore;
  readonly updates: UpdateStore;
  readonly agentUpdates: AgentUpdateStore;
  readonly orchestrator: OrchestratorStore;
  readonly agentChat: AgentChatStore;
  readonly observed: ObservedTranscriptStore;
  readonly questions: QuestionsStore;
  readonly work: WorkStore;
  readonly decisions: DecisionsStore;

  // Feature APIs & stores
  readonly deployApi: DeployApiService;
  readonly deploys: DeployStore;
  readonly incidentApi: IncidentApiService;
  readonly incidents: IncidentStore;
  readonly pipelineApi: PipelineApiService;
  readonly pipelines: PipelineStore;
  readonly shipApi: ShipApiService;
  readonly githostApi: GithostApiService;
  readonly registryApi: RegistryApiService;
  readonly ship: ShipStore;
  readonly runbookApi: RunbookApiService;
  readonly runbooks: RunbookStore;
  readonly maintenanceApi: MaintenanceApiService;
  readonly maintenance: MaintenanceStore;
  readonly alertApi: AlertApiService;
  readonly alerts: AlertStore;
  readonly releaseGates: ReleaseGateStore;
  readonly registryPushes: RegistryPushStore;
  readonly relogin: ReloginService;
  readonly snapshotApi: SnapshotApiService;
  readonly reviewApi: ReviewApiService;
  readonly provenanceApi: ProvenanceApiService;
  readonly epicApi: EpicApiService;
  /** Turn snapshots for the transcript and the changes drawer (diffs, reviews). */
  readonly changes: ChangesStore;

  // View & shared UI services
  readonly observe: ObserveStore;
  readonly workTabs: WorkTabsStore;
  readonly panelMetrics: PanelMetricsService;
  readonly toast: ToastService;
  readonly takeControl: TakeControlService;
  readonly quickShell: QuickShellService;
  readonly ui: ViewUiStore;
  readonly hotkeys: HotkeyService;
  readonly fileViewer: FileViewerService;
  readonly confirmDialog: ConfirmDialogService;
  readonly contextMenu: ContextMenuService;

  /** Replaces the navigation callback once the router is mounted. */
  setNavigator(fn: (path: string) => void): void;
  /** Disposes all reactive effects, timers, and WebSocket connections. */
  dispose(): void;
}

export interface CreateAppOptions {
  navigate?: (path: string) => void;
  hostWindow?: HostWindow | null;
}

/**
 * Default-less Solid 2.0 root context: throws `ContextNotFoundError` if consumed outside
 * `<AppContext value={container}>` and returns non-nullable `AppContainer`.
 */
export const AppContext = createContext<AppContainer>();

export function useApp(): AppContainer {
  return useContext(AppContext);
}

export function createAppContainer(opts: CreateAppOptions = {}): AppContainer {
  let navFn: (path: string) => void =
    opts.navigate ??
    ((path: string) => {
      if (typeof window !== 'undefined') {
        window.history.pushState({}, '', path);
        window.dispatchEvent(new PopStateEvent('popstate'));
      }
    });
  const navigate = (path: string) => navFn(path);

  return createRoot((disposeRoot) => {
    const api = new ApiClientService();
    const auth = new AuthService(api);
    const host = new HostService(navigate, opts.hostWindow);
    const appUpdate = new AppUpdateService(host);
    const clientErrors = new ClientErrorService(api, () => appUpdate.loadedVersion());
    const push = new PushService(api, host);
    const theme = new ThemeService();
    const chatActivityPref = new ChatActivityPreferenceService();

    // Core stores (dependency-ordered)
    const activity = new ActivityStore();
    const stalls = new StallStore();
    const control = new ControlStore(api);
    const fleet = new FleetStore(api, control, activity, stalls);
    const agentAccounts = new AgentAccountsStore(api, fleet);
    const agentProfiles = new AgentProfilesStore(api);
    const agentUse = new AgentUseStore(api);
    const audit = new AuditStore();
    const subscriptions = new SubscriptionsStore(api);
    const devices = new DevicesStore(api);
    const issues = new IssueStore(api);
    const pathRoots = new PathRootsStore(api);
    const people = new PeopleStore(api);
    const projectDiscovery = new ProjectDiscoveryStore(api, fleet);
    const handoff = new SessionHandoffStore(api);
    const setup = new SetupStore(api);
    const takenControl = new TakenControlStore();
    const updates = new UpdateStore(api);
    const agentUpdates = new AgentUpdateStore(api);
    const orchestrator = new OrchestratorStore(api);
    const observed = new ObservedTranscriptStore(api);
    const questions = new QuestionsStore(api);

    // Feature APIs & stores
    const deployApi = new DeployApiService(api);
    const deploys = new DeployStore(deployApi);
    const incidentApi = new IncidentApiService(api);
    const incidents = new IncidentStore(incidentApi);
    const pipelineApi = new PipelineApiService(api);
    const pipelines = new PipelineStore(pipelineApi);
    const shipApi = new ShipApiService(api);
    const githostApi = new GithostApiService(api);
    const registryApi = new RegistryApiService(api);
    const ship = new ShipStore(shipApi, deploys, incidents);
    const runbookApi = new RunbookApiService(api);
    const runbooks = new RunbookStore(runbookApi);
    const maintenanceApi = new MaintenanceApiService(api);
    const maintenance = new MaintenanceStore(maintenanceApi);
    const alertApi = new AlertApiService(api);
    const alerts = new AlertStore(alertApi);
    const releaseGates = new ReleaseGateStore(deployApi);
    const registryPushes = new RegistryPushStore(registryApi);

    // Late-bound socket reference breaks the ChatTransport <-> SyreSocket cycle cleanly.
    let socketRef: SyreSocketService | null = null;
    const chatTransport = new ChatTransportService(() => socketRef);
    const agentChat = new AgentChatStore(api, chatTransport, orchestrator);

    const work = new WorkStore(fleet, orchestrator, agentChat, questions, control, takenControl, activity, stalls, api);
    const decisions = new DecisionsStore(questions, control, work, issues, fleet, deploys, runbooks);
    const notifications = new NotificationService(host, navigate, {
      getSettings: () => fleet.settings(),
      pendingQuestions: () => questions.pending(),
      getQuestion: (id) => questions.question(id) ?? undefined,
      isGraceHeld: (id) => questions.isGraceHeld(id),
      openDecision: (key) => decisions.open(key),
    });

    const socket = new SyreSocketService({
      fleetStore: fleet,
      people,
      issueStore: issues,
      orchestratorStore: orchestrator,
      auditStore: audit,
      controlStore: control,
      handoffStore: handoff,
      questionsStore: questions,
      agentChat,
      observed,
      agentAccounts,
      activity,
      stalls,
      notifications,
      auth,
      devices,
      pipelines,
      deploys,
      incidents,
      ship,
      subscriptions,
      agentProfiles,
      updates,
      agentUpdates,
      runbooks,
      maintenance,
      alerts,
      releaseGates,
      registryPushes,
    });
    socketRef = socket;
    const snapshotApi = new SnapshotApiService(api);
    const reviewApi = new ReviewApiService(api);
    const provenanceApi = new ProvenanceApiService(api);
    const epicApi = new EpicApiService(api);
    const changes = new ChangesStore(snapshotApi, socket);

    const sessionNav = new SessionNavService(navigate, undefined, orchestrator);
    const relogin = new ReloginService(socket, agentAccounts, navigate);

    // View & shared UI services
    const observe = new ObserveStore();
    const workTabs = new WorkTabsStore();
    const panelMetrics = new PanelMetricsService();
    const toast = new ToastService();
    const takeControl = new TakeControlService(takenControl, api, control);
    const quickShell = new QuickShellService(api, fleet, takeControl, workTabs, toast, navigate);
    const ui = new ViewUiStore(fleet, quickShell, panelMetrics, navigate);
    const hotkeys = new HotkeyService();
    const fileViewer = new FileViewerService(api, workTabs, navigate);
    const confirmDialog = new ConfirmDialogService();
    const contextMenu = new ContextMenuService(host);

    return {
      api,
      auth,
      host,
      appUpdate,
      clientErrors,
      push,
      notifications,
      theme,
      sessionNav,
      chatActivityPref,
      chatTransport,
      socket,
      activity,
      stalls,
      control,
      fleet,
      agentAccounts,
      agentProfiles,
      agentUse,
      audit,
      subscriptions,
      devices,
      issues,
      pathRoots,
      people,
      projectDiscovery,
      handoff,
      setup,
      takenControl,
      updates,
      agentUpdates,
      orchestrator,
      agentChat,
      observed,
      questions,
      work,
      decisions,
      deployApi,
      deploys,
      incidentApi,
      incidents,
      pipelineApi,
      pipelines,
      shipApi,
      githostApi,
      registryApi,
      ship,
      runbookApi,
      runbooks,
      maintenanceApi,
      maintenance,
      alertApi,
      alerts,
      releaseGates,
      registryPushes,
      relogin,
      snapshotApi,
      reviewApi,
      provenanceApi,
      epicApi,
      changes,
      observe,
      workTabs,
      panelMetrics,
      toast,
      takeControl,
      quickShell,
      ui,
      hotkeys,
      fileViewer,
      confirmDialog,
      contextMenu,
      setNavigator(fn: (path: string) => void) {
        navFn = fn;
      },
      dispose() {
        socket.dispose();
        changes.dispose();
        relogin.dispose();
        notifications.dispose();
        theme.dispose();
        agentUse.dispose();
        fleet.dispose();
        stalls.dispose();
        updates.dispose();
        questions.dispose();
        panelMetrics.dispose();
        disposeRoot();
      },
    };
  });
}
