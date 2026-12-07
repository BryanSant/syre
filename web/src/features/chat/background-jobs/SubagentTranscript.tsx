import {
  $PROXY,
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  createStore,
  reconcile,
  untrack,
} from 'solid-js';
import { useApp } from '../../../core/app-context';
import {
  type ActivityNode,
  type NodeDetail,
  agentStateOfNode,
  isNodeFinished,
} from '../../../core/models/activity.models';
import type { AgentChatEvent, ChatStatus } from '../../../core/models/agent-chat.models';
import {
  type TranscriptState,
  applyEvents,
  emptyTranscript,
} from '../../../core/state/chat-transcript';
import { Icon } from '../../../shared/Icon';
import { ChatTranscript } from '../transcript/ChatTranscript';
import { elapsedText } from './background-jobs-logic';
import './BackgroundJobs.css';

const SUBAGENT_REFRESH_MS = 2000;

function detailFingerprint(d: NodeDetail): string {
  const evs = d.events ?? [];
  const last = evs.length ? evs[evs.length - 1] : null;
  const tc = last?.tool_call;
  return [
    d.available ? '1' : '0',
    d.reason ?? '',
    d.prompt?.length ?? 0,
    d.events_truncated ? '1' : '0',
    evs.length,
    last?.seq ?? '',
    last?.kind ?? '',
    last?.text?.length ?? 0,
    tc?.id ?? '',
    tc?.status ?? '',
    tc?.output?.length ?? 0,
  ].join('|');
}

function syncTranscriptStore(target: TranscriptState, next: TranscriptState): void {
  if (target.lastSeq !== next.lastSeq) target.lastSeq = next.lastSeq;
  if (target.status !== next.status) target.status = next.status;
  if (target.subtitle !== next.subtitle) target.subtitle = next.subtitle;
  if (target.currentTurnId !== next.currentTurnId) target.currentTurnId = next.currentTurnId;
  if ($PROXY in target.items) {
    reconcile(next.items, 'key')(target.items);
  } else {
    target.items = next.items;
  }
}

export interface SubagentTranscriptProps {
  sessionKind: 'task' | 'chat';
  sessionId: string;
  jobId: string;
  job?: ActivityNode | null;
  agent?: string;
  /** Optional back handler; when omitted (e.g. inside a sub-tab strip), no back button is shown. */
  onBack?: () => void;
  class?: string;
}

/**
 * Full live transcript view for one sub-agent, reusing `ChatTranscript` with normalized
 * events from `GET /api/{chats,tasks}/{id}/nodes/{node}`. Reconciles items in place via a
 * draft-first store so 2s refreshes only repaint changed items and never flicker.
 */
