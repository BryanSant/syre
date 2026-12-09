import {
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  createStore,
  untrack,
} from 'solid-js';
import { useApp } from '../../../core/app-context';
import {
  type ActivityNode,
  type NodeDetail,
  isNodeFinished,
} from '../../../core/models/activity.models';
import type { AgentChatEvent, ChatStatus } from '../../../core/models/agent-chat.models';
import {
  type TranscriptState,
  applyEvents,
  emptyTranscript,
} from '../../../core/state/chat-transcript';
import { syncTranscriptDraft } from '../../../core/state/transcript-draft';
import { formatDuration } from '../../../shared/duration';
import { ChatTranscript } from '../transcript/ChatTranscript';
import {
  type SubagentDotState,
  detailFingerprint,
  subagentDotState,
} from './background-jobs-logic';
import './BackgroundJobs.css';

const SUBAGENT_REFRESH_MS = 2000;

export interface SubagentTranscriptProps {
  sessionKind: 'task' | 'chat';
  sessionId: string;
  jobId: string;
  job?: ActivityNode | null;
  agent?: string;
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
  /** The generation whose poll is in flight (one at a time), else -1. */
  let inFlightGen = -1;
  let fetchGen = 0;

  const finished = createMemo(() => {
    const j = props.job;
    return !j || isNodeFinished(j);
  });

  const liveState = createMemo<SubagentDotState>(() => subagentDotState(props.job));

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
    return formatDuration(end - start) || '0s';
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
      setTranscriptStore((draft) => syncTranscriptDraft(draft, base));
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
    setTranscriptStore((draft) => syncTranscriptDraft(draft, next));
  };

  /** Fetches the detail; false when it got no answer (it failed, or a poll was already in flight). */
  const fetchDetail = async (kind: 'task' | 'chat', sid: string, jid: string, gen: number): Promise<boolean> => {
    if (inFlightGen === gen) return false;
    inFlightGen = gen;
    const prev = untrack(() => detail());
    if (!prev) setLoading(true);
    try {
      const data = await app.api.nodeDetail(kind, sid, jid);
      if (gen !== fetchGen || props.sessionId !== sid || props.jobId !== jid) return true;
      // Preserve an already-loaded transcript if a transient poll fails/times out.
      if (!data.available && prev?.available) return true;
      const fp = detailFingerprint(data);
      if (fp === lastFp && prev) {
        setError('');
        return true;
      }
      lastFp = fp;
      setDetail(data);
      setError('');
      const startedAt = untrack(() => props.job?.started_at) || new Date().toISOString();
      reconcileDetail(data, jid, untrack(() => chatStatus()), startedAt);
      return true;
    } catch (e) {
      if (gen === fetchGen && props.sessionId === sid && props.jobId === jid && !prev?.available) {
        setError(e instanceof Error ? e.message : String(e));
      }
      return false;
    } finally {
      // A superseded poll must not free the slot of the one after it.
      if (inFlightGen === gen) inFlightGen = -1;
      if (gen === fetchGen) setLoading(false);
    }
  };

  // Held still while the job's row changes: an effect reruns its apply with its compute,
  // equal value or not, which would blank the transcript and restart its poll.
  const target = createMemo(
    () => ({ kind: props.sessionKind, sid: props.sessionId, jid: props.jobId }),
    { equals: (a, b) => a.kind === b.kind && a.sid === b.sid && a.jid === b.jid },
  );
  createEffect(
    target,
    ({ kind, sid, jid }) => {
      if (!sid || !jid) return;
      const gen = ++fetchGen;
      lastFp = '';
      setDetail(null);
      setError('');
      setTranscriptStore((draft) => syncTranscriptDraft(draft, emptyTranscript(jid, untrack(() => chatStatus()))));
      void fetchDetail(kind, sid, jid, gen);
      // Polls while the job runs, then once more after it finished for its last events.
      let fetchedFinished = untrack(() => finished());
      const t = setInterval(() => {
        setNow(Date.now());
        if (fetchedFinished) return;
        const done = untrack(() => finished());
        void fetchDetail(kind, sid, jid, gen).then((answered) => {
          if (answered && done) fetchedFinished = true;
        });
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
                speaking={liveState() === 'speaking'}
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
