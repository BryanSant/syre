import type { MachineGroup } from '../../shared/machines/machine-target';
import type { AgentPins } from './agent-update.models';
import type { Device } from './device.models';
import type { LoadCause, LoadLevel, SessionActivity, SessionStall, WorkerLoad } from './activity.models';
import type { RecoveryPolicy, RoutingPolicy } from './autopilot-policy.models';
import type { ApprovalMode, ChatStatus, ChatTitleSource, ErrorKind } from './agent-chat.models';
import { Cause, FleetPause } from './control.models';
import type { DeliveryMode, MergeStyle, Review } from './review.models';
import type { BlobCollection, RegistryCounts } from '../../features/registry/registry.models';

export type PermissionMode = 'full_access' | 'sandboxed';

/** What a fleet.update carries (Go protocol.FleetKind). */
export type FleetKind =
  | 'worker'
  | 'worker_deleted'
  | 'task'
  | 'event'
  | 'audit'
  | 'agent_accounts'
  | 'subscriptions'
  | 'agent_profiles'
  | 'chat_session'
  | 'chat_session_deleted'
  | 'project'
  | 'project_deleted'
  | 'repo'
  | 'repo_deleted'
  | 'issue'
  | 'issue_deleted'
  | 'issue_edge'
  | 'issue_edge_deleted'
  | 'fleet_event'
  | 'hold'
  | 'request'
  | 'pause'
  | 'override'
  | 'veto'
  | 'question'
  | 'activity'
  | 'review'
  | 'observed_adopt'
  | 'device'
  | 'device_revoked'
  | 'shell_reminder'
  | 'autopilot'
  | 'directive'
  | 'policy_proposal'
  | 'machine_labels'
  | 'machine_groups'
  | 'chat_scope'
  | 'issue_scope'
  | 'person'
  | 'stall'
  | 'stall_deleted'
  | 'pipeline_run'
  | 'deploy'
  | 'environment'
  | 'release'
  | 'incident'
  | 'runbook'
  | 'maintenance'
  | 'deploy_head'
  | 'alert_source'
  | 'registry_push'
  | 'turn_snapshot'
  | 'review_round'
  | 'review_comment'
  | 'review_guide'
  | 'epic_merge'
  | 'epic_sync'
  | 'epic_final';

/** Whether a machine's syred is connected to the hub (Go store.WorkerStatus). */
export type WorkerStatus = 'online' | 'offline';
/** How a task started (protocol.TaskOrigin* in Go). */
export type TaskOrigin = 'orchestrator' | 'direct' | 'scratch' | 'external';

/** What the Orchestrator's set_policy may do (setting orchestrator_policy_writes). */
export type OrchestratorPolicyWrites = 'tighten' | 'confirm' | 'none';

export type SessionKind = 'chat' | 'terminal';

/** A task's session kind: an agent chat, a terminal, or an epic's delivery (consolidation) run. */
export type TaskSessionKind = SessionKind | 'delivery';

/** What a task event records (worker telemetry, and the hub's control, command and migration notes). */
export type TaskEventKind =
  | 'milestone'
  | 'tool_call'
  | 'file_edit'
  | 'control'
  | 'error'
  | 'exit'
  | 'waiting_input'
  | 'summary'
  | 'command'
  | 'migration';

export type TaskStatus =
  | 'queued'
  | 'assigned'
  | 'running'
  | 'idle'
  | 'waiting_input'
  | 'suspended'
  | 'completed'
  | 'failed'
  | 'canceled';

export interface ListeningPort {
  port: number;
  process?: string;
  address?: string;
}

export interface WorkerMetrics {
  cpu_percent: number;
  mem_used_mb: number;
  mem_total_mb: number;
  loadavg: number;
  swap_used_mb?: number;
  swap_total_mb?: number;
  /** Live root-volume disk space from the heartbeat (0 when unknown). */
  disk_free_gb?: number;
  disk_total_gb?: number;
  /** Root-volume space Syre's own files take (state dir, work roots' .syre trees), from a
   * background walk; absent until the first walk ends. */
  syre_disk_mb?: number;
  /** The last walk ran out of its budget: syre_disk_mb is a lower bound. */
  syre_disk_partial?: boolean;
  /** GPU utilization 0-100 where the platform reports it. */
  gpu_percent?: number;
  /** The machine's processes split by who runs them (latest sample). */
  load?: MachineLoad;
  /** Chats whose engine is open on the machine (from its heartbeat). */
  open_chats?: string[];
}

/** Resource dominating a session's load score (SessionLoadCause in Go). */
export type SessionLoadCause = 'cpu' | 'mem';

/** One session's processes (WorkerMetrics.load.sessions). CPU is 100 per core. */
export interface SessionLoad {
  task_id?: string;
  chat_id?: string;
  external_id?: string;
  cpu_percent: number;
  rss_mb: number;
  peak_rss_mb: number;
  procs: number;
  orphans?: number;
  /** Hub-smoothed 0..1 share of the machine's CPU and memory. */
  score?: number;
  /** The resource dominating score. */
  cause?: SessionLoadCause;
}

export interface ProcessLoad {
  pid: number;
  name: string;
  cpu_percent: number;
  rss_mb: number;
  started_at?: string;
}

export interface MachineLoad {
  at: string;
  sessions?: SessionLoad[];
  agent_cpu_percent: number;
  other_cpu_percent: number;
  agent_rss_mb: number;
  other_rss_mb: number;
  top_other?: ProcessLoad[];
  unreported?: number;
  user_idle_s?: number;
  user_idle_source?: IdleSource;
}

/** One minute or hour of a load series (GET /api/metrics). */
export interface MetricPoint {
  subject: string;
  t: string;
  n: number;
  cpu_avg: number;
  cpu_max: number;
  rss_avg_mb: number;
  rss_max_mb: number;
  procs_max: number;
}

export interface MetricSeries {
  subject: string;
  period: number;
  points: MetricPoint[];
}

export interface ProcessKillResult {
  name?: string;
  killed: boolean;
  forced?: boolean;
  error?: string;
}

/** GET /api/workers/{id}/ports: listening ports, fetched on demand (lsof / ss on the machine). */
export interface WorkerPorts {
  worker_id: string;
  ports: ListeningPort[];
  collected_at: string;
  /** False when the machine did not answer and this is the last list it sent. */
  fresh: boolean;
}

/** Why a machine's syred stopped, as it recorded it (running.Failure). */
export interface DaemonFailure {
  at: string;
  pid?: number;
  /** Exit status: 78 for a refusal, absent when unknown (it crashed or was killed). */
  code?: number;
  refused?: boolean;
  reason: string;
  remedy?: string;
  log?: string;
  log_tail?: string[];
}

/** What `syred status --json` reported on the machine (running.Report). */
export interface DaemonReport {
  instance?: string;
  installed: boolean;
  running: boolean;
  pid?: number;
  state?: string;
  log?: string;
  failure?: DaemonFailure;
}

/**
 * GET /api/workers/{id}/daemon: why a machine's syred is not running, as the hub could
 * learn it on demand (it asks the machines it starts; says when it cannot ask).
 */
export interface MachineDaemonStatus {
  worker_id: string;
  /** How the hub asked: local, ssh or guest; absent when it did not ask. */
  via?: string;
  report?: DaemonReport;
  cannot_ask?: string;
  summary: string;
  at: string;
}

export interface TerminalShell {
  id: string;
  label: string;
  path?: string;
}

export interface ReportedCheckout {
  path: string;
  remote_url: string;
  branch?: string;
  head?: string;
  last_fetch?: string;
  suggested_name?: string;
  summary?: string;
}

/** Who made a GPU (Go protocol.GPUVendor). */
export type GPUVendor = 'nvidia' | 'amd' | 'intel' | 'apple';

/** How a Windows syred was started (Go protocol.StartMode). */
export type StartMode = 'service' | 'background_task' | 'user_session';

