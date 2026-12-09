import { createMemo, type Accessor } from 'solid-js';
import {
  type ProjectGroup as ActivityProjectGroup,
  type SessionActivity,
  type SessionStall,
  type WorkItem as ActivityWorkItem,
  activeAgentNodes,
} from '../models/activity.models';
import type { Review, ReviewDecision, ReviewResult } from '../models/review.models';
import type { ApiClientService } from '../services/api-client.service';
import type { ActivityStore } from './activity.store';
import type { StallStore } from './stall.store';
import { activityFromChatStatus, activityFromTaskStatus, groupWork } from './activity-logic';
import type { ControlStore } from './control.store';
import type { FleetStore } from './fleet.store';
import type { OrchestratorStore } from './orchestrator.store';
import type { QuestionsStore } from './questions.store';
import type { TakenControlStore } from './taken-control.store';
import type { AgentChatStore } from './agent-chat.store';
import { terminalState } from '../../views/work/queue-logic';
import {
  SPINNER_WORDS,
  type SpinnerDetail,
  type SpinnerMachine,
  type SpinnerState,
  spinnerDetailOf,
  spinnerMachine,
  spinnerStateOf,
} from '../../shared/spinner-logic';
import {
  type ProjectGroup,
  type WorkColumn,
  type WorkItem,
  buildWorkItems,
  groupByProject,
  sessionStallLine,
} from './work-logic';

/** The spinner inputs for one work item. */
export interface ItemSpinner {
  state: SpinnerState;
  machines: SpinnerMachine[];
  coarse: boolean;
  tps?: number;
  /** The activity word shown next to it. */
  word: string;
  /** Shells and sub-agents (badge and orbiting dots). */
  detail?: SpinnerDetail | null;
}

/**
 * Selectors over every store for the mode UI: the work list (tasks and agent chats as
 * WorkItems), queue by project, the board, counts. Views read these instead of the
 * raw stores so richer sources (activity state, machine load, narration) can be swapped
 * in here.
 */
export class WorkStore {
  /**
   * Every task and agent chat grouped by project with counts (running / queued / awaiting decision /
   * blocked / done), each with its live activity and a never-blank narration line.
   */
  readonly projectGroups: Accessor<ActivityProjectGroup[]>;

  /** Every queue item by "task:<id>" / "chat:<id>". */
  readonly itemsByKey: Accessor<Record<string, ActivityWorkItem>>;

  /** Fleet-wide counts across all groups. */
  readonly totals: Accessor<{
    running: number;
    queued: number;
    awaiting_decision: number;
    blocked: number;
    done: number;
    failed: number;
  }>;

  /** Review decisions by task id (hub-stored, shared by every client). */
  readonly reviewed: Accessor<Record<string, string>>;

  readonly items: Accessor<WorkItem[]>;

  /**
   * The activity spinner for each item (ring state from activity + control, the machine's
   * load in the avatar): Work cards, Wall tiles, session headers.
   */
  readonly spinnerById: Accessor<Record<string, ItemSpinner>>;

  readonly byId: Accessor<Record<string, WorkItem>>;
  readonly live: Accessor<WorkItem[]>;
  readonly liveByProject: Accessor<ProjectGroup[]>;
  readonly reviews: Accessor<WorkItem[]>;
  readonly counts: Accessor<{
    working: number;
    queued: number;
    asking: number;
    held: number;
    review: number;
  }>;

  /** Board cells: column -> items, with Expedite pulled out as its own lane. */
  readonly board: Accessor<{
    columns: WorkColumn[];
    expedite: Record<WorkColumn, WorkItem[]>;
    lanes: Array<{ key: string; name: string; cells: Record<WorkColumn, WorkItem[]> }>;
  }>;

