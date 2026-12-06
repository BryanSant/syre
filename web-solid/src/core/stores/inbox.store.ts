import { createStore, reconcile } from 'solid-js';
import type { ChatSession, Envelope, Task, Worker } from '../models/syre.models';
import type { QuestionView } from '../models/question.models';

export interface InboxSessionItem {
  id: string;
  sid: string;
  title: string;
  agent: string;
  machine: string;
  status: 'working' | 'asking' | 'review' | 'idle';
  now: string;
}

export interface InboxDecisionItem {
  id: string;
  sessionId: string;
  sid: string;
  agent: string;
  machine: string;
  prompt: string;
  options: readonly string[];
  kind: 'approval' | 'question' | 'review';
}

export interface InboxState {
  fleetPaused: boolean;
  workers: Worker[];
  sessions: InboxSessionItem[];
  decisions: InboxDecisionItem[];
  answeredIds: Record<string, string>;
}

export interface InboxStore {
  readonly state: InboxState;
  readonly workingCount: () => number;
  readonly pendingDecisions: () => InboxDecisionItem[];
  applyEnvelope(env: Envelope): void;
  seed(data: Partial<InboxState>): void;
  answerDecision(id: string, choice: string): void;
  toggleFleetPause(): void;
}

export function createInboxStore(): InboxStore {
  const [state, setState] = createStore<InboxState>({
    fleetPaused: false,
    workers: [],
    sessions: [],
    decisions: [],
    answeredIds: {},
  });

  return {
    state,

    workingCount: () => state.sessions.filter((s) => s.status === 'working').length,

    pendingDecisions: () => state.decisions.filter((d) => !(d.id in state.answeredIds)),

    applyEnvelope(env: Envelope) {
      if (env.type === 'snapshot' && env.payload && typeof env.payload === 'object') {
        const p = env.payload as {
          workers?: Worker[];
          tasks?: Task[];
          chats?: ChatSession[];
          questions?: QuestionView[];
          fleet_paused?: boolean;
        };
        setState((draft) => {
          if (typeof p.fleet_paused === 'boolean') draft.fleetPaused = p.fleet_paused;
          if (Array.isArray(p.workers)) {
            reconcile(p.workers, 'id')(draft.workers);
          }
          if (Array.isArray(p.chats)) {
            const mapped: InboxSessionItem[] = p.chats.map((c) => ({
              id: c.id,
              sid: c.sid || c.id.slice(0, 6),
              title: c.title || c.agent || 'Session',
              agent: c.agent || 'agent',
              machine: c.worker_id || 'local',
              status: c.status === 'working' ? 'working' : 'idle',
              now: c.status || 'idle',
            }));
            reconcile(mapped, 'id')(draft.sessions);
          }
          if (Array.isArray(p.questions)) {
            const pending: InboxDecisionItem[] = p.questions
              .filter((q) => q.status === 'open')
              .map((q) => ({
                id: q.id,
                sessionId: q.chat_id || q.task_id || q.id,
                sid: q.sid || q.id.slice(0, 6),
                agent: q.agent || 'agent',
                machine: q.worker_id || 'fleet',
                prompt: q.prompt || 'Agent needs input',
                options: q.options?.map((o) => o.label) ?? ['Approve', 'Reject'],
                kind: q.kind === 'permission' ? 'approval' : 'question',
              }));
            reconcile(pending, 'id')(draft.decisions);
          }
        });
      }
    },

    seed(data: Partial<InboxState>) {
      setState((draft) => {
        if (typeof data.fleetPaused === 'boolean') draft.fleetPaused = data.fleetPaused;
        if (data.workers) reconcile(data.workers, 'id')(draft.workers);
        if (data.sessions) reconcile(data.sessions, 'id')(draft.sessions);
        if (data.decisions) reconcile(data.decisions, 'id')(draft.decisions);
        if (data.answeredIds) draft.answeredIds = { ...data.answeredIds };
      });
    },

    answerDecision(id: string, choice: string) {
      setState((draft) => {
        draft.answeredIds[id] = choice;
      });
    },

    toggleFleetPause() {
      setState((draft) => {
        draft.fleetPaused = !draft.fleetPaused;
      });
    },
  };
}