/** How a machine's user idle time was read (Go protocol.IdleSource). */
export type IdleSource = 'hid' | 'last_input' | 'logind';

/** The kind of disk a machine's root volume is on (Go protocol.StorageType). */
export type StorageType = 'nvme' | 'ssd' | 'hdd' | 'unknown';

/** What a machine runs on (Go protocol.Virtualization). */
export type Virtualization = 'bare_metal' | 'wsl' | 'container' | 'mac_container' | 'vm';

/** A container runtime on a machine (protocol.ContainerRuntime). */
export interface ContainerRuntime {
  name: string;
  path: string;
  version?: string;
  rootless?: boolean;
}

/** A home folder holding git repos (protocol.HomeFolder). */
export interface HomeFolder {
  path: string;
  repos: number;
}

export interface MachineFacts {
  /**
   * The machine's evidence of which agents its person uses: per agent, the days in the
   * last 30 on which a session of its own was written, and how many sessions.
   */
  agent_use?: { agent: string; days: string[]; sessions: number }[];
  gpus?: MachineGPU[];
  os_name?: string;
  os_version?: string;
  kernel_version?: string;
  cpu_model?: string;
  cpu_cores: number;
  ram_total_mb: number;
  swap_total_mb: number;
  swap_used_mb: number;
  storage_type?: StorageType;
  disk_total_gb: number;
  disk_free_gb: number;
  tmp_is_tmpfs: boolean;
  is_wsl: boolean;
  is_container: boolean;
  is_mac_container: boolean;
  is_vm: boolean;
  virtualization?: Virtualization;
  /** Guardrails (docs/design/guardrails.md). */
  is_desktop?: boolean;
  survival_reserve_mb?: number;
  /** Effective mode: passthrough | adaptive | adaptive_strict | hermetic_container. */
  guardrail_mode?: string;
  /** auto | config | hub */
  guardrail_mode_source?: string;
  guardrail_base_mode?: string;
  /** systemd-scope | process-group | job-object */
  guardrail_mechanism?: string;
  tools?: Record<string, string>;
  auth_ready?: Record<string, boolean>;
  /** Supported terminal shells detected on this machine. */
  shells?: TerminalShell[];
  /** Local git checkouts discovered on this machine. */
  checkouts?: ReportedCheckout[];
  /** Locally probed workspace root candidates under $HOME (e.g. "Projects", "src"). */
  workspace_roots?: { path: string; repos: number }[];
  /** Resolved managed issue workdir root on this machine (e.g. "/home/user/src"). */
  workdir_root?: string;
  /**
   * Windows: how syred was started. 'background_task' (an S4U task: starts at boot,
   * runs whether or not anyone is signed in), 'service', or 'user_session' (a logon task:
   * only runs while the user is signed in).
   */
  start_mode?: StartMode;
  collected_at: string;
  /** The Linux distribution (os-release ID and ID_LIKE). */
  os_id?: string;
  os_like?: string[];
  /** RAM the machine policy reserves (the guardrails trip at the floor plus it). */
  policy_reserve_mb?: number;
  /** The image (or Containerfile) of hermetic container sessions of projects that name none. */
  container_image?: string;
  containerfile?: string;
  /** Guest runtimes it can run ("wsl", "docker", "podman", ...). */
  guest_runtimes?: string[];
  /** Proof backends it can prove runbooks on. */
  proof_backends?: string[];
  default_wsl_distro?: string;
  /** Container runtimes it has (docker, podman, ...). */
  container_runtimes?: ContainerRuntime[];
  /** Home folders that hold git repos, with how many. */
  home_folders?: HomeFolder[];
}

export interface Worker {
  id: string;
  /** Short user-facing ID (shown in the UI); `id` (UUIDv7) keys all state. */
  sid: string;
  name: string;
  host_group: string;
  os: string;
  arch: string;
  isolation: 'host' | 'container' | 'vm';
  permission_mode: PermissionMode;
  agents: string[];
  tags: Record<string, string>;
  status: WorkerStatus;
  active_tasks: number;
  last_seen_at: string;
  /** Host Keep Awake state; absent until the worker reports it or one is requested. */
  wake_lock?: WorkerWakeLock;
  metrics?: WorkerMetrics;
  facts?: MachineFacts;
  /** syred build version from worker.hello; empty when unknown. */
  version?: string;
  /** How the hub (re)starts this machine's syred; absent when it was started by hand. */
  launch?: WorkerLaunch;
  /** SSH target the hub installs/starts syred through (launch 'ssh'). */
  ssh_target?: string;
  /** A guest's host machine (launch 'guest'); absent when the hub's own machine hosts it. */
  parent_worker_id?: string;
  guest_kind?: GuestKind;
  /** The guest's name on its host (WSL distro, container, VM). */
  guest_target?: string;
  /**
   * How the machine reaches the hub: 'ssh' (the hub attaches over SSH with its own key),
   * 'local' (the hub's own machine, over syred's socket) or 'outbound' (syred dials
   * the hub with its machine credential).
   */
  transport: WorkerTransport;
  /** Last start attempt by the hub; absent once the daemon is connected. */
  launch_state?: WorkerLaunchState;
  launch_error?: string;
  launch_at?: string;
  /** Outage of a hub-started daemon the hub cannot attach to; absent while connected. */
  restart?: WorkerRestart;
  /** Drained: the machine accepts no new work and finishes what it runs. */
  drained: boolean;
  drained_at?: string;
  /** Operator's preferred default terminal shell ID for this machine ('' = automatic). */
  default_shell?: string;
  /** Windows: configure supported agent CLIs to use Git Bash for their shell tool (default true). */
  agents_use_git_bash: boolean;
  /** Smoothed load score; absent while offline or before the first heartbeat. */
  load?: WorkerLoad;
  /** The machine's outbound spool as it last reported it; absent before the first report. */
  spool?: WorkerSpool;
  /** The hub just woke from sleep and waits for this machine to re-attach. */
  reconnecting_after_sleep?: boolean;
  /** The connected machine's clock minus the hub's in ms (positive: fast); absent while not connected. */
  clock_skew_ms?: number;
  /** Set while the clock is more than 30 s off the hub's. */
  clock_skew_warn?: boolean;
  /** Why the machine's policy refuses new work now; absent when it takes work (SYR-V4RER). */
  policy_refusing?: { rule: string; message: string };
  /** The user's operator labels ("Work", "Gaming hardware"), kept on the hub (SYR-FJA2T). */
  labels?: string[];
  /** The machine policy the user set; absent when none. */
  policy?: MachinePolicy;
  /** Estimated room for new work (online machines). */
  headroom?: WorkerHeadroom;
  /** CPU, memory and disk meters with the admission limits (online machines; Go MachineMeters). */
  meters?: MachineMeters;
  /** Deterministic admission state (accepting, pacing, holding, cooling_down, full, paused). */
  admission?: WorkerAdmission;
  /** Resolved Syre Share & Boost-when-away state. */
  share?: ShareResolution;
}

/** A session's RAM in a machine's headroom (capacity.Session). */
export interface HeadroomSession {
  subject: string;
  work_key?: string;
  rss_mb: number;
  expected_peak_mb?: number;
}

export interface WorkerHeadroom {
  ram_mb: number;
  cpu?: number;
  disk_headroom_gb?: number;
  disk_free_gb?: number;
  disk_total_gb?: number;
  total_ram_mb?: number;
  cpus?: number;
  avail_ram_mb: number;
  survival_reserve_mb: number;
  policy_reserve_mb?: number;
  expected_growth_mb?: number;
  weight: number;
  shed_cooldown_until?: string;
  /** The machine's sessions with their RAM. */
  sessions?: HeadroomSession[];
}

/** How much of a meter is known (Go MeterState). */
export type MeterState = 'ok' | 'unsplit' | 'no_data';

/** The unit of a meter's amounts (Go MeterUnit). */
export type MeterUnit = 'threads' | 'mb';

