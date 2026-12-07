import {
  createEffect,
  createMemo,
  createRoot,
  createSignal,
  getOwner,
  type Accessor,
  type Setter,
} from 'solid-js';
import type {
  AppSettings,
  AutopilotProjectState,
  AutopilotState,
  FleetCapacity,
  PolicyDirective,
  Project,
  Repo,
  SessionDefaults,
  Task,
  UsageSummary,
  Worker,
} from '../models/syre.models';
import type { WorkerLoad } from '../models/activity.models';
import type { MachineGroup } from '../../shared/machines/machine-target';
import { type Review, reviewKey } from '../models/review.models';
import type { ApiClientService } from '../services/api-client.service';
import type { ActivityStore } from './activity.store';
import type { StallStore } from './stall.store';
import type { ControlStore } from './control.store';

/** The agent order when nothing else decides: a new chat's guess, and the footer's ties. */
export const PREFERRED_AGENTS = ['agy', 'claude', 'codex', 'grok', 'copilot', 'muse', 'mock'];

export const DEFAULT_CHAT_FONT_SIZE = 14;
export const MIN_CHAT_FONT_SIZE = 11;
export const MAX_CHAT_FONT_SIZE = 24;

export function clampChatFontSize(size: number | undefined): number {
  if (typeof size !== 'number' || !Number.isFinite(size) || size < MIN_CHAT_FONT_SIZE || size > MAX_CHAT_FONT_SIZE) {
    return DEFAULT_CHAT_FONT_SIZE;
  }
  return Math.round(size);
}

export class FleetStore {
  readonly workers: Accessor<Worker[]>;
  private readonly setWorkers: Setter<Worker[]>;
  /** Fleet-wide capacity pool from GET /api/fleet and GET /api/fleet/capacity (SYR-R3J1R). */
  readonly serverCapacity: Accessor<FleetCapacity | null>;
  private readonly setServerCapacity: Setter<FleetCapacity | null>;
  /** Hub build version from GET /api/fleet, for worker version-mismatch warnings. */
  readonly controllerVersion: Accessor<string>;
  private readonly setControllerVersion: Setter<string>;
  readonly tasks: Accessor<Task[]>;
  private readonly setTasks: Setter<Task[]>;
  readonly projects: Accessor<Project[]>;
  private readonly setProjects: Setter<Project[]>;
  readonly repos: Accessor<Repo[]>;
  private readonly setRepos: Setter<Repo[]>;
  readonly settings: Accessor<AppSettings>;
  private readonly setSettingsSignal: Setter<AppSettings>;
  readonly usage: Accessor<UsageSummary>;
  private readonly setUsageSignal: Setter<UsageSummary>;
  /** Review decisions and Expedite flags by "task:<id>" / "chat:<id>" (hub-stored, SYR-BM8JR). */
  readonly reviews: Accessor<Record<string, Review>>;
  private readonly setReviews: Setter<Record<string, Review>>;
  /** Active policy directives from GET /api/fleet and fleet.update kind "directive". */
  readonly directives: Accessor<PolicyDirective[]>;
  private readonly setDirectives: Setter<PolicyDirective[]>;
  /** The user's saved machine groups (SYR-FJA2T). */
  readonly machineGroups: Accessor<MachineGroup[]>;
  private readonly setMachineGroups: Setter<MachineGroup[]>;
  /** Fleet-wide and per-project Autopilot Play/Pause state and issue counts. */
  readonly autopilot: Accessor<AutopilotState>;
  private readonly setAutopilot: Setter<AutopilotState>;
  readonly loading: Accessor<boolean>;
  private readonly setLoading: Setter<boolean>;