  constructor(
    private readonly fleet: FleetStore,
    private readonly orch: OrchestratorStore,
    private readonly agentChat: AgentChatStore,
    private readonly questions: QuestionsStore,
    private readonly control: ControlStore,
    private readonly taken: TakenControlStore,
    private readonly activity: ActivityStore,
    private readonly stalls: StallStore,
    private readonly api: ApiClientService,
  ) {
    this.projectGroups = createMemo<ActivityProjectGroup[]>(() => {
      const byKey = this.activity.byKey();
      const tax = { projects: this.fleet.projects(), repos: this.fleet.repos() };
      return groupWork({
        ...tax,
        workers: this.fleet.workersById(),
        tasks: this.fleet.tasks(),
        chats: this.orch.sessions(),
        activityOf: (key) => byKey[key],
      });
    });

    this.itemsByKey = createMemo(() => {
      const out: Record<string, ActivityWorkItem> = {};
      for (const g of this.projectGroups()) for (const it of g.items) out[`${it.kind}:${it.id}`] = it;
      return out;
    });

    this.totals = createMemo(() => {
      const t = { running: 0, queued: 0, awaiting_decision: 0, blocked: 0, done: 0, failed: 0 };
      for (const g of this.projectGroups()) {
        for (const k of Object.keys(t) as (keyof typeof t)[]) t[k] += g.counts[k];
      }
      return t;
    });

    this.reviewed = createMemo(() => {
      const out: Record<string, string> = {};
      for (const r of Object.values(this.fleet.reviews())) if (r.task_id && r.decision) out[r.task_id] = r.decision;
      return out;
    });

    // Built without the stall clock, so its 15-second tick only redoes the "now" lines.
    const built = createMemo<WorkItem[]>(() => {
      const summaries = this.agentChat.chatSummaries();
      // Re-evaluate when Take Control changes.
      this.taken.takenControl();
      const narrated = this.itemsByKey();
      return buildWorkItems({
        tasks: this.fleet.tasks(),
        chats: this.orch.sessions(),
        workers: this.fleet.workersById(),
        projects: this.fleet.projects(),
        repos: this.fleet.repos(),
        questions: this.questions.all(),
        holds: this.control.holds(),
        interactive: (id) => this.taken.isInteractive(id),
        reviewed: this.reviewed(),
        chatStatus: (id) => summaries[id]?.status,
        chatNow: (id) => summaries[id]?.subtitle ?? '',
        hasActiveAgents: (key) => {
          const a = narrated[key]?.activity ?? this.activity.byKey()[key];
          return activeAgentNodes(a).length > 0;
        },
      });
    });

    this.items = createMemo<WorkItem[]>(() => {
      const narrated = this.itemsByKey();
      // Queue says what it is doing now: the orchestrator's narration or the live activity;
      // a quiet, waiting, interrupted or stalled session says that instead (stall handling).
      const now = this.stalls.now();
      return built().map((it) => {
        const stall = it.live ? this.stallOf(`${it.kind}:${it.id}`) : undefined;
        const line = sessionStallLine(stall, now);
        if (line) return { ...it, now: line, nowTitle: stall?.facts || line };
        const a = narrated[`${it.kind}:${it.id}`];
        if (!a || !it.live || (a.nowSource !== 'orchestrator' && a.nowSource !== 'activity') || !a.now) return it;
        return { ...it, now: a.now, nowTitle: a.nowTitle };
      });
    });

    this.spinnerById = createMemo(() => {
      const narrated = this.itemsByKey();
      const load = this.fleet.loadByWorker();
      const workers = this.fleet.workersById();
      const out: Record<string, ItemSpinner> = {};
      for (const it of this.items()) {
        const w = workers[it.workerId];
        const machines = w ? [spinnerMachine(w.name, load[w.id])] : [];
        if (it.sessionKind === 'terminal') {
          const t = it.live ? terminalState(it, this.taskActivity(it.id)) : { state: 'done' as const, now: 'closed' };
          out[it.id] = { state: t.state, machines, coarse: false, word: t.now };
          continue;
        }
        const a =
          narrated[`${it.kind}:${it.id}`]?.activity ??
          (it.kind === 'task' ? this.taskActivity(it.id) : this.chatActivity(it.id));
        const state = spinnerStateOf(a, it.control);
        out[it.id] = {
          state,
          machines,
          coarse: !!a?.coarse && it.observed,
          tps: a?.state === 'speaking' ? a.tokens_per_sec : undefined,
          word: SPINNER_WORDS[state],
          detail: spinnerDetailOf(a),
        };
      }
      return out;
    });

    this.byId = createMemo(() => {
      const m: Record<string, WorkItem> = {};
      for (const it of this.items()) m[it.id] = it;
      return m;
    });

    this.live = createMemo(() => this.items().filter((i) => i.live));
    this.liveByProject = createMemo<ProjectGroup[]>(() => groupByProject(this.live()));
    this.reviews = createMemo(() => this.items().filter((i) => i.column === 'review'));

    this.counts = createMemo(() => {
      let working = 0;
      let queued = 0;
      let asking = 0;
      let held = 0;
      for (const it of this.live()) {
        if (it.column === 'queued') queued++;
        else if (it.column === 'awaiting_decision') asking++;
        else working++;
        if (it.control === 'HELD' || it.control === 'SUSPENDED') held++;
      }
      return { working, queued, asking, held, review: this.reviews().length };
    });

    this.board = createMemo(() => {
      const cols: WorkColumn[] = ['queued', 'running', 'awaiting_decision', 'review', 'done'];
      const empty = () => Object.fromEntries(cols.map((c) => [c, [] as WorkItem[]])) as Record<WorkColumn, WorkItem[]>;
      const exp = empty();
      const lanes = new Map<string, { key: string; name: string; cells: Record<WorkColumn, WorkItem[]> }>();
      for (const it of this.items()) {
        if (!it.column) continue;
        if (this.isExpedited(it.id) && it.column !== 'done') {
          exp[it.column].push(it);
          continue;
        }
        let lane = lanes.get(it.projectKey);
        if (!lane) {
          lane = { key: it.projectKey, name: it.projectName, cells: empty() };
          lanes.set(it.projectKey, lane);
        }
        lane.cells[it.column].push(it);
      }
      const sorted = [...lanes.values()].sort((a, b) => a.name.localeCompare(b.name));
      return { columns: cols, expedite: exp, lanes: sorted };
    });
  }