/** The admission rule that sets a meter's limit (Go MeterRule). */
export type MeterRule =
  | 'hold_band'
  | 'launch_reserve'
  | 'max_loadavg'
  | 'reserve_cpu'
  | 'min_free_ram'
  | 'disk_reserve';

/**
 * One resource's meter, computed by the hub from the admission gate's own inputs
 * (Go ResourceMeter). agents + other is the usage; limit is the usage at which new
 * automatic work waits (absent: no rule limits this resource); room is how much more
 * usage new work has before it waits.
 */
export interface ResourceMeter {
  state: MeterState;
  unit: MeterUnit;
  total: number;
  agents: number;
  other: number;
  agents_partial?: boolean;
  held_back: number;
  limit?: number;
  rule?: MeterRule;
  room: number;
  full?: boolean;
}

/** A machine's three meters (Go MachineMeters). */
export interface MachineMeters {
  cpu: ResourceMeter;
  memory: ResourceMeter;
  disk: ResourceMeter;
}

export type AdmissionState = 'accepting' | 'pacing' | 'holding' | 'cooling_down' | 'full' | 'paused' | 'offline';

export interface WorkerAdmission {
  state: AdmissionState;
  reason?: string;
  next_admit_at?: string;
  cooldown_until?: string;
}

/** The fleet's load on the machines' spectrum (FleetCapacity.load; Go FleetLoad). */
export interface FleetLoad {
  score: number;
  level: LoadLevel;
  cause?: LoadCause;
}

export interface ShareResolution {
  share_pct: number;
  effective_share_pct: number;
  boost_when_away: boolean;
  boost_active: boolean;
  away_share_pct: number;
  away_after_s: number;
  user_idle_s: number;
}

export interface ProviderQuotaSummary {
  agent: string;
  accounts_total: number;
  accounts_available: number;
  accounts_exhausted: number;
  min_remaining_pct: number;
  max_remaining_pct: number;
  next_reset_at?: string;
}

export interface NodeCapacitySummary {
  worker_id: string;
  worker_name: string;
  status: WorkerStatus;
  active: number;
  load?: WorkerLoad;
  admission_state: AdmissionState;
  admission_reason?: string;
  ram_total_mb: number;
  ram_used_mb: number;
  ram_syre_mb: number;
  ram_reserved_mb: number;
  ram_headroom_mb: number;
  cpu_cores: number;
  cpu_free_cores?: number;
  share?: ShareResolution;
}

/** What limits the fleet's capacity right now (CapacityBottleneck in Go). */
export type CapacityBottleneck =
  | 'none'
  | 'offline'
  | 'paused'
  | 'concurrency_cap'
  | 'cooldown'
  | 'pacing'
  | 'provider_quota'
  | 'cpu'
  | 'ram'
  | 'disk';

export interface FleetCapacity {
  active_sessions: number;
  load?: FleetLoad;
  accepting: boolean;
  ram_total_mb: number;
  ram_used_mb: number;
  ram_syre_mb: number;
  ram_reserved_mb: number;
  ram_allocatable_free_mb: number;
  cpu_total_cores: number;
  cpu_used_cores: number;
  cpu_free_cores: number;
  machine_states: Partial<Record<AdmissionState, number>>;
  providers?: ProviderQuotaSummary[];
  bottleneck: CapacityBottleneck;
  bottleneck_summary?: string;
  nodes?: NodeCapacitySummary[];
}

/**
 * A machine's role: dedicated runs any work; interactive holds automatic work while someone
 * uses it and takes no deploys unless allowed; serving takes deploys only (no agent sessions,
 * no pipeline runs); control_only runs none.
 */
export type MachineRole = 'dedicated' | 'interactive' | 'serving' | 'control_only';

/** A work class a machine policy allows (protocol.Work*). */
export type WorkClass = 'chat' | 'task' | 'issue' | 'pipeline' | 'deploy';

/**
 * How the hub admits automatic work on a machine (internal/protocol AdmissionMode):
 * measured also holds it for RAM headroom, load and the launch pace; limits only by the
 * policy's own limits, the disk floor and a shed's cooldown.
 */
export type AdmissionMode = 'measured' | 'limits';

/** The user's rules for what work a machine takes (internal/protocol MachinePolicy). */
export interface MachinePolicy {
  role?: MachineRole | '';
  max_sessions?: number;
  max_loadavg?: number;
  reserve_cpu?: number;
  min_free_ram_mb?: number;
  reserve_ram_mb?: number;
  quiet_hours?: { start: string; end: string; days?: string[] }[];
  time_zone?: string;
  /** Empty: the role's defaults (roleWork in features/policy/machine-policy.ts). */
  allowed_work?: WorkClass[];
  share_pct?: number;
  boost_when_away?: boolean;
  away_share_pct?: number;
  away_after_s?: number;
  /** How the hub admits automatic work beyond the limits above (absent: measured). */
  admission?: AdmissionMode;
  /** Per-machine workspace root overrides for Auto-mode sandbox guard (SYR-QMZXW). */
  workspace_roots?: string[];
  /** Agents pinned on this machine, replacing the fleet-wide pin of each. */
  agent_update_pin?: AgentPins;
}

/** One graphics processor (machine facts). */
export interface MachineGPU {
  vendor: GPUVendor;
  model?: string;
  vram_mb?: number;
  unified?: boolean;
  integrated?: boolean;
  cores?: number;
}

/**
 * syred keeps everything that matters for the hub on disk until the hub applied it
 * (docs/design/spool.md): its size, oldest unsent record and the replay after an outage.
 */
export interface WorkerSpool {
  bytes: number;
  budget_bytes: number;
  /** Records not yet acknowledged by the hub. */
  records: number;
  oldest_unsent_at?: string;
  last_seq: number;
  acked_seq: number;
  replaying?: boolean;
  replay_sent?: number;
  replay_total?: number;
  /** Over budget after compaction: vitals and activity are no longer kept. */
  full?: boolean;
  full_reason?: string;
  dropped?: number;
  error?: string;
}

/** How the hub (re)starts a machine's syred (store.Launch* in Go; absent when started by hand). */
export type WorkerLaunch = 'local' | 'ssh' | 'guest';
/** A guest machine's runtime (guest.Kind in Go). */
export type GuestKind = 'wsl' | 'docker' | 'podman' | 'apple-container' | 'lima' | 'orbstack' | 'podman-machine';
export type WorkerTransport = 'ssh' | 'local' | 'outbound';
export type WorkerLaunchState = 'starting' | 'failed';

/**
 * The hub cannot attach to a daemon it starts: 'unreachable' (ssh cannot reach the host;
 * the hub keeps re-dialing) or 'down' (the host answers, syred is not running; the hub
 * restarts it with backoff).
 */
export interface WorkerRestart {
  state: 'unreachable' | 'down' | 'in_use';
  /** Restarts so far in this outage. */
  attempt?: number;
  /** Earliest next restart. */
  next_at?: string;
  /** Last attach error. */
  error?: string;
  since: string;
}

/** The hub's own machine, as GET /api/setup reports it. */
export interface LocalHostInfo {
  hostname: string;
  syred_path?: string;
  syred_found: boolean;
  /** How to make syred available when it was not found. */
  fix?: string;
  /** Identity of the local daemon (running, or the one `syred install` will start). */
  worker_id?: string;
  worker_sid?: string;
  /** A syred on this machine is connected: adding it only attaches. */
  connected: boolean;
  /** The hub already starts this machine's syred. */
  added: boolean;
  launch_state?: WorkerLaunchState;
  launch_error?: string;
  /** `syred id` failed. */
  error?: string;
}

export interface LocalWSLInfo {
  distro: string;
  added: boolean;
  connected: boolean;
  worker_id?: string;
  worker_sid?: string;
}

export interface SetupStatus {
  /** First run: no machines and the Add Machine dialog was never completed or dismissed. */
  needs_setup: boolean;
  local: LocalHostInfo;
  /** Local Windows user's default WSL distribution (Tier 0 Registry discovery). */
  local_wsl_default?: LocalWSLInfo;
}

