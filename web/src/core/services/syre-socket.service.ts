import type { AgentInstallStatus } from '../models/agent-install.models';
import { createEffect, createRoot, createSignal, getOwner, type Accessor, type Setter } from 'solid-js';
import type { ChatScopeView, MachineGroup } from '../../shared/machines/machine-target';
import {
  FRAME_HEADER_SIZE,
  FRAME_PTY_DATA,
  FRAME_PTY_SNAPSHOT,
  FRAME_PTY_SNAPSHOT_LINES,
  FRAME_PTY_STDIN,
  FRAME_SNAPSHOT_LINES_SIZE,
  FRAME_TASK_ID_SIZE,
  type AuditEvent,
  type AutopilotState,
  type ChatSession,
  type ChatToolCard,
  type Envelope,
  type FleetKind,
  type Issue,
  type IssueEdge,
  type PolicyDirective,
  type PolicyProposal,
  type Project,
  type PtyFrameEvent,
  type Repo,
  type Task,
  type TaskEvent,
  type UsageSummary,
  type Worker,
} from '../models/syre.models';
import type {
  AgentChatEvent,
  AgentLoginCallback,
  AgentLoginCancel,
  AgentLoginCode,
  AgentLoginEvent,
  AgentLoginStart,
  FleetAccount,
} from '../models/agent-chat.models';
import type { SubscriptionMeta } from '../models/subscription.models';
import type { AgentProfile } from '../models/agent-profile.models';
import type { SessionActivity, SessionStall, ShellReminder } from '../models/activity.models';
import type { Review } from '../models/review.models';
import type { Device } from '../models/device.models';
import { isPending, type QuestionView } from '../models/question.models';
import type {
  FleetEvent,
  FleetPause,
  Hold,
  ObservedAdoptUpdate,
  OverrideRequest,
  UserRequest,
  Veto,
} from '../models/control.models';
import type { UpdateStatus } from '../models/update.models';
import type { AgentUpdateFleetStatus } from '../models/agent-update.models';
import { displayId } from '../models/issue-label';
import type { PipelineRun } from '../../features/pipeline/pipeline.models';
import type { DeployView, Environment, EnvironmentDeleted } from '../../features/deploy/deploy.models';
import type { Incident } from '../../features/incident/incident.models';
import type { PipelineStore } from '../../features/pipeline/pipeline.store';
import type { DeployStore } from '../../features/deploy/deploy.store';
import type { IncidentStore } from '../../features/incident/incident.store';
import type { ShipStore } from '../../features/ship/ship.store';
import type { RunbookStore } from '../../features/runbook/runbook.store';
import type { RunbookUpdate } from '../../features/runbook/runbook.models';
import type { MaintenanceStore } from '../../features/maintenance/maintenance.store';
import type { MaintenanceUpdate } from '../../features/maintenance/maintenance.models';
import type { AlertStore } from '../../features/alert/alert.store';
import type { AlertSource } from '../../features/alert/alert.models';
import type { ReleaseGateStore } from '../../features/deploy/release-gate.store';
import type { Head } from '../../features/deploy/deploy.models';
import type { RegistryPushStore } from '../../features/registry/registry-push.store';
import type { ImagePush } from '../../features/registry/registry.models';
import type { ActivityStore } from '../state/activity.store';
import type { StallStore } from '../state/stall.store';
import type { AgentAccountsStore } from '../state/agent-accounts.store';
import type { AgentChatStore } from '../state/agent-chat.store';
import type { AuditStore } from '../state/audit.store';
import type { QuestionsStore } from '../state/questions.store';
import type { ControlStore } from '../state/control.store';
import type { SessionHandoffStore } from '../state/session-handoff.store';
import type { FleetStore } from '../state/fleet.store';
import type { IssueStore } from '../state/issue.store';
import type { OrchestratorStore } from '../state/orchestrator.store';
import type { DevicesStore } from '../state/devices.store';
import type { SubscriptionsStore } from '../state/subscriptions.store';
import type { AgentProfilesStore } from '../state/agent-profiles.store';
import type { PeopleStore, Person } from '../state/people.store';
import type { UpdateStore } from '../state/update.store';
import type { AgentUpdateStore } from '../state/agent-update.store';
import type { ObservedEventsPush, ObservedTranscriptStore } from '../state/observed-transcript.store';
import type { AuthService } from './auth.service';
import type { HubNotification, NotificationService } from './notification.service';
import { CHAT_PROTOCOL } from './chat-protocol';
import { RECONNECTED_EVENT } from './app-update.service';