  /** Operator labels by machine ID. */
  readonly labelsById: Accessor<Record<string, string[]>>;
  /** Every label in use, for type-ahead (first spelling wins, sorted). */
  readonly allLabels: Accessor<string[]>;
  readonly workersById: Accessor<Record<string, Worker>>;
  readonly tasksById: Accessor<Record<string, Task>>;
  /**
   * Machine load per online worker: the hub's smoothed 0..1 score with its level (cool
   * < 0.4, warm 0.4-0.75, hot > 0.75) and dominant cause (cpu, mem, gpu, slots).
   */
  readonly loadByWorker: Accessor<Record<string, WorkerLoad>>;
  readonly onlineWorkersCount: Accessor<number>;
  /**
   * Live fleet-wide capacity pool: recomputes RAM/CPU/admittable totals reactively from
   * worker updates while preserving server-side provider quota and bottleneck metadata.
   */
  readonly fleetCapacity: Accessor<FleetCapacity>;

  /**
   * Live (WebSocket) mutations applied while a snapshot refresh is in flight. Each
   * refresh replays the ops recorded after it started on top of its snapshot, so a
   * slower HTTP response never reverts newer fleet.update frames.
   */
  private liveLog: Array<() => void> = [];
  private refreshesInFlight = 0;
  private refreshSeq = 0;
  private appliedRefreshSeq = 0;
  private readonly disposeEffect: () => void;