/** Whether a guest is running (Go protocol.GuestState). */
export type GuestState = 'running' | 'stopped' | 'unknown';

/** How a bootstrap stage went (Go protocol.StageStatus). */
export type StageStatus = 'running' | 'ok' | 'skipped' | 'error';

export interface DiscoveredGuest {
  kind: string;
  target: string;
  label: string;
  os: string;
  arch?: string;
  state: GuestState;
  is_default?: boolean;
  is_container?: boolean;
  is_dev_container?: boolean;
  added?: boolean;
  connected?: boolean;
  worker_id?: string;
  worker_sid?: string;
}

export interface HostGuestDiscovery {
  host_worker_id?: string;
  host_sid?: string;
  host_name: string;
  is_local?: boolean;
  default_wsl_distro?: string;
  runtimes?: string[];
  guests: DiscoveredGuest[];
  error?: string;
}

export interface GuestBootstrapRequest {
  host_worker_id?: string;
  kind: string;
  target: string;
  user?: string;
  name?: string;
  sandbox?: boolean;
  enable_mock?: boolean;
}

export interface GuestBootstrapResult {
  ok: boolean;
  worker_id?: string;
  worker_sid?: string;
  name?: string;
  kind?: string;
  target?: string;
  os?: string;
  arch?: string;
  service_mode?: string;
  hooks_installed?: boolean;
  error?: string;
}

/** POST /api/machines/join-codes: a short-lived code for `syred join` (SYR-RK9YD). */
export interface JoinCode {
  id: string;
  code: string;
  expires_at: string;
  hub_url: string;
  command: string;
}

/** GET /api/machines/join-codes/{id}. */
export interface JoinCodeStatus {
  id: string;
  status: 'pending' | 'used' | 'expired';
  expires_at: string;
  used_at?: string;
  worker_id?: string;
  worker_sid?: string;
  worker_name?: string;
}

/** How a machine credential reached its machine (MachineCred* in Go). */
export type MachineCredentialSource = 'join' | 'rotate' | 'git';

export interface MachineCredential {
  id: string;
  sid: string;
  worker_id: string;
  source: MachineCredentialSource;
  created_at: string;
  last_used_at?: string;
  revoked_at?: string;
  revoked_reason?: string;
}

/** GET /api/workers/{id}/credential. */
export interface MachineCredentialInfo {
  worker_id: string;
  launch?: string;
  active: MachineCredential[];
  revoked: number;
}

export interface CredentialRotation {
  worker_id: string;
  worker_sid?: string;
  name: string;
  action: 'revoked' | 'failed';
  needs_join?: boolean;
  error?: string;
}

/** POST /api/machines/credentials/rotate. */
export interface RotationResponse {
  results: CredentialRotation[];
  needs_join: number;
  failed: number;
}

export interface AddLocalWorkerResult {
  worker_id: string;
  worker_sid?: string;
  state: 'connected' | 'starting';
}

/** Per-host wake lock (caffeinate / systemd-inhibit / SetThreadExecutionState). */
export interface WorkerWakeLock {
  /** Hub-side wish for this host; absent when nobody asked. */
  desired?: boolean;
  active: boolean;
  method?: string;
  error?: string;
  reason?: string;
  since?: string;
}

export interface WakeLockDesire {
  enabled: boolean;
  reason?: string;
}

export interface WakeLockStatus {
  fleet: WakeLockDesire | null;
  workers: Array<Partial<WorkerWakeLock> & { worker_id: string; online: boolean }>;
}

export interface GitSummary {
  base_sha?: string;
  head_sha?: string;
  commits?: string[];
  diff_stat?: string;
  dirty_files?: string[];
}

export interface AutonomyPolicy {
  retry_limit?: number;
  cross_review?: boolean;
  escalate_on_blocker?: boolean;
  expand_scope?: boolean;
  optimistic_chaining?: boolean;
  approval_mode?: string;
  question_autonomy?: 'manual' | 'auto_override' | 'full_autopilot' | '';
}

export interface Project {
  id: string;
  /** Short user-facing ID (shown in the UI); `id` (UUIDv7) keys all state. */
  sid: string;
  name: string;
  is_default: boolean;
  /** The project's current goal as the orchestrator states it (set_narration). */
  headline?: string;
  headline_at?: string;
  autonomy?: AutonomyPolicy;
  autopilot: boolean;
  autopilot_paused: boolean;
  delivery_mode?: DeliveryMode;
  merge_style?: MergeStyle;
  /** At most this many of the project's tasks and issue runs at once (0/absent = no cap; SYR-WZGZ6). */
  max_concurrent?: number;
  /** hermetic_container (SYR-4HJ5Q): sessions run in this image, or one built from this Containerfile in the repo. */
  container_image?: string;
  containerfile?: string;
  /** Branch-name template for this project's work ('' = the fleet's; SYR-3XZER). */
  branch_template?: string;
  created_at: string;
  /** Overrides of the fleet's dispatch unit, epic affinity, routing and recovery ('' / absent: inherit). */
  dispatch_unit?: string;
  epic_affinity?: boolean;
  routing_policy?: RoutingPolicy;
  recovery_policy?: RecoveryPolicy;
}

/** What a repo is known by (store.RepoIdentity). */
export type RepoIdentity = 'remote' | 'hosted';

/** Where a hosted repo's mirror is (githost.MirrorState). */
export type MirrorState = 'pending' | 'synced' | 'failed';

/** A hosted repo's mirror on a machine (githost.MirrorView; docs/design/githost.md). */
export interface RepoMirror {
  machine_id: string;
  /** The machine's name ("" when the fleet no longer has it). */
  machine?: string;
  state: MirrorState;
  /** The bare copy on the machine (<syred state>/mirrors/<project sid>/<repo sid>.git). */
  path?: string;
  error?: string;
  /** When the hub last asked it to catch up: a pending or failed mirror lags since then. */
  requested_at?: string;
  /** When it last confirmed a sync. */
  synced_at?: string;
}

/** A machine's checkout of a repo (MachineCheckout in Go). */
export interface MachineCheckout {
  worker_id: string;
  worker_sid?: string;
  worker_name: string;
  status: WorkerStatus;
  path: string;
  branch?: string;
  head?: string;
  last_fetch?: string;
}

export interface Repo {
  id: string;
  /** Short user-facing ID (shown in the UI); `id` (UUIDv7) keys all state. */
  sid: string;
  /** All project IDs linked to this repo (many-to-many). */
  project_ids: string[];
  name: string;
  /**
   * What the repo is known by: its remote URL, or the hub that hosts it ('hosted': no
   * remote_url; machines get the hub's URL when work is dispatched).
   */
  identity: RepoIdentity;
  remote_url: string;
  /** A hosted repo's URL on the hub (git clone it with `syre git-credential`). */
  clone_url?: string;
  /** A hosted repo's SSH URL, when the hub serves git over SSH ([git] ssh_listen). */
  ssh_url?: string;
  /** A hosted repo's mirror on a machine (absent: none). */
  mirror?: RepoMirror;
  default_branch?: string;
  /**
   * The repo's pipeline stored in Syre (the .syre/pipeline.toml format), for a repo that
   * cannot carry the file. Absent: the repo's own file, if any.
   */
  pipeline?: string;
  delivery_mode?: DeliveryMode;
  merge_style?: MergeStyle;
  created_at: string;
  /** Where machines have it checked out. */
  checkouts?: MachineCheckout[];
}

/** Whether a repo is linked to projectId. */
export function repoBelongsToProject(repo: Pick<Repo, 'project_ids'>, projectId: string): boolean {
  if (!projectId) return false;
  return repo.project_ids.includes(projectId);
}

/** Unique non-default project IDs linked to a repo. */
export function repoNonDefaultProjectIds(repo: Pick<Repo, 'project_ids'>): string[] {
  const seen = new Set<string>();
  for (const pid of repo.project_ids) {
    if (pid && pid !== DEFAULT_PROJECT_ID) seen.add(pid);
  }
  return Array.from(seen);
}