export type ConnectionState = 'connected' | 'connecting' | 'disconnected';

type PtyListener = (ev: PtyFrameEvent) => void;
type AgentLoginListener = (ev: AgentLoginEvent) => void;
/** A fleet.update payload as a domain's own store reads it: its kind and its record's key. */
export type FleetUpdateFrame = { kind: FleetKind } & Record<string, unknown>;
type FleetUpdateListener = (p: FleetUpdateFrame) => void;

/** After this many consecutive failed handshakes, re-check the session via /api/auth/me. */
export const HANDSHAKE_FAILURES_BEFORE_AUTH_CHECK = 3;

/** Close code the hub uses when it signs a device out (revoked): 1008 policy violation. */
const SIGNED_OUT_CLOSE_CODE = 1008;

export interface SyreSocketDeps {
  fleetStore: FleetStore;
  people: PeopleStore;
  issueStore: IssueStore;
  orchestratorStore: OrchestratorStore;
  auditStore: AuditStore;
  controlStore: ControlStore;
  handoffStore: SessionHandoffStore;
  questionsStore: QuestionsStore;
  agentChat: AgentChatStore;
  observed: ObservedTranscriptStore;
  agentAccounts: AgentAccountsStore;
  activity: ActivityStore;
  stalls: StallStore;
  notifications: NotificationService;
  auth: AuthService;
  devices: DevicesStore;
  pipelines: PipelineStore;
  deploys: DeployStore;
  incidents: IncidentStore;
  ship: ShipStore;
  subscriptions: SubscriptionsStore;
  agentProfiles: AgentProfilesStore;
  updates: UpdateStore;
  agentUpdates: AgentUpdateStore;
  runbooks: RunbookStore;
  maintenance: MaintenanceStore;
  alerts: AlertStore;
  releaseGates: ReleaseGateStore;
  registryPushes: RegistryPushStore;
}

export class SyreSocketService {
  readonly state: Accessor<ConnectionState>;
  private readonly setState: Setter<ConnectionState>;

  private ws: WebSocket | null = null;
  private shouldReconnect = false;
  private reconnectAttempt = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private hasConnected = false;
  private failedHandshakes = 0;

  private desiredChatSession = '';
  private readonly chatWatchers = new Map<string, number>();
  private readonly subscribedChats = new Set<string>();
  private readonly ptyListeners = new Map<string, Set<PtyListener>>();
  private readonly agentLoginListeners = new Set<AgentLoginListener>();
  private readonly agentInstallListeners = new Set<(st: AgentInstallStatus) => void>();
  private readonly fleetUpdateListeners = new Set<FleetUpdateListener>();
  private readonly encoder = new TextEncoder();
  private readonly decoder = new TextDecoder();
  private presenceCleanup: (() => void) | null = null;
  private disposeEffectRoot: (() => void) | null = null;

  constructor(private readonly deps: SyreSocketDeps) {
    const [state, setState] = createSignal<ConnectionState>('disconnected');
    this.state = state;
    this.setState = setState;

    const wire = () => {
      createEffect(
        () => this.deps.orchestratorStore.activeSessionId(),
        (sid) => {
          this.setChatSubscription(sid);
        },
      );
    };

    if (getOwner()) {
      wire();
    } else {
      createRoot((d) => {
        this.disposeEffectRoot = d;
        wire();
      });
    }
  }

  dispose(): void {
    this.disconnect();
    this.presenceCleanup?.();
    this.presenceCleanup = null;
    this.disposeEffectRoot?.();
    this.disposeEffectRoot = null;
  }

  /**
   * Every fleet.update frame, for a feature's store that keeps its own records (turn
   * snapshots, review rounds, epics). Returns the unsubscribe.
   */
  onFleetUpdate(fn: FleetUpdateListener): () => void {
    this.fleetUpdateListeners.add(fn);
    return () => this.fleetUpdateListeners.delete(fn);
  }