  constructor(
    private readonly api: ApiClientService,
    private readonly control: ControlStore,
    private readonly activity: ActivityStore,
    private readonly stalls: StallStore,
  ) {
    const [workers, setWorkers] = createSignal<Worker[]>([]);
    this.workers = workers;
    this.setWorkers = setWorkers;
    const [serverCapacity, setServerCapacity] = createSignal<FleetCapacity | null>(null);
    this.serverCapacity = serverCapacity;
    this.setServerCapacity = setServerCapacity;
    const [controllerVersion, setControllerVersion] = createSignal('');
    this.controllerVersion = controllerVersion;
    this.setControllerVersion = setControllerVersion;
    const [tasks, setTasks] = createSignal<Task[]>([]);
    this.tasks = tasks;
    this.setTasks = setTasks;
    const [projects, setProjects] = createSignal<Project[]>([]);
    this.projects = projects;
    this.setProjects = setProjects;
    const [repos, setRepos] = createSignal<Repo[]>([]);
    this.repos = repos;
    this.setRepos = setRepos;
    const [settings, setSettingsSignal] = createSignal<AppSettings>({
      llm_provider: 'openai',
      llm_model: '',
      llm_base_url: '',
      llm_api_key_set: false,
      default_agent: '',
      default_model: '',
      last_used_machine: '',
      last_used_agent: '',
      last_used_model: '',
      default_permission_mode: 'full_access',
      terminal_font_size: 13,
      chat_font_size: DEFAULT_CHAT_FONT_SIZE,
      notify_sound: true,
      notify_desktop: true,
    });
    this.settings = settings;
    this.setSettingsSignal = setSettingsSignal;
    const [usage, setUsageSignal] = createSignal<UsageSummary>({
      total_input_tokens: 0,
      total_output_tokens: 0,
      total_requests: 0,
      by_provider: [],
    });
    this.usage = usage;
    this.setUsageSignal = setUsageSignal;
    const [reviews, setReviews] = createSignal<Record<string, Review>>({});
    this.reviews = reviews;
    this.setReviews = setReviews;
    const [directives, setDirectives] = createSignal<PolicyDirective[]>([]);
    this.directives = directives;
    this.setDirectives = setDirectives;
    const [machineGroups, setMachineGroups] = createSignal<MachineGroup[]>([]);
    this.machineGroups = machineGroups;
    this.setMachineGroups = setMachineGroups;
    const [autopilot, setAutopilot] = createSignal<AutopilotState>({
      global: false,
      fleet_paused: false,
      state: 'paused',
      counts: { dispatchable: 0, running: 0, awaiting_decision: 0, review: 0 },
      projects: [],
    });
    this.autopilot = autopilot;
    this.setAutopilot = setAutopilot;
    const [loading, setLoading] = createSignal(false);
    this.loading = loading;
    this.setLoading = setLoading;

    this.labelsById = createMemo<Record<string, string[]>>(() =>
      Object.fromEntries(this.workers().map((w) => [w.id, w.labels ?? []])),
    );

    this.allLabels = createMemo(() => {
      const seen = new Map<string, string>();
      for (const w of this.workers()) {
        for (const l of w.labels ?? []) {
          if (!seen.has(l.toLowerCase())) seen.set(l.toLowerCase(), l);
        }
      }
      return [...seen.values()].sort((a, b) => a.localeCompare(b));
    });

    this.workersById = createMemo(() => {
      const map: Record<string, Worker> = {};
      for (const w of this.workers()) {
        map[w.id] = w;
      }
      return map;
    });

    this.tasksById = createMemo(() => {
      const map: Record<string, Task> = {};
      for (const t of this.tasks()) {
        map[t.id] = t;
      }
      return map;
    });

    this.loadByWorker = createMemo(() => {
      const map: Record<string, WorkerLoad> = {};
      for (const w of this.workers()) {
        if (w.status === 'online' && w.load) map[w.id] = w.load;
      }
      return map;
    });

    this.onlineWorkersCount = createMemo(() =>
      this.workers().filter((w) => w.status === 'online').length,
    );

    this.fleetCapacity = createMemo<FleetCapacity>(() => {
      const srv = this.serverCapacity();
      const workers = this.workers();
      const standardTaskMB = 3072;
      let activeSessions = 0;
      let observedSessions = 0;
      let admittableNow = 0;
      let admittableAfterPacing = 0;
      let effectiveCeiling = 0;
      let ramTotalMB = 0;
      let ramUsedMB = 0;
      let ramSyreMB = 0;
      let ramReservedMB = 0;
      let ramAllocFreeMB = 0;
      let cpuTotalCores = 0;
      let cpuFreeCores = 0;
      let cpuUsedCores = 0;
      let onlineCount = 0;
      const states: Record<string, number> = {};

      for (const w of workers) {
        if (w.status !== 'online') {
          states['offline'] = (states['offline'] ?? 0) + 1;
          continue;
        }
        onlineCount++;
        const active = w.active_tasks ?? 0;
        activeSessions += active;
        const effMax = w.admission?.effective_max ?? 2;
        const st = w.drained ? 'paused' : (w.admission?.state ?? 'accepting');
        states[st] = (states[st] ?? 0) + 1;
        effectiveCeiling += effMax;

        const total = w.metrics?.mem_total_mb ?? w.headroom?.total_ram_mb ?? w.facts?.ram_total_mb ?? 0;
        const used = w.metrics?.mem_used_mb ?? 0;
        let syre = 0;
        for (const s of w.metrics?.load?.sessions ?? []) {
          if (s.task_id || s.chat_id) syre += s.rss_mb ?? 0;
          else if (s.external_id) observedSessions++;
        }
        const reserved = w.headroom ? w.headroom.survival_reserve_mb + (w.headroom.policy_reserve_mb ?? 0) : 0;
        const headroom = w.headroom ? w.headroom.ram_mb : Math.max(0, total - used);

        ramTotalMB += total;
        ramUsedMB += used;
        ramSyreMB += syre;
        ramReservedMB += reserved;
        if (headroom > 0) ramAllocFreeMB += headroom;

        const cores = w.facts?.cpu_cores ?? w.headroom?.cpus ?? 0;
        cpuTotalCores += cores;
        if (w.headroom?.cpu != null) {
          const free = Math.max(0, w.headroom.cpu);
          cpuFreeCores += free;
          if (cores > 0) cpuUsedCores += Math.max(0, cores - free);
        }

        const ceilingRoom = Math.max(0, effMax - active);
        const diskOK = w.headroom?.disk_headroom_gb == null || w.headroom.disk_headroom_gb >= 0;
        const ramRoom = w.headroom
          ? (w.headroom.ram_mb <= 0 || !diskOK ? 0 : Math.min(ceilingRoom, Math.floor(w.headroom.ram_mb / standardTaskMB)))
          : ceilingRoom;
        if (st === 'accepting') {
          admittableNow += ramRoom;
          admittableAfterPacing += ramRoom;
        } else if (st === 'pacing') {
          admittableAfterPacing += ramRoom;
        }
      }

      let bottleneck = srv?.bottleneck ?? 'none';
      let bottleneckSummary = srv?.bottleneck_summary ?? '';
      if (onlineCount === 0) {
        bottleneck = 'offline';
        bottleneckSummary = 'no machines online';
      } else if (admittableNow > 0 && bottleneck !== 'provider_quota') {
        bottleneck = 'none';
        bottleneckSummary = '';
      } else if (admittableNow === 0) {
        if (admittableAfterPacing > 0) {
          bottleneck = 'pacing';
          bottleneckSummary = 'pacing recent launches for warmup';
        } else if ((states['cooling_down'] ?? 0) > 0) {
          bottleneck = 'cooldown';
          bottleneckSummary = 'cooling down after memory-pressure shed';
        } else if ((states['holding'] ?? 0) > 0) {
          bottleneck = 'ram';
          bottleneckSummary = 'RAM headroom tight across online machines';
        } else if ((states['paused'] ?? 0) === onlineCount) {
          bottleneck = 'paused';
          bottleneckSummary = 'all online machines paused or drained';
        } else if ((states['full'] ?? 0) > 0) {
          bottleneck = 'concurrency_cap';
          bottleneckSummary = `at dynamic concurrency ceiling (${activeSessions}/${effectiveCeiling})`;
        }
      }

      return {
        active_sessions: activeSessions,
        observed_sessions: observedSessions,
        admittable_now: admittableNow,
        admittable_after_pacing: admittableAfterPacing,
        effective_ceiling: effectiveCeiling,
        ram_total_mb: ramTotalMB,
        ram_used_mb: ramUsedMB,
        ram_syre_mb: ramSyreMB,
        ram_reserved_mb: ramReservedMB,
        ram_allocatable_free_mb: ramAllocFreeMB,
        cpu_total_cores: cpuTotalCores,
        cpu_used_cores: Math.round(cpuUsedCores * 10) / 10,
        cpu_free_cores: Math.round(cpuFreeCores * 10) / 10,
        machine_states: states,
        providers: srv?.providers,
        bottleneck,
        bottleneck_summary: bottleneckSummary,
        nodes: srv?.nodes,
      };
    });

    const installFontSizeEffect = () => {
      createEffect(
        () => clampChatFontSize(this.settings().chat_font_size),
        (size) => {
          if (typeof document === 'undefined') return;
          document.documentElement.style.setProperty('--sy-chat-font-size', String(size));
        },
      );
    };
    if (getOwner()) {
      installFontSizeEffect();
      this.disposeEffect = () => {};
    } else {
      this.disposeEffect = createRoot((dispose) => {
        installFontSizeEffect();
        return dispose;
      });
    }
  }