/** Sole non-default project ID for a repo, or null if it belongs only to Ad-hoc or is shared across >1 non-default projects. */
export function unambiguousRepoProjectId(repo: Pick<Repo, 'project_ids'>): string | null {
  const nonDef = repoNonDefaultProjectIds(repo);
  return nonDef.length === 1 ? nonDef[0] : null;
}

/** Whether a repo is linked to more than one project. */
export function isSharedRepo(repo: Pick<Repo, 'project_ids'>): boolean {
  return repo.project_ids.length > 1;
}

export type IssueKind = 'initiative' | 'epic' | 'feature' | 'bug' | 'chore' | 'spike';
export type IssueStatus = 'backlog' | 'ready' | 'running' | 'awaiting_decision' | 'review' | 'done' | 'failed' | 'canceled';
export type IssuePriority = 'P0' | 'P1' | 'P2' | 'P3';

export interface AcceptanceItem {
  text: string;
  done: boolean;
}

export interface IssueHints {
  machine?: string;
  agent?: string;
  model?: string;
  effort?: string;
  os?: string;
  arch?: string;
  gpu?: boolean;
  min_ram_gb?: number;
  tools?: string[];
}

/** Who holds an issue's lease (IssueLease.HolderType in Go). */
export type IssueLeaseHolder = 'fleet' | 'external';

export interface IssueLease {
  holder_type?: IssueLeaseHolder;
  /** An external holder's name (an agent outside the fleet). */
  actor?: string;
  session_id?: string;
  /** Absent for an external holder. */
  worker_id?: string;
  task_id?: string;
  expires_at: string;
  heartbeat_at?: string;
}

export interface Issue {
  id: string;
  sid: string;
  /** Required: 1-4 lowercase words (max 24 chars); the canonical reference is `<ID>-<slug>`. */
  slug: string;
  /** Optional external issue ID (Jira PLAT-1043, Linear ENG-42), unique per project. */
  external_id?: string;
  project_id: string;
  parent_id?: string;
  kind: IssueKind;
  title: string;
  body?: string;
  acceptance: AcceptanceItem[];
  labels: string[];
  priority: IssuePriority;
  status: IssueStatus;
  hints?: IssueHints;
  steering_note?: string;
  queue_rank?: number;
  verify_cmd?: string;
  /**
   * The issue's latest run changed .syre/: its gate ran the base commit's pipeline, and
   * only a person's Approve accepts it.
   */
  syre_changed?: boolean;
  autonomy?: AutonomyPolicy;
  /** How many times Autopilot has attempted this issue. */
  attempt?: number;
  lease?: IssueLease;
  orphan_policy: string;
  created_at: string;
  updated_at: string;
  /** Counts the row's writes; the hub writes an update only over the version it was read at. */
  version: number;
  /** The ID part of its reference: external_id, else the primary external ref's ID, else the upper-case sid (PLAT-1043, I7QK3M; see issueLabel). */
  display_id?: string;
  /** The primary external ref (most recently synced). */
  ref?: ExternalRef;
  assignee?: string;
}

/** One ready/re-queued issue in GET /api/queue with predicted placement and hold/steering state. */
/** Why a ready issue in the queue preview is not starting (QueueWaitReason in Go). */
export type QueueWaitReason = 'held' | 'wait_for_reset' | 'no_eligible_machine' | 'fleet_paused' | 'autopilot_paused';

export interface QueueItem {
  issue_id: string;
  sid: string;
  slug: string;
  external_id?: string;
  display_id: string;
  ref: string;
  project_id: string;
  project_name: string;
  parent_id?: string;
  epic_id?: string;
  epic_sid?: string;
  epic_ref?: string;
  epic_title?: string;
  kind: IssueKind;
  title: string;
  priority: IssuePriority;
  attempt?: number;
  requeued?: boolean;
  queue_rank?: number;
  steering_note?: string;
  hints?: IssueHints;
  held?: boolean;
  hold_id?: string;
  hold_sid?: string;
  predicted_machine?: string;
  predicted_machine_id?: string;
  predicted_os?: string;
  predicted_agent?: string;
  predicted_model?: string;
  predicted_effort?: string;
  wait_reason?: QueueWaitReason;
  wait_detail?: string;
  resets_at?: string;
}

export interface IssueSteerRequest {
  agent?: string;
  model?: string;
  effort?: string;
  machine?: string;
  os?: string;
  steering_note?: string;
  queue_rank?: number;
}

export interface IssueComment {
  id: string;
  issue_id: string;
  author: string;
  body: string;
  created_at: string;
  kind: string;
  session_id?: string;
  /** The comment this one replaces. */
  supersedes?: string;
}

/** One loop iteration of an issue (GET /api/issues/{id}/attempts). */
/** Why an attempt continues an earlier one (AttemptCause in Go). */
export type AttemptCause = '' | 'machine_switch' | 'migration';

export interface Attempt {
  id: string;
  issue_id?: string;
  task_id: string;
  chat_id?: string;
  attempt: number;
  worker_id?: string;
  account_id?: string;
  agent?: string;
  model?: string;
  machine?: string;
  queued_at?: string;
  started_at?: string;
  ended_at?: string;
  queue_wait_s?: number;
  duration_s?: number;
  exit_code?: number;
  status?: string;
  failure_category?: ErrorKind;
  verify_cmd?: string;
  verify_exit?: number;
  verify_passed?: number;
  verify_failed?: number;
  tokens_in?: number;
  tokens_out?: number;
  cost_usd?: number;
  git_json?: string;
  work_key?: string;
  machine_class?: string;
  peak_rss_mb?: number;
  cpu_s?: number;
  /** Why this attempt continues an earlier one (prev_attempt_id); detail is a line about it. */
  cause?: AttemptCause;
  prev_attempt_id?: string;
  detail?: string;
  /** The provider or model it ran on instead of the one requested (a provider.disable was in force). */
  substitution?: string;
}

/** One-line view of an issue's latest run digest (board cards). */
export interface IssueDigestLine {
  issue_id: string;
  summary?: string;
  agent?: string;
  machine?: string;
  attempt?: number;
}

/** Compact post-run digest (protocol.RunDigest). */
/** How a run ended (Go protocol.DigestStatus). */
export type DigestStatus = 'review' | 'awaiting_decision' | 'failed' | 'completed';

/** Why a run did not end normally (Go protocol.TerminationReason). */
export type TerminationReason = 'timeout' | 'user_stop' | 'daemon_shutdown' | 'memory_pressure_shed' | 'oom';

export interface RunDigest {
  issue_sid?: string;
  attempt?: number;
  status: DigestStatus;
  machine?: string;
  agent?: string;
  model?: string;
  duration_s?: number;
  summary?: string;
  interface?: string;
  followups?: string[];
  git?: Record<string, string>;
  verify?: { cmd?: string; exit?: number; passed?: number; failed?: number };
  failure?: { category?: string; tests?: string[]; tail?: string[] };
  question?: { text?: string; context?: string[] };
  termination_reason?: TerminationReason;
  peak_rss_mb?: number;
  host_avail_ram_at_exit_mb?: number;
  syre_changed?: string[];
}

export interface IssueEdge {
  issue_id: string;
  blocked_by_id: string;
  created_at: string;
}

export interface IssueRepoBinding {
  issue_id: string;
  repo_id: string;
  base_branch?: string;
  target_branch?: string;
}

export interface ExternalRef {
  issue_id: string;
  tracker: string;
  external_id: string;
  url?: string;
  version?: string;
  synced_at?: string;
}

export interface IssueRollup {
  issue_id: string;
  total: number;
  done: number;
  running: number;
  blocked: number;
}

export interface SessionDefaults {
  machine_id: string;
  machine_source: 'explicit' | 'localhost' | 'last_used' | 'guess';
  agent: string;
  agent_source: 'explicit' | 'default' | 'last_used' | 'guess';
  model: string;
  /** '' when the agent's own default model applies. */
  model_source: 'explicit' | 'default' | 'last_used' | 'capabilities' | '';
  available_agents: string[];
}