  /** Subscribes this socket to chat events for `sessionId` ('' to unsubscribe). */
  setChatSubscription(sessionId: string): void {
    this.desiredChatSession = sessionId;
    this.syncChatSubscriptions();
  }

  /**
   * Receives a chat's events while it is shown outside the main chat view (a tab, a wall
   * tile). Returns the function that stops watching; the last watcher unsubscribes.
   */
  watchChat(sessionId: string): () => void {
    if (!sessionId) return () => undefined;
    this.chatWatchers.set(sessionId, (this.chatWatchers.get(sessionId) ?? 0) + 1);
    this.syncChatSubscriptions();
    let done = false;
    return () => {
      if (done) return;
      done = true;
      const n = (this.chatWatchers.get(sessionId) ?? 1) - 1;
      if (n <= 0) this.chatWatchers.delete(sessionId);
      else this.chatWatchers.set(sessionId, n);
      this.syncChatSubscriptions();
    };
  }

  private syncChatSubscriptions(): void {
    const want = new Set<string>(this.chatWatchers.keys());
    if (this.desiredChatSession) want.add(this.desiredChatSession);
    for (const id of [...this.subscribedChats]) {
      if (!want.has(id)) {
        this.sendJSON('chat.unsubscribe', { session_id: id });
        this.subscribedChats.delete(id);
      }
    }
    const order = [this.desiredChatSession, ...this.chatWatchers.keys()].filter(
      (id) => id && want.has(id),
    );
    for (const id of new Set(order)) {
      if (!this.subscribedChats.has(id) && this.sendJSON('chat.subscribe', { session_id: id })) {
        this.subscribedChats.add(id);
      }
    }
  }

  connect(): void {
    if (this.ws && (this.ws.readyState === WebSocket.OPEN || this.ws.readyState === WebSocket.CONNECTING)) {
      return;
    }
    this.shouldReconnect = true;
    this.hasConnected = false;
    this.failedHandshakes = 0;
    this.openSocket();
  }

  disconnect(): void {
    this.shouldReconnect = false;
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    if (this.ws) {
      const ws = this.ws;
      this.ws = null;
      ws.close(1000, 'client disconnect');
    }
    this.setState('disconnected');
    this.deps.orchestratorStore.onConnectionLost();
  }