  dispose(): void {
    this.disposeEffect();
  }

  /** Applies a live mutation now and records it for replay if a refresh is pending. */
  private live(op: () => void): void {
    op();
    if (this.refreshesInFlight > 0) this.liveLog.push(op);
  }

  async refresh(): Promise<void> {
    this.setLoading(true);
    this.refreshesInFlight++;
    const logStart = this.liveLog.length;
    const seq = ++this.refreshSeq;
    try {
      const snap = await this.api.getFleet();
      // A newer refresh already landed; this snapshot is older than what we show.
      if (seq < this.appliedRefreshSeq) return;
      this.appliedRefreshSeq = seq;
      this.setWorkers(snap.workers ?? []);
      if ((snap as { capacity?: FleetCapacity }).capacity) {
        this.setServerCapacity((snap as { capacity?: FleetCapacity }).capacity ?? null);
      }
      this.setControllerVersion(snap.controller_version ?? '');
      this.setTasks(snap.tasks ?? []);
      if (snap.projects) {
        this.setProjects(snap.projects);
      }
      if (snap.repos) {
        this.setRepos(snap.repos);
      }
      if (snap.usage) {
        this.setUsageSignal(snap.usage);
      }
      if (snap.pause) {
        this.control.applyPause(snap.pause);
      }
      if (snap.autopilot) {
        this.setAutopilot(snap.autopilot);
      }
      if (snap.activity) {
        this.activity.applySnapshot(snap.activity);
      }
      this.stalls.applySnapshot(snap.stalls);
      if (snap.reviews) {
        this.setReviews(Object.fromEntries(snap.reviews.map((r) => [reviewKey(r), r])));
      }
      this.setDirectives(snap.directives ?? []);
      this.setMachineGroups(snap.machine_groups ?? []);
      for (const op of this.liveLog.slice(logStart)) op();
    } finally {
      this.refreshesInFlight--;
      if (this.refreshesInFlight === 0) {
        this.liveLog = [];
        this.setLoading(false);
      }
    }
  }