export interface GitChangedFile {
  path: string;
  status: string;
  added: number;
  deleted: number;
  diff?: string;
}

export interface GitInspectResult {
  is_git_repo: boolean;
  branch?: string;
  effective_dir?: string;
  /** A checkout Syre made (`<root>/.syre/checkouts/<sid>/<repo>`), not the person's own clone. */
  is_managed_checkout: boolean;
  added: number;
  deleted: number;
  files: GitChangedFile[];
  commits?: string[];
  error?: string;
}

export interface GitCommitResult {
  ok: boolean;
  commit_sha?: string;
  summary?: string;
  error?: string;
}

export interface FSEntry {
  name: string;
  path: string;
  is_dir: boolean;
  is_git_repo?: boolean;
}

export interface FSListResult {
  current_dir: string;
  parent_dir?: string;
  entries: FSEntry[];
  error?: string;
}

export interface SSHHost {
  alias: string;
  hostname: string;
  user?: string;
  port?: string;
  display: string;
  added: boolean;
}

export interface SSHBootstrapStage {
  stage: string;
  label: string;
  status: StageStatus;
  detail?: string;
  bootstrap_id: string;
}

export interface SSHBootstrapResult {
  ok: boolean;
  target: string;
  remote_os?: string;
  remote_arch?: string;
  stage?: string;
  stages?: SSHBootstrapStage[];
  hooks_installed?: boolean;
  service_mode?: string;
  message?: string;
  error?: string;
  /** The remote daemon's identity (workers.id) and the --name it was installed with. */
  worker_id?: string;
  name?: string;
  /** Installed as a Windows logon task that starts at the user's next login. */
  start_deferred?: boolean;
  /** Set (with host_keys) when the host key is unknown; resubmit with accept_host_key. */
  host_key_confirmation_required?: boolean;
  host_keys?: SSHHostKey[];
}

/** An SSH host key offered by a target, in OpenSSH SHA256 fingerprint form. */
export interface SSHHostKey {
  type: string;
  fingerprint: string;
}

/** Bootstrap stage reported when an unknown host key needs operator confirmation. */
export const SSH_STAGE_HOST_KEY_CONFIRMATION = 'host_key_confirmation';

/** The stall handling ladder (docs/design/stall-handling.md), in minutes. */
export interface StallSettings {
  quiet_minutes: number;
  interrupt_minutes: number;
  second_note_minutes: number;
  third_note_minutes: number;
  orchestrator_minutes: number;
  end_minutes: number;
  max_wait_minutes: number;
  note_user_sessions: boolean;
}

export interface AppSettings {
  /** Stall handling thresholds (GET /api/settings; PUT takes the whole object). */
  stall?: StallSettings;
  llm_provider: string;
  llm_model: string;
  llm_base_url: string;
  llm_api_key_set: boolean;
  default_agent?: string;
  /** Default agent account id (worker-local, e.g. "claude2"). */
  default_account_id?: string;
  default_model?: string;
  default_effort?: string;
  last_used_machine?: string;
  last_used_agent?: string;
  last_used_model?: string;
  default_permission_mode: PermissionMode;
  terminal_font_size: number;
  chat_font_size?: number;
  notify_sound: boolean;
  notify_desktop: boolean;
  /** Devices stay signed in while used at least this often (sliding expiry, days). */
  device_idle_days?: number;
  /** Global default delivery mode ('' = auto: pr_merge with remote, direct without). */
  default_delivery_mode?: DeliveryMode;
  /** Global default merge style ('squash' | 'merge' | 'rebase'). */
  default_merge_style?: MergeStyle;
  /** Global Autopilot Play switch: every project plays unless explicitly paused. */
  autopilot_global?: boolean;
  /** Orchestrator set_policy: tighten (default), confirm (approval card), or none (read-only). */
  orchestrator_policy_writes?: OrchestratorPolicyWrites;
  /** The machine new Orchestrator chats run on ('' = the hub's own machine; SYR-CNMDK). */
  orchestrator_worker_id?: string;
  /** The fleet workspace folder, home-relative ('' until the user picks one; SYR-W3SVZ). */
  workspace_folder?: string;
  /** The fleet's branch-name template ('' = Syre's default; SYR-3XZER). */
  branch_template?: string;
  /** What {user} means in a branch template (the hub's OS user). */
  branch_user?: string;
  /** The Orchestrator may approve its own break-glass override requests (default off). */
  override_self_approve?: boolean;
}

/** One machine and rule in the weekly policy report (GET /api/policy/report). */
export interface PolicyReportRow {
  worker_id: string;
  worker_name: string;
  rule: string;
  blocks: number;
  overrides_requested: number;
  overrides_approved: number;
  overrides_denied: number;
  overrides_used: number;
  followed: boolean;
  last_message?: string;
  last_block?: string;
}

export interface PolicyReportOverride {
  id: string;
  sid: string;
  scope_kind: string;
  worker_id?: string;
  rules?: string[];
  reason: string;
  status: string;
  created_at: string;
  decided_by?: string;
  use_count: number;
}

export interface PolicyReport {
  since: string;
  rows: PolicyReportRow[] | null;
  overrides: PolicyReportOverride[] | null;
  totals: { Blocks: number; Requested: number; Approved: number; Denied: number; Used: number };
}

export type AutopilotPlayState = 'playing' | 'paused' | 'finished';

export interface AutopilotCounts {
  dispatchable: number;
  running: number;
  awaiting_decision: number;
  review: number;
}

export interface AutopilotProjectState {
  project_id: string;
  project_sid: string;
  project_name: string;
  play: boolean;
  autopilot: boolean;
  autopilot_paused: boolean;
  global: boolean;
  fleet_paused: boolean;
  state: AutopilotPlayState;
  counts: AutopilotCounts;
  /** An active autopilot.pause directive on this project. */
  directive_paused?: boolean;
}

export interface AutopilotState {
  global: boolean;
  fleet_paused: boolean;
  state: AutopilotPlayState;
  counts: AutopilotCounts;
  projects: AutopilotProjectState[];
}

/** How a linked file is linked into a checkout (protocol.LinkKind). */
export type LinkKind = 'symlink' | 'hardlink';

/** What syred did to a new checkout from its .syre/checkout.toml before the agent started (protocol.CheckoutPrep). */
export interface CheckoutPrep {
  /** The commit the file and the prepare script were read from. */
  base: string;
  linked?: { path: string; source: string; kind: LinkKind }[];
  prepare?: { script: string; exit: number; timed_out?: boolean; duration_ms: number; output?: string };
}

/** One repo checkout of a task (store.TaskCheckout): Path, cloned from SourcePath. */
export interface TaskCheckout {
  repo_name: string;
  source_path: string;
  path: string;
  branch?: string;
  base_sha?: string;
  prep?: CheckoutPrep;
}

/** A follow-up an agent proposed at the end of its run (store.TaskFollowup). */
export interface TaskFollowup {
  title: string;
  why?: string;
  scope?: string;
  created_at?: string;
}