  /** A task's activity: the reported one, else a coarse one from its status. */
  taskActivity(taskId: string): SessionActivity | undefined {
    const a = this.activity.forTask(taskId);
    if (a) return a;
    const t = this.fleet.tasksById()[taskId];
    return t ? activityFromTaskStatus(t) : undefined;
  }

  /**
   * A session's stall record by "chat:<id>" / "task:<id>" (stall handling): a chat's own,
   * or the record of the chat backing a task.
   */
  stallOf(key: string): SessionStall | undefined {
    if (key.startsWith('chat:')) return this.stalls.forChat(key.slice(5));
    if (key.startsWith('task:')) return this.stalls.forTask(key.slice(5));
    return undefined;
  }

  /** A chat's activity: the reported one, else a coarse one from its status pill. */
  chatActivity(chatId: string): SessionActivity | undefined {
    const a = this.activity.forChat(chatId);
    if (a) return a;
    const c = this.orch.sessions().find((s) => s.id === chatId);
    return c ? activityFromChatStatus(c) : undefined;
  }

  bySid(sid: string): WorkItem | undefined {
    return this.items().find((i) => i.sid === sid || i.id === sid);
  }

  /** The hub's review of a task or chat (decision, what happened on GitHub, Expedite). */
  reviewOf(id: string): Review | undefined {
    const m = this.fleet.reviews();
    return m[`task:${id}`] ?? m[`chat:${id}`];
  }

  isExpedited(id: string): boolean {
    return !!this.reviewOf(id)?.expedite;
  }

  /** Whether the task or chat is pinned ("Keep"): history retention never compacts it. */
  isKept(id: string): boolean {
    const t = this.fleet.tasksById()[id];
    if (t) return !!t.keep;
    return !!this.orch.sessions().find((s) => s.id === id)?.keep;
  }

  /**
   * Approves or requests changes on finished work: the hub records it for every client,
   * reviews the task's pull request with gh and hands requested changes to the agent.
   */
  async review(id: string, decision: ReviewDecision, note?: string): Promise<ReviewResult> {
    const res = await this.api.reviewTask(id, decision, note);
    this.fleet.upsertReview(res.review);
    return res;
  }

  /** Puts a task or chat in (or takes it out of) the Expedite lane, on the hub. */
  async toggleExpedite(id: string): Promise<void> {
    const kind = this.fleet.tasksById()[id] ? 'task' : 'chat';
    const res = await this.api.setExpedite(kind, id, !this.isExpedited(id));
    this.fleet.upsertReview(res.review);
  }
}