  private openSocket(): void {
    if (typeof WebSocket === 'undefined') return;
    this.setState('connecting');
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const url = `${proto}//${window.location.host}/ws/client`;
    const ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    this.ws = ws;
    let opened = false;

    ws.onopen = () => {
      opened = true;
      this.failedHandshakes = 0;
      const isReconnect = this.hasConnected;
      this.hasConnected = true;
      this.reconnectAttempt = 0;
      this.setState('connected');
      void this.deps.handoffStore.loadPendingAdopts();
      void this.deps.runbooks.loadAwaiting();
      if (isReconnect) {
        // The first connect follows the workspace's boot loads; a reconnect re-reads what
        // may have changed while the socket was down.
        void this.deps.fleetStore.refresh();
        void this.deps.agentAccounts.load();
        void this.deps.deploys.loadAwaiting();
        void this.deps.orchestratorStore.onReconnected();
        void this.deps.agentChat.onReconnected();
        for (const id of this.chatWatchers.keys()) void this.deps.agentChat.catchUp(id);
        void this.deps.issueStore.load();
        void this.deps.controlStore.load();
        void this.deps.questionsStore.load();
        if (typeof window !== 'undefined') window.dispatchEvent(new Event(RECONNECTED_EVENT));
      }
      this.reportPresence();
      this.subscribedChats.clear();
      this.syncChatSubscriptions();
      for (const taskId of this.ptyListeners.keys()) {
        this.sendJSON('pty.subscribe', { task_id: taskId });
      }
    };

    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        this.handleBinaryFrame(new Uint8Array(ev.data));
      } else if (typeof ev.data === 'string') {
        this.handleTextFrame(ev.data);
      }
    };

    ws.onclose = (ev?: CloseEvent) => {
      if (this.ws !== ws) return;
      this.ws = null;
      this.setState('disconnected');
      this.deps.orchestratorStore.onConnectionLost();
      if (opened && ev?.code === SIGNED_OUT_CLOSE_CODE) {
        void this.deps.auth.verifySession().then((valid) => {
          if (!valid) this.disconnect();
        });
      } else if (!opened) {
        this.failedHandshakes++;
        if (this.failedHandshakes % HANDSHAKE_FAILURES_BEFORE_AUTH_CHECK === 0) {
          void this.deps.auth.verifySession().then((valid) => {
            if (!valid) this.disconnect();
          });
        }
      }
      if (this.shouldReconnect) {
        const delay = Math.min(1000 * Math.pow(2, this.reconnectAttempt), 15000);
        this.reconnectAttempt++;
        this.reconnectTimer = setTimeout(() => this.openSocket(), delay);
      }
    };

    ws.onerror = () => {
      // onclose handles reconnect
    };
  }

  private handleTextFrame(raw: string): void {
    let env: Envelope;
    try {
      env = JSON.parse(raw) as Envelope;
    } catch {
      return;
    }

    const d = this.deps;
    switch (env.type) {
      case 'fleet.update': {
        const p = env.payload as
          | {
              kind: FleetKind;
              worker?: Worker;
              task?: Task;
              event?: TaskEvent;
              project?: Project;
              repo?: Repo;
              audit?: AuditEvent;
              deleted_id?: string;
              worker_id?: string;
              accounts?: FleetAccount[];
              subscriptions?: SubscriptionMeta[];
              agent_profiles?: AgentProfile[];
              chat_session?: ChatSession;
              fleet_event?: FleetEvent;
              hold?: Hold;
              request?: UserRequest;
              override?: OverrideRequest;
              veto?: Veto;
              pause?: FleetPause;
              question?: QuestionView;
              activity?: SessionActivity;
              stall?: SessionStall;
              review?: Review;
              device?: Device;
              shell_reminder?: ShellReminder;
              autopilot?: AutopilotState;
              directive?: PolicyDirective;
              policy_proposal?: PolicyProposal;
              issue?: Issue;
              issue_edge?: IssueEdge;
              labels?: string[];
              machine_groups?: MachineGroup[];
              chat_scope?: ChatScopeView;
              person?: Person;
              observed_adopt?: ObservedAdoptUpdate;
              pipeline_run?: PipelineRun;
              deploy?: DeployView;
              environment?: Environment | EnvironmentDeleted;
              incident?: Incident;
              runbook?: RunbookUpdate;
              maintenance?: MaintenanceUpdate;
              alert_source?: AlertSource;
              deploy_head?: Head;
              registry_push?: ImagePush;
            }
          | undefined;
        if (!p) return;
        for (const fn of this.fleetUpdateListeners) fn(p as unknown as FleetUpdateFrame);
        if (p.kind === 'subscriptions' && Array.isArray(p.subscriptions)) {
          d.subscriptions.applySnapshot(p.subscriptions);
        }
        if (p.kind === 'agent_profiles' && Array.isArray(p.agent_profiles)) {
          d.agentProfiles.applySnapshot(p.agent_profiles);
        }
        if (p.kind === 'worker' && p.worker) {
          d.fleetStore.upsertWorker(p.worker);
        } else if (p.kind === 'task' && p.task) {
          const prev = d.fleetStore.tasksById()[p.task.id];
          const worker = d.fleetStore.workersById()[p.task.worker_id];
          const workerName = worker?.name || displayId(worker?.sid) || p.task.worker_id;
          d.fleetStore.upsertTask(p.task);
          d.issueStore.applyTaskDigest(p.task);
          d.notifications.notifyTaskTransition(prev?.status, p.task, workerName);
        } else if (p.kind === CHAT_PROTOCOL.fleetAccountsKind) {
          d.agentAccounts.apply(p.accounts ?? []);
        } else if (p.kind === CHAT_PROTOCOL.fleetChatSessionKind && p.chat_session?.id) {
          d.agentChat.onSessionUpsert(p.chat_session);
        } else if (p.kind === CHAT_PROTOCOL.fleetChatSessionDeletedKind && p.deleted_id) {
          void d.agentChat.onSessionDeleted(p.deleted_id);
          d.activity.forget(`chat:${p.deleted_id}`);
        } else if (p.kind === 'activity' && p.activity) {
          d.activity.apply(p.activity);
        } else if (p.kind === 'stall' && p.stall) {
          d.stalls.apply(p.stall);
        } else if (p.kind === 'stall_deleted' && p.deleted_id) {
          d.stalls.forget(p.deleted_id);
        } else if (p.kind === 'review' && p.review) {
          d.fleetStore.upsertReview(p.review);
          d.ship.decisionsChanged();
        } else if (p.kind === 'pipeline_run' && p.pipeline_run) {
          d.pipelines.apply(p.pipeline_run);
        } else if (p.kind === 'deploy' && p.deploy) {
          d.deploys.applyDeploy(p.deploy);
          d.ship.decisionsChanged();
        } else if (p.kind === 'environment' && p.environment) {
          d.deploys.applyEnvironment(p.environment);
        } else if (p.kind === 'incident' && p.incident) {
          d.incidents.apply(p.incident);
        } else if (p.kind === 'runbook' && p.runbook) {
          d.runbooks.applyUpdate(p.runbook);
        } else if (p.kind === 'maintenance' && p.maintenance) {
          d.maintenance.applyUpdate(p.maintenance);
        } else if (p.kind === 'alert_source' && p.alert_source) {
          d.alerts.apply(p.alert_source);
        } else if (p.kind === 'deploy_head' && p.deploy_head) {
          d.releaseGates.applyHead(p.deploy_head);
        } else if (p.kind === 'registry_push' && p.registry_push) {
          d.registryPushes.apply(p.registry_push);
        } else if (p.kind === 'device' && p.device) {
          d.devices.apply(p.device);
        } else if (p.kind === 'device_revoked' && p.deleted_id) {
          d.devices.remove(p.deleted_id);
        } else if (p.kind === 'audit' && p.audit) {
          d.auditStore.publish(p.audit);
        } else if (p.kind === 'fleet_event' && p.fleet_event) {
          d.controlStore.applyEvent(p.fleet_event);
        } else if (p.kind === 'hold' && p.hold) {
          d.controlStore.applyHold(p.hold);
        } else if (p.kind === 'request' && p.request) {
          d.controlStore.applyRequest(p.request);
        } else if (p.kind === 'override' && p.override) {
          d.controlStore.applyOverride(p.override);
        } else if (p.kind === 'shell_reminder' && p.shell_reminder) {
          d.controlStore.applyShellReminder(p.shell_reminder);
        } else if (p.kind === 'veto' && p.veto) {
          d.controlStore.applyVeto(p.veto);
        } else if (p.kind === 'pause' && p.pause) {
          d.controlStore.applyPause(p.pause);
        } else if (p.kind === 'autopilot' && p.autopilot) {
          d.fleetStore.applyAutopilot(p.autopilot);
        } else if (p.kind === 'directive' && p.directive) {
          d.fleetStore.applyDirective(p.directive);
        } else if (p.kind === 'machine_labels' && p.worker_id) {
          d.fleetStore.applyMachineLabels(p.worker_id, p.labels ?? []);
        } else if (p.kind === 'person' && p.person) {
          d.people.apply(p.person);
        } else if (p.kind === 'observed_adopt' && p.observed_adopt) {
          d.handoffStore.applyAdoptUpdate(p.observed_adopt);
        } else if (p.kind === 'machine_groups') {
          d.fleetStore.applyMachineGroups(p.machine_groups ?? []);
        } else if (p.kind === 'chat_scope' && p.chat_scope) {
          d.agentChat.applyScope(p.chat_scope);
        } else if (p.kind === 'policy_proposal' && p.policy_proposal) {
          d.controlStore.applyProposal(p.policy_proposal);
        } else if (p.kind === 'question' && p.question) {
          const prev = d.questionsStore.question(p.question.id);
          d.questionsStore.apply(p.question);
          if (isPending(p.question) && (!prev || !isPending(prev) || p.question.ask_count > prev.ask_count)) {
            d.notifications.notifyQuestionArrival(p.question);
          }
        } else if (p.kind === 'worker_deleted' && p.deleted_id) {
          d.fleetStore.removeWorker(p.deleted_id);
        } else if (p.kind === 'project' && p.project) {
          d.fleetStore.upsertProject(p.project);
        } else if (p.kind === 'project_deleted' && p.deleted_id) {
          d.fleetStore.removeProject(p.deleted_id);
        } else if (p.kind === 'repo' && p.repo) {
          d.fleetStore.upsertRepo(p.repo);
        } else if (p.kind === 'repo_deleted' && p.deleted_id) {
          d.fleetStore.removeRepo(p.deleted_id);
        } else if (p.kind === 'issue' && p.issue) {
          d.issueStore.upsert(p.issue);
        } else if (p.kind === 'issue_deleted' && p.deleted_id) {
          d.issueStore.remove(p.deleted_id);
        } else if (p.kind === 'issue_edge' && p.issue_edge) {
          d.issueStore.upsertEdge(p.issue_edge);
        } else if (p.kind === 'issue_edge_deleted' && p.issue_edge) {
          d.issueStore.dropEdge(p.issue_edge.issue_id, p.issue_edge.blocked_by_id);
        }
        break;
      }
      case 'chat.delta': {
        const p = env.payload as { session_id: string; delta: string };
        d.orchestratorStore.onChatDelta(p.session_id, p.delta);
        break;
      }
      case 'chat.tool': {
        d.orchestratorStore.onChatTool(env.payload as ChatToolCard);
        break;
      }
      case 'chat.done': {
        const p = env.payload as { session_id: string };
        void d.orchestratorStore.onChatDone(p.session_id);
        break;
      }
      case 'chat.error': {
        const p = env.payload as { session_id: string; error: string };
        d.orchestratorStore.onChatError(p.session_id, p.error);
        break;
      }
      case CHAT_PROTOCOL.wsEvent: {
        d.agentChat.onEvent(env.payload as AgentChatEvent);
        break;
      }
      case 'observed.events': {
        d.observed.onEvents(env.payload as ObservedEventsPush);
        break;
      }
      case 'usage.update': {
        const p = env.payload as UsageSummary;
        if (p) d.fleetStore.setUsage(p);
        break;
      }
      case 'notification': {
        d.notifications.showHubNotification(env.payload as HubNotification);
        break;
      }
      case 'update.status': {
        d.updates.apply(env.payload as UpdateStatus);
        break;
      }
      case 'agent_update.status': {
        d.agentUpdates.apply(env.payload as AgentUpdateFleetStatus);
        break;
      }
      case 'agent_install.status': {
        const st = env.payload as AgentInstallStatus | undefined;
        if (!st) break;
        for (const fn of this.agentInstallListeners) fn(st);
        break;
      }
      case 'agent.login.event': {
        const ev = env.payload as AgentLoginEvent | undefined;
        if (!ev) break;
        for (const fn of this.agentLoginListeners) fn(ev);
        break;
      }
    }
  }

  private handleBinaryFrame(raw: Uint8Array): void {
    if (raw.byteLength < FRAME_HEADER_SIZE) return;
    const frameType = raw[0];
    if (
      frameType !== FRAME_PTY_SNAPSHOT &&
      frameType !== FRAME_PTY_DATA &&
      frameType !== FRAME_PTY_SNAPSHOT_LINES
    ) {
      return;
    }

    const idSlice = raw.subarray(1, FRAME_HEADER_SIZE);
    let end = idSlice.length;
    while (end > 0 && idSlice[end - 1] === 0) end--;
    const taskId = this.decoder.decode(idSlice.subarray(0, end));
    const data = raw.subarray(FRAME_HEADER_SIZE);

    const listeners = this.ptyListeners.get(taskId);
    if (!listeners) return;
    const ev: PtyFrameEvent =
      frameType === FRAME_PTY_SNAPSHOT_LINES
        ? decodeSnapshotLines(taskId, data)
        : { frameType, taskId, data };
    for (const fn of listeners) fn(ev);
  }

  subscribePty(taskId: string, listener: PtyListener): () => void {
    let set = this.ptyListeners.get(taskId);
    const isFirst = !set || set.size === 0;
    if (!set) {
      set = new Set<PtyListener>();
      this.ptyListeners.set(taskId, set);
    }
    set.add(listener);

    if (isFirst) {
      this.sendJSON('pty.subscribe', { task_id: taskId });
    }

    return () => {
      const current = this.ptyListeners.get(taskId);
      if (!current) return;
      current.delete(listener);
      if (current.size === 0) {
        this.ptyListeners.delete(taskId);
        this.sendJSON('pty.unsubscribe', { task_id: taskId });
      }
    };
  }

  sendPtyStdin(taskId: string, input: string): void {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return;
    const idBytes = this.encoder.encode(taskId);
    if (idBytes.byteLength === 0 || idBytes.byteLength > FRAME_TASK_ID_SIZE) return;
    const dataBytes = this.encoder.encode(input);
    const frame = new Uint8Array(FRAME_HEADER_SIZE + dataBytes.byteLength);
    frame[0] = FRAME_PTY_STDIN;
    frame.set(idBytes, 1);
    frame.set(dataBytes, FRAME_HEADER_SIZE);
    this.ws.send(frame.buffer);
  }

  sendPtyResize(taskId: string, cols: number, rows: number): void {
    this.sendJSON('pty.resize', { task_id: taskId, cols, rows });
  }

  /** Machines' progress installing agent CLIs (the Add Agent wizard). */
  onAgentInstallStatus(listener: (st: AgentInstallStatus) => void): () => void {
    this.agentInstallListeners.add(listener);
    return () => {
      this.agentInstallListeners.delete(listener);
    };
  }

  onAgentLoginEvent(listener: AgentLoginListener): () => void {
    this.agentLoginListeners.add(listener);
    return () => {
      this.agentLoginListeners.delete(listener);
    };
  }

  startAgentLogin(req: AgentLoginStart): boolean {
    return this.sendJSON('agent.login.start', req);
  }

  submitAgentLoginCode(req: AgentLoginCode): boolean {
    return this.sendJSON('agent.login.code', req);
  }

  cancelAgentLogin(req: AgentLoginCancel): boolean {
    return this.sendJSON('agent.login.cancel', req);
  }

  submitAgentLoginCallback(req: AgentLoginCallback): boolean {
    return this.sendJSON('agent.login.callback', req);
  }

  get isOpen(): boolean {
    return !!this.ws && this.ws.readyState === WebSocket.OPEN;
  }

  sendChatMessage(sessionId: string, content: string): boolean {
    if (!this.isOpen) {
      this.deps.orchestratorStore.rejectSend();
      return false;
    }
    this.deps.orchestratorStore.beginSend(sessionId, content);
    if (!this.sendJSON('chat.send', { session_id: sessionId, content })) {
      this.deps.orchestratorStore.abortSend(sessionId);
      return false;
    }
    return true;
  }

  private reportPresence(): void {
    if (typeof document === 'undefined') return;
    const send = () =>
      this.sendFrame('presence', { visible: !document.hidden, focused: document.hasFocus() });
    if (!this.presenceCleanup) {
      document.addEventListener('visibilitychange', send);
      window.addEventListener('focus', send);
      window.addEventListener('blur', send);
      this.presenceCleanup = () => {
        document.removeEventListener('visibilitychange', send);
        window.removeEventListener('focus', send);
        window.removeEventListener('blur', send);
      };
    }
    send();
  }

  sendFrame(type: string, payload: unknown): boolean {
    return this.sendJSON(type, payload);
  }

  private sendJSON(type: string, payload: unknown): boolean {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return false;
    const env: Envelope = {
      type,
      ts: new Date().toISOString(),
      payload,
    };
    try {
      this.ws.send(JSON.stringify(env));
      return true;
    } catch {
      return false;
    }
  }
}

/** Reads a snapshot with line numbers (0x04) as a snapshot event that carries them. */
export function decodeSnapshotLines(taskId: string, payload: Uint8Array): PtyFrameEvent {
  if (payload.byteLength < FRAME_SNAPSHOT_LINES_SIZE) {
    return { frameType: FRAME_PTY_SNAPSHOT, taskId, data: payload };
  }
  const view = new DataView(payload.buffer, payload.byteOffset, FRAME_SNAPSHOT_LINES_SIZE);
  return {
    frameType: FRAME_PTY_SNAPSHOT,
    taskId,
    data: payload.subarray(FRAME_SNAPSHOT_LINES_SIZE),
    startLine: Number(view.getBigUint64(0)),
    firstLine: Number(view.getBigUint64(8)),
  };
}