export interface Task {
  id: string;
  /** Short user-facing ID (shown in the UI); `id` (UUIDv7) keys all state. */
  sid: string;
  worker_id: string;
  project_id?: string;
  repo_id?: string;
  agent: string;
  model?: string;
  session_kind?: TaskSessionKind;
  workdir: string;
  effective_dir: string;
  branch: string;
  mode: 'oneshot' | 'interactive' | 'chat';
  origin: TaskOrigin;
  /** The app that started an observed session, as its agent records it ("vscode-agent-host", "github/cli", ...). */
  client?: string;
  /** The observed session's row its conversation went on in (claude moved it to a background session). */
  continued_in_task_id?: string;
  permission_mode: PermissionMode;
  orphan_policy: string;
  prompt: string;
  status: TaskStatus;
  summary: string;
  git_summary_json?: string;
  /** Latest run digest, when the task worked an issue. */
  digest_json?: string;
  /** Its checkouts, one per repo, with how each was prepared. */
  checkouts?: TaskCheckout[];
  exit_code?: number | null;
  created_at: string;
  started_at?: string | null;
  completed_at?: string | null;
  /** Attribution of the last status transition. */
  cause?: Cause;
  /** Who suspended it ("user" or "pause"); empty unless suspended. */
  suspended_by: string;
  /** The orchestrator chat that dispatched it. */
  parent_chat_id?: string;
  /** The owning parent task when an observed session was spawned inside another session's process tree. */
  parent_task_id?: string;
  /** Short name (dispatch_task title). */
  title?: string;
  /** The orchestrator's one-line "now" (set_narration). */
  narration?: string;
  narration_at?: string;
  /** The ka issue it works on; the title is resolved by the hub. */
  issue_id?: string;
  issue_title?: string;
  /** Pinned by the user ("Keep"): retention never compacts it. */
  keep: boolean;
  /** When retention dropped its verbose events (milestones are kept). */
  compacted_at?: string | null;
  /** The chat session the user started on an issue: when its last turn ended. */
  turn_ended_at?: string | null;
  /** The chat session the user started on an issue: when its agent last reported anything. */
  agent_active_at?: string | null;
  /** The worker's key for a discovered session. */
  external_id?: string;
  followups?: TaskFollowup[];
  checkouts_cleaned_at?: string;
  peak_rss_mb?: number;
  peak_cpu_pct?: number;
  work_key?: string;
  work_kind?: string;
  /** The issue status this session moved its issue from when it moved it to running. */
  issue_from?: IssueStatus;
}

export interface TaskEvent {
  id: number;
  task_id: string;
  kind: TaskEventKind;
  message: string;
  meta_json?: string;
  created_at: string;
}

/** The path an audited action arrived through (Go audit.Source). */
export type AuditSource = 'rest' | 'ws' | 'cli' | 'mcp' | 'orchestrator' | 'autopilot' | 'incident';

/** One operator control action from the fleet-wide audit log (GET /api/audit). */
export interface AuditEvent {
  id: number;
  created_at: string;
  /** Authenticated identity: session user, Tailscale login, "token", "mcp", "orchestrator". */
  user: string;
  /** Path the action came through; absent when the hub acted on its own. */
  source?: AuditSource;
  action: string;
  worker_id?: string;
  worker_sid?: string;
  task_id?: string;
  task_sid?: string;
  message?: string;
  meta_json?: string;
  cause?: Cause;
}

export interface AuditListResponse {
  events: AuditEvent[];
  /** before_id for the next (older) page; absent on the last page. */
  next_cursor?: number;
}

export interface AuditQuery {
  worker_id?: string;
  task_id?: string;
  user?: string;
  action?: string;
  since?: string;
  until?: string;
  before_id?: number;
  limit?: number;
}

export interface UsageBucket {
  provider: string;
  model: string;
  input_tokens: number;
  output_tokens: number;
  requests: number;
}

export interface SubscriptionQuota {
  id: string;
  provider: string;
  label: string;
  window_label?: string;
  used_percent: number;
  reset_at?: string | null;
  source?: string;
  worker_id?: string;
  updated_at: string;
}

export interface UsageSummary {
  total_input_tokens: number;
  total_output_tokens: number;
  total_requests: number;
  by_provider: UsageBucket[];
  quotas: SubscriptionQuota[];
}

export interface ChatSession {
  id: string;
  /** Short user-facing ID (shown in the UI); `id` (UUIDv7) keys all state. */
  sid: string;
  title: string;
  title_source?: ChatTitleSource;
  provider: string;
  model: string;
  created_at: string;
  updated_at: string;
  /** agent: a subscription agent CLI on a worker; api: the optional API-key orchestrator. */
  backend: 'agent' | 'api';
  worker_id?: string;
  agent?: string;
  account_id?: string;
  effort?: string;
  approval_mode?: ApprovalMode;
  cwd?: string;
  project_id: string;
  task_id?: string;
  issue_id?: string;
  /** Who launched this chat ("direct", "orchestrator", "autopilot", "review"). */
  origin?: 'direct' | 'orchestrator' | 'autopilot' | 'review';
  /** Orchestrator chat that spawned this session, when origin === 'orchestrator'. */
  parent_chat_id?: string;
  agent_session_id?: string;
  status?: ChatStatus;
  fleet_tools: boolean;
  /** Attribution of the last status transition. */
  cause?: Cause;
  /** Who suspended it ("user" or "pause"); empty unless suspended. */
  suspended_by: string;
  /** Pinned by the user ("Keep"): retention never compacts it. */
  keep: boolean;
  /** Cumulative uncached input tokens across all turns. */
  input_tokens?: number;
  /** Cumulative output tokens across all turns. */
  output_tokens?: number;
  /** Cumulative prompt-cache read tokens across all turns. */
  cache_read_tokens?: number;
  /** Cumulative prompt-cache write tokens across all turns. */
  cache_create_tokens?: number;
  /** When retention last dropped detailed events (tool calls, reasoning) of turns that
   *  ended before compacted_before; the transcript is kept. */
  compacted_at?: string | null;
  compacted_before?: string | null;
  last_error_json?: string;
  /** The status it had when it was suspended. */
  suspended_prev?: ChatStatus;
  /** The question it answers, for a chat the hub opened to answer one. */
  question_id?: string;
  /** The chat whose agent session it forked. */
  fork_of?: string;
}

export interface ChatMessage {
  id: number;
  session_id: string;
  role: 'user' | 'assistant' | 'tool';
  content: string;
  tool_json?: string;
  created_at: string;
}

export interface ChatToolCard {
  session_id: string;
  call_id: string;
  name: string;
  args?: unknown;
  result?: unknown;
  status: 'running' | 'completed' | 'error';
}

export interface AuthMe {
  authenticated: boolean;
  auth_required: boolean;
  user: string;
  /** How this browser authenticated: device | recovery | tailscale | none. */
  method?: string;
  /** This browser's own device credential, when it signed in by pairing. */
  device?: Device;
  provider: string;
  model: string;
}

/** Kind-specific policy. Throttle uses max_concurrency; pause uses suspend_running. */
export interface DirectiveParams {
  max_concurrency?: number;
  cpu_ceiling_pct?: number;
  suspend_running?: boolean;
  /** provider.disable: agent to prefer when the target is skipped. */
  fallback?: string;
  /** provider.disable: "agent" (a whole provider) or "account" (one account id). */
  scope?: 'agent' | 'account';
  /** machine.guardrails: passthrough | adaptive | adaptive_strict. */
  guardrails?: string;
}

/**
 * A typed, timed policy directive. machine.* targets a worker; autopilot.pause
 * targets a project; provider.disable targets an agent name or an account id.
 */
export interface PolicyDirective {
  id: string;
  sid: string;
  kind: string;
  target: string;
  params: DirectiveParams;
  /** RFC3339. Absent when the directive lasts until someone ends it. */
  until?: string;
  provenance: string;
  actor?: string;
  reason?: string;
  created_at: string;
  ended_at?: string;
  ended_by?: string;
}

export interface CreateDirectiveRequest {
  kind: string;
  target: string;
  until?: string;
  reason?: string;
  params?: DirectiveParams;
}

/**
 * An Orchestrator set_policy change held for the user when orchestrator_policy_writes
 * is confirm. Approval creates the directive; denial drops it.
 */
export interface PolicyProposal {
  id: string;
  sid: string;
  chat_id?: string;
  kind: string;
  target: string;
  params: DirectiveParams;
  until?: string;
  reason?: string;
  summary: string;
  status: 'pending' | 'approved' | 'denied';
  actor_id?: string;
  created_at: string;
  decided_at?: string;
  decided_by?: string;
  applied_id?: string;
}