  /**
   * Asks the hub to start a hub-managed machine's syred again. The machine shows
   * "starting" until the hub reports the outcome over the socket.
   */
  async retryStart(workerId: string): Promise<void> {
    this.live(() =>
      this.setWorkers((list) =>
        list.map((w) => (w.id === workerId ? { ...w, launch_state: 'starting' as const, launch_error: undefined } : w)),
      ),
    );
    try {
      await this.api.startWorker(workerId);
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Could not start syred';
      this.live(() =>
        this.setWorkers((list) =>
          list.map((w) => (w.id === workerId ? { ...w, launch_state: 'failed' as const, launch_error: msg } : w)),
        ),
      );
    }
  }

  async loadSettings(): Promise<void> {
    try {
      const s = await this.api.getSettings();
      this.setSettingsSignal(s);
    } catch {
      // ignore
    }
  }

  /** Updates the in-memory settings (e.g. after saving from the Settings modal). */
  setSettings(settings: AppSettings): void {
    this.setSettingsSignal(settings);
  }

  /** Merges projects by id (e.g. after applying workspace project discovery). */
  mergeProjects(projects: readonly Project[]): void {
    if (!projects.length) return;
    this.live(() => {
      this.setProjects((list) => {
        const byId = new Map(list.map((p) => [p.id, p]));
        for (const p of projects) byId.set(p.id, p);
        return Array.from(byId.values());
      });
    });
  }

  /** Merges repos by id (e.g. after applying workspace project discovery). */
  mergeRepos(repos: readonly Repo[]): void {
    if (!repos.length) return;
    this.live(() => {
      this.setRepos((list) => {
        const byId = new Map(list.map((r) => [r.id, r]));
        for (const r of repos) byId.set(r.id, r);
        return Array.from(byId.values());
      });
    });
  }

  /** Ends a directive (the receipt Undo). The hub drops it from the active set. */
  async endDirective(id: string): Promise<PolicyDirective> {
    const d = await this.api.endDirective(id);
    this.applyDirective(d);
    return d;
  }

  /**
   * One directive pushed by the hub (fleet.update kind "directive") or returned by
   * create/end. An ended directive, or one whose until has passed, drops out.
   * Recorded through live() so an in-flight GET /api/fleet cannot revert it.
   */
  applyDirective(d: PolicyDirective): void {
    this.live(() => {
      this.setDirectives((list) => {
        const next = list.filter((x) => x.id !== d.id);
        if (d.ended_at) return next;
        if (d.until) {
          const at = Date.parse(d.until);
          if (!Number.isNaN(at) && at <= Date.now()) return next;
        }
        return [...next, d];
      });
    });
  }

  /** Autopilot snapshot pushed by the hub (fleet.update kind "autopilot"). */
  applyAutopilot(state: AutopilotState): void {
    this.live(() => {
      this.setAutopilot(state);
    });
  }

  /** Merges a single project's autopilot response into the live snapshot. */
  applyAutopilotProject(ps: AutopilotProjectState): void {
    this.live(() => {
      this.setAutopilot((cur) => {
        const idx = cur.projects.findIndex((p) => p.project_id === ps.project_id);
        const projects = idx === -1 ? [...cur.projects, ps] : cur.projects.map((p, i) => (i === idx ? ps : p));
        const anyPlaying = projects.some((p) => p.play);
        const anyFinished = projects.some((p) => p.state === 'finished');
        const state = cur.fleet_paused ? 'paused' : cur.global || anyPlaying ? 'playing' : anyFinished ? 'finished' : 'paused';
        return { ...cur, state, projects };
      });
      this.setProjects((list) =>
        list.map((p) =>
          p.id === ps.project_id
            ? { ...p, autopilot: ps.autopilot, autopilot_paused: ps.autopilot_paused }
            : p,
        ),
      );
    });
  }