export function SubagentTranscript(props: SubagentTranscriptProps) {
  const app = useApp();

  const [loading, setLoading] = createSignal(false);
  const [detail, setDetail] = createSignal<NodeDetail | null>(null);
  const [error, setError] = createSignal('');
  const [now, setNow] = createSignal(Date.now());
  const [transcriptStore, setTranscriptStore] = createStore<TranscriptState>(
    emptyTranscript('', 'working'),
  );

  let lastFp = '';
  let inFlight = false;
  let fetchGen = 0;

  const finished = createMemo(() => {
    const j = props.job;
    return !j || isNodeFinished(j);
  });

  const liveState = createMemo<'thinking' | 'working' | 'speaking' | 'asking' | 'ended'>(() => {
    const j = props.job;
    if (!j || isNodeFinished(j)) return 'ended';
    return agentStateOfNode(j.state);
  });

  const agentType = createMemo(() => detail()?.agent_type || props.job?.agent_type || '');
  const title = createMemo(() => props.job?.title || agentType() || 'Sub-agent');

  const statusLine = createMemo(() => {
    const j = props.job;
    if (!j) return 'finished';
    if (isNodeFinished(j)) {
      if (j.state === 'failed') return 'failed';
      if (j.state === 'killed') return 'stopped';
      return 'finished';
    }
    return j.label || liveState();
  });

  const elapsed = createMemo(() => {
    const j = props.job;
    if (!j) return '';
    const start = Date.parse(j.started_at || j.since || '');
    if (!start) return '';
    const end = j.ended_at ? Date.parse(j.ended_at) || now() : now();
    return elapsedText(end - start);
  });

  const chatStatus = createMemo<ChatStatus>(() => {
    const st = liveState();
    if (st === 'ended') return 'done';
    if (st === 'asking') return 'awaiting_decision';
    return 'working';
  });

  const liveSubtitle = createMemo(() => {
    const st = liveState();
    if (st === 'ended') return '';
    const j = props.job;
    return (
      j?.label ||
      (st === 'speaking' ? 'Writing reply…' : st === 'thinking' ? 'Thinking…' : 'Working…')
    );
  });

  const reconcileDetail = (d: NodeDetail | null, jid: string, status: ChatStatus, startedAt: string) => {
    const base = emptyTranscript(jid, status);
    if (!d?.available) {
      setTranscriptStore((draft) => syncTranscriptStore(draft, base));
      return;
    }
    const evs: AgentChatEvent[] = [];
    if (d.prompt) {
      evs.push({
        chat_id: jid,
        turn_id: 'prompt',
        seq: 0,
        kind: 'user_message',
        at: startedAt,
        message_id: 'sub-prompt',
        text: d.prompt,
      });
    }
    for (const ev of d.events ?? []) {
      evs.push({ ...ev, chat_id: jid, turn_id: ev.turn_id || 'sub' });
    }
    const next = applyEvents(base, evs);
    setTranscriptStore((draft) => syncTranscriptStore(draft, next));
  };

  const fetchDetail = async (kind: 'task' | 'chat', sid: string, jid: string, gen: number) => {
    if (inFlight) return;
    inFlight = true;
    const prev = untrack(() => detail());
    if (!prev) setLoading(true);
    try {
      const data = await app.api.nodeDetail(kind, sid, jid);
      if (gen !== fetchGen || props.sessionId !== sid || props.jobId !== jid) return;
      // Preserve an already-loaded transcript if a transient poll fails/times out.
      if (!data.available && prev?.available) return;
      const fp = detailFingerprint(data);
      if (fp === lastFp && prev) {
        setError('');
        return;
      }
      lastFp = fp;
      setDetail(data);
      setError('');
      const startedAt = untrack(() => props.job?.started_at) || new Date().toISOString();
      reconcileDetail(data, jid, untrack(() => chatStatus()), startedAt);
    } catch (e) {
      if (gen === fetchGen && props.sessionId === sid && props.jobId === jid && !prev?.available) {
        setError(e instanceof Error ? e.message : String(e));
      }
    } finally {
      inFlight = false;
      if (gen === fetchGen) setLoading(false);
    }
  };

  // Keep transcriptStore status in sync when the sub-agent finishes without a new payload.
  createEffect(
    () => chatStatus(),
    (st) => {
      setTranscriptStore((draft) => {
        if (draft.status !== st) draft.status = st;
      });
    },
  );

  createEffect(
    () => ({ kind: props.sessionKind, sid: props.sessionId, jid: props.jobId }),
    ({ kind, sid, jid }) => {
      if (!sid || !jid) return;
      const gen = ++fetchGen;
      inFlight = false;
      lastFp = '';
      setDetail(null);
      setError('');
      setTranscriptStore((draft) => syncTranscriptStore(draft, emptyTranscript(jid, untrack(() => chatStatus()))));
      void fetchDetail(kind, sid, jid, gen);
      const t = setInterval(() => {
        setNow(Date.now());
        if (!untrack(() => finished())) {
          void fetchDetail(kind, sid, jid, gen);
        }
      }, SUBAGENT_REFRESH_MS);
      return () => clearInterval(t);
    },
  );

  return (
    <div class={['flex flex-col min-h-0 h-full', props.class]}>
      <div
        class="shrink-0 flex items-center gap-2.5 px-4 py-2 bg-[var(--sy-surface-1)] border-b border-[var(--sy-hairline)] fs-12"
        data-testid="subagent-transcript-bar"
      >
        <Show when={props.onBack}>
          {(back) => (
            <button
              type="button"
              class="sy-btn sy-btn-sm shrink-0"
              data-testid="subagent-back"
              onClick={() => back()()}
            >
              <Icon name="chevron-right" size={12} class="rotate-180" />
              Back to main
            </button>
          )}
        </Show>
        <span class="sy-sub-dot" data-state={liveState()} aria-hidden="true" />
        <span class="font-medium text-[var(--sy-text)] truncate">{title()}</span>
        <Show when={agentType()}>
          {(t) => (
            <span class="px-1.5 py-0.5 rounded bg-[var(--sy-surface-2)] font-mono-ide fs-10.5 text-[var(--sy-text-muted)] shrink-0">
              {t()}
            </span>
          )}
        </Show>
        <Show when={statusLine()} fallback={<span class="flex-1" />}>
          {(line) => (
            <span class="flex-1 min-w-0 truncate fs-11.5 text-[var(--sy-text-secondary)] font-mono-ide">
              {line()}
            </span>
          )}
        </Show>
        <Show when={elapsed()}>
          {(age) => (
            <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0">{age()}</span>
          )}
        </Show>
      </div>

      <Switch>
        <Match when={loading() && !detail()}>
          <div
            class="flex-1 flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
            role="status"
          >
            Loading sub-agent transcript…
          </div>
        </Match>
        <Match when={error() && !detail()}>
          <div class="flex-1 flex items-center justify-center p-6">
            <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-red)]" role="alert">
              {error()}
            </p>
          </div>
        </Match>
        <Match when={detail()}>
          {(d) => (
            <Show
              when={d().available}
              fallback={
                <div
                  class="flex-1 flex items-center justify-center p-6"
                  data-testid="subagent-transcript-unavailable"
                >
                  <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-text-secondary)]">
                    <span class="block font-medium text-[var(--sy-text)]">
                      Sub-agent transcript unavailable
                    </span>
                    {d().reason || 'This sub-agent has not written any steps yet.'}
                  </p>
                </div>
              }
            >
              <Show when={d().events_truncated}>
                <p class="m-0 shrink-0 px-4 py-1 fs-11 text-[var(--sy-text-muted)] border-b border-[var(--sy-hairline)]">
                  Showing the latest steps of this sub-agent.
                </p>
              </Show>
              <ChatTranscript
                class="flex-1 min-h-0"
                items={transcriptStore.items}
                status={chatStatus()}
                subtitle={liveSubtitle()}
                thinking={liveState() === 'thinking'}
                agent={props.agent ?? ''}
                source={{
                  scope: props.sessionKind === 'chat' ? 'chats' : 'tasks',
                  id: props.sessionId,
                }}
              />
            </Show>
          )}
        </Match>
      </Switch>
    </div>
  );
}

export default SubagentTranscript;