export interface FleetSnapshotResponse {
  workers: Worker[];
  active_tasks_count: number;
  tasks: Task[];
  projects?: Project[];
  repos?: Repo[];
  usage?: UsageSummary;
  /** The hub's own build version ("dev" for unstamped local builds). */
  controller_version?: string;
  /** Fleet-wide Pause everything state. */
  pause?: FleetPause;
  /** Fleet-wide and per-project Autopilot Play/Pause state and issue counts. */
  autopilot?: AutopilotState;
  /** Latest activity of every known session. */
  activity?: SessionActivity[];
  /** Stall records of agent sessions (docs/design/stall-handling.md). */
  stalls?: SessionStall[];
  /** Review decisions and Expedite flags (SYR-BM8JR). */
  reviews?: Review[];
  /** Active policy directives (machine pause, throttle, drain, autopilot pause). */
  directives?: PolicyDirective[];
  /** The user's saved machine groups (SYR-FJA2T). */
  machine_groups?: MachineGroup[];
}

/** POST /api/tasks `new_task`; the kind defaults to what the branch's type prefix implies. */
export interface NewTaskSpec {
  title: string;
  kind?: IssueKind;
  repo_ids?: string[];
}

export interface DispatchTaskRequest {
  worker_selector?: {
    worker_id?: string;
    host_group?: string;
    os?: string;
    tags?: Record<string, string>;
  };
  project_id?: string;
  repo_id?: string;
  issue_id?: string;
  /**
   * A new task (the work context's "New task" line): the hub creates its issue in the
   * project, bound to `repo_ids`, then dispatches on it. Exclusive with issue_id.
   */
  new_task?: NewTaskSpec;
  session_kind?: SessionKind;
  agent?: string;
  /** Worker-local agent account (its env profile is applied to the session). */
  account_id?: string;
  model?: string;
  /** The model's effort id (AgentEffort.id); empty = the model default. */
  effort?: string;
  /** The approval mode; empty = the account default. */
  approval_mode?: ApprovalMode;
  /** Terminal shell ID (e.g. 'git-bash', 'pwsh', 'powershell', 'zsh', 'bash', 'fish'); empty = machine default. */
  shell?: string;
  repo_path?: string;
  branch?: string;
  use_checkout?: boolean;
  prompt?: string;
  mode?: 'oneshot' | 'interactive';
  origin?: TaskOrigin;
  permission_mode?: PermissionMode;
  timeout_seconds?: number;
}

export interface Envelope<T = unknown> {
  type: string;
  id?: string;
  ts: string;
  payload?: T;
  /** The spool sequence of a record the worker spooled. */
  seq?: number;
  sent?: string;
}

export interface PtyFrameEvent {
  frameType: number; // 0x01 snapshot, 0x02 data
  taskId: string;
  data: Uint8Array;
  /** For a snapshot with line numbers (0x04): the line its first byte starts. */
  startLine?: number;
  /** For a snapshot with line numbers: the oldest line the worker retains. */
  firstLine?: number;
}

export const FRAME_PTY_SNAPSHOT = 0x01;
export const FRAME_PTY_DATA = 0x02;
export const FRAME_PTY_STDIN = 0x03;
/** A snapshot prefixed with two big-endian uint64 line numbers (SYR-HXACJ). */
export const FRAME_PTY_SNAPSHOT_LINES = 0x04;
export const FRAME_SNAPSHOT_LINES_SIZE = 16;

/** A range of a terminal's scrollback, or a search's matches (GET /api/tasks/{id}/scrollback). */
export interface TerminalScrollback {
  first_line: number;
  end_line: number;
  bytes: number;
  line: number;
  lines?: string[];
  matches?: number[];
  more?: boolean;
  error?: string;
  task_id: string;
}
export const FRAME_TASK_ID_SIZE = 36; // a UUIDv7 task id
export const FRAME_HEADER_SIZE = 1 + FRAME_TASK_ID_SIZE;

/** ID of the built-in Default project (Go: ids.DefaultProjectID; its sid is p00000). */
export const DEFAULT_PROJECT_ID = '00000000-0000-7000-8000-000000000001';

/** Settings → Storage (GET /api/storage). */
export interface StorageKind {
  kind: string;
  label: string;
  bytes: number;
  rows: number;
}

export interface StorageStats {
  path: string;
  file_bytes: number;
  wal_bytes: number;
  free_bytes: number;
  page_size: number;
  method: 'dbstat' | 'estimate';
  breakdown: StorageKind[];
  auto_vacuum: string;
  measured_at: string;
}

export interface RetentionDays {
  detail_days: number;
  fleet_days: number;
  fleet_summary_days: number;
  usage_days: number;
  usage_daily_days: number;
  // Per-session and agent/other load history: per minute, then hourly.
  metrics_days: number;
  metrics_hourly_days: number;
  // Each repo keeps the artifacts of its last artifact_runs passed pipeline runs; other
  // ended runs are kept pipeline_days.
  artifact_runs: number;
  pipeline_days: number;
}

export interface RetentionBound {
  Min: number;
  Max: number;
}

export interface CompactionStep {
  step: string;
  rows: number;
  items: number;
  done: boolean;
}

export interface CompactionRun {
  trigger: string;
  running: boolean;
  step?: string;
  steps: CompactionStep[] | null;
  batches: number;
  rows: number;
  freed_bytes: number;
  /** What deleting unused blobs freed (outside the database). */
  freed_blob_bytes: number;
  longest_batch_ms: number;
  started_at: string;
  finished_at?: string;
  duration_ms: number;
  complete: boolean;
  error?: string;
}

/** The hub's blob store (pipeline artifacts): internal/blob Stats. */
/** Where the hub keeps its blobs (config.BlobBackend; hub.toml [blobs] backend). */
export type BlobBackend = 'disk' | 's3' | 'gcs';

export interface BlobStoreStats {
  available: boolean;
  /** Where the blobs are kept, and the place: the directory, or s3://bucket/prefix/, gs://bucket/prefix/. */
  backend?: BlobBackend;
  location?: string;
  /** Why the counts are short (the store could not be listed). */
  error?: string;
  dir?: string;
  blobs: number;
  bytes: number;
  max_blob_bytes: number;
  measured_at: string;
}

export interface StorageResponse {
  stats: StorageStats;
  blobs: BlobStoreStats;
  /** The OCI registry's size (absent: the hub has no blob store). */
  registry?: RegistryCounts;
  /** The blob collector's last run (absent: none since the hub started). */
  blob_gc?: BlobCollection;
  retention: RetentionDays;
  defaults: RetentionDays;
  bounds: Record<keyof RetentionDays, RetentionBound>;
  retention_text: string[];
  compaction: CompactionRun;
}

/** One machine in a placement's ranking (internal/placement Scored). */
export interface PlacementScored {
  ID: string;
  score: number;
  fit: number;
  locality: number;
  spread: number;
  weight: number;
  rule?: number;
  fits: boolean;
}

/** A machine ruled out before scoring, and why. */
export interface PlacementRejection {
  worker_id: string;
  worker_name: string;
  reason: string;
}

/** A placement log entry: where work went, who decided and why (SYR-880CP). */
export interface PlacementLogEntry {
  id: number;
  at: string;
  subject: string;
  work_key?: string;
  decider: 'scheduler' | 'orchestrator' | 'user';
  worker_id?: string;
  detail: {
    ranked: PlacementScored[];
    rejected?: PlacementRejection[];
    rules?: { id: string; effect: string; target_kind: string; target: string; scope_kind: string; scope_value?: string }[];
    peak_mb?: number;
    known?: boolean;
  };
}

/** A device's Web Push choices (SYR-Z15J6): categories switched off, quiet hours. */
/** The kind of a notification (PushCategory in Go); test is the Settings test send. */
export type PushCategory = 'waiting' | 'question' | 'failed' | 'completed' | 'test';

export interface PushPrefs {
  off?: PushCategory[];
  quiet?: { start: string; end: string; days?: string[] };
  time_zone?: string;
}