  /** A review pushed by the hub (fleet.update kind "review") or returned by a call. */
  upsertReview(r: Review): void {
    this.live(() => {
      this.setReviews((m) => {
        const k = reviewKey(r);
        const cur = m[k];
        // An older copy (a slow response after a newer push) never wins.
        if (cur && Date.parse(cur.updated_at) > Date.parse(r.updated_at)) return m;
        return { ...m, [k]: r };
      });
    });
  }

  removeWorker(workerId: string): void {
    this.live(() => {
      this.setWorkers((list) => list.filter((w) => w.id !== workerId));
    });
  }

  upsertProject(proj: Project): void {
    this.live(() => {
      this.setProjects((list) => {
        const idx = list.findIndex((x) => x.id === proj.id);
        if (idx === -1) return [...list, proj];
        const next = [...list];
        next[idx] = { ...next[idx], ...proj };
        return next;
      });
    });
  }

  removeProject(id: string): void {
    this.live(() => {
      this.setProjects((list) => list.filter((p) => p.id !== id));
      this.setRepos((list) => {
        const next: Repo[] = [];
        for (const r of list) {
          if (!r.project_ids.includes(id)) {
            next.push(r);
            continue;
          }
          const remaining = r.project_ids.filter((pid) => pid !== id);
          if (remaining.length === 0) continue;
          next.push({ ...r, project_ids: remaining });
        }
        return next;
      });
    });
  }

  upsertRepo(repo: Repo): void {
    this.live(() => {
      this.setRepos((list) => {
        const idx = list.findIndex((x) => x.id === repo.id);
        if (idx === -1) return [...list, repo];
        const next = [...list];
        next[idx] = { ...next[idx], ...repo };
        return next;
      });
    });
  }

  removeRepo(id: string): void {
    this.live(() => {
      this.setRepos((list) => list.filter((r) => r.id !== id));
    });
  }

  /**
   * Resolves Machine (default localhost), Agent (default -> last used -> guess),
   * and Model (default -> last used -> guess) for a new Chat session.
   */
  resolveSessionDefaults(explicitMachineId = '', explicitAgent = '', explicitModel = ''): SessionDefaults {
    const s = this.settings();
    const allWorkers = this.workers();
    const online = allWorkers.filter((w) => w.status === 'online');
    const pool = online.length > 0 ? online : allWorkers;

    let chosen: Worker | undefined;
    let machineId = '';
    let machineSource: SessionDefaults['machine_source'] = 'guess';

    if (explicitMachineId) {
      chosen = pool.find((w) => w.id === explicitMachineId) ?? allWorkers.find((w) => w.id === explicitMachineId);
      machineId = chosen?.id || explicitMachineId;
      machineSource = 'explicit';
    } else {
      const local = pool.find(
        (w) =>
          w.name.toLowerCase() === 'localhost' ||
          w.host_group.toLowerCase() === 'localhost' ||
          w.tags?.['local'] === 'true',
      );
      if (local) {
        chosen = local;
        machineId = local.id;
        machineSource = 'localhost';
      } else if (s.last_used_machine) {
        const last = pool.find((w) => w.id === s.last_used_machine);
        if (last) {
          chosen = last;
          machineId = last.id;
          machineSource = 'last_used';
        }
      }
      if (!chosen && pool.length > 0) {
        chosen = pool[0];
        machineId = pool[0].id;
        machineSource = 'guess';
      }
    }

    const availableAgents = (chosen?.agents ?? []).filter((a) => a !== 'shell');
    const hasAgent = (a: string) => !chosen || availableAgents.length === 0 || availableAgents.includes(a);

    let agent: string;
    let agentSource: SessionDefaults['agent_source'];
    if (explicitAgent) {
      agent = explicitAgent;
      agentSource = 'explicit';
    } else if (s.default_agent && hasAgent(s.default_agent)) {
      agent = s.default_agent;
      agentSource = 'default';
    } else if (s.last_used_agent && s.last_used_agent !== 'shell' && hasAgent(s.last_used_agent)) {
      agent = s.last_used_agent;
      agentSource = 'last_used';
    } else {
      agent = PREFERRED_AGENTS.find((p) => availableAgents.includes(p)) || availableAgents[0] || 'claude';
      agentSource = 'guess';
    }

    let model = '';
    let modelSource: SessionDefaults['model_source'] = 'guess';
    if (explicitModel) {
      model = explicitModel;
      modelSource = 'explicit';
    } else if (s.default_model) {
      model = s.default_model;
      modelSource = 'default';
    } else if (s.last_used_model) {
      model = s.last_used_model;
      modelSource = 'last_used';
    }
    // Otherwise leave it empty: the agent account's own default model applies (the
    // composer reads real models from capabilities; nothing is guessed here).

    return {
      machine_id: machineId,
      machine_source: machineSource,
      agent,
      agent_source: agentSource,
      model,
      model_source: modelSource,
      available_agents: availableAgents,
    };
  }

  upsertWorker(worker: Worker): void {
    this.live(() => {
      this.setWorkers((list) => {
        const idx = list.findIndex((w) => w.id === worker.id);
        if (idx === -1) return [...list, worker];
        const next = [...list];
        next[idx] = {
          ...next[idx],
          ...worker,
          metrics: worker.metrics ?? next[idx].metrics,
          // Load comes with heartbeats; other updates keep it, going offline clears it.
          load: worker.status === 'online' ? (worker.load ?? next[idx].load) : undefined,
          facts: worker.facts ?? next[idx].facts,
          // Every worker view carries its current launch state; absent means cleared.
          launch_state: worker.launch_state,
          launch_error: worker.launch_error,
          // Likewise its policy: absent means none (cleared).
          policy: worker.policy,
          policy_refusing: worker.policy_refusing,
        };
        return next;
      });
    });
  }

  /** A machine's labels changed (fleet.update kind "machine_labels"). */
  applyMachineLabels(workerId: string, labels: string[]): void {
    this.live(() => this.setWorkers((list) => list.map((w) => (w.id === workerId ? { ...w, labels } : w))));
  }

  applyMachineGroups(groups: MachineGroup[]): void {
    this.live(() => this.setMachineGroups(groups));
  }

  async addLabel(workerId: string, label: string): Promise<void> {
    const res = await this.api.addMachineLabel(workerId, label);
    this.applyMachineLabels(res.worker_id, res.labels);
  }

  async removeLabel(workerId: string, label: string): Promise<void> {
    const res = await this.api.removeMachineLabel(workerId, label);
    this.applyMachineLabels(res.worker_id, res.labels);
  }

  /** Saves a group (new without id) and returns it as stored. */
  async saveGroup(group: { id?: string; name: string; worker_ids: string[] }): Promise<MachineGroup> {
    const g = await this.api.saveMachineGroup(group);
    this.live(() =>
      this.setMachineGroups((list) =>
        [...list.filter((x) => x.id !== g.id), g].sort((a, b) => a.name.localeCompare(b.name)),
      ),
    );
    return g;
  }

  async deleteGroup(id: string): Promise<void> {
    await this.api.deleteMachineGroup(id);
    this.live(() => this.setMachineGroups((list) => list.filter((g) => g.id !== id)));
  }

  upsertTask(task: Task): void {
    this.live(() => {
      this.setTasks((list) => {
        const idx = list.findIndex((t) => t.id === task.id);
        if (idx === -1) return [task, ...list];
        const next = [...list];
        next[idx] = { ...next[idx], ...task };
        return next;
      });
    });
  }

  setUsage(summary: UsageSummary): void {
    this.live(() => {
      this.setUsageSignal(summary);
    });
  }
}

export function basenamePath(p: string): string {
  if (!p) return '';
  if (p === '~') return '~';
  const cleaned = p.replace(/[\\/]+$/, '');
  const parts = cleaned.split(/[\\/]/);
  return parts[parts.length - 1] || cleaned;
}
