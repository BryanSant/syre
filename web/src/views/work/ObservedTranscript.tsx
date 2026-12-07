import { Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { ActivityNode } from '../../core/models/activity.models';
import { OBSERVED_RENEW_MS } from '../../core/state/observed-transcript.store';
import { BackgroundJobs } from '../../features/chat/background-jobs/BackgroundJobs';
import { SubagentTabStrip, type SubagentTabEntry } from '../../features/chat/background-jobs/SubagentTabStrip';
import { SubagentTranscript } from '../../features/chat/background-jobs/SubagentTranscript';
import { ChatTranscript } from '../../features/chat/transcript/ChatTranscript';

export interface ObservedTranscriptProps {
  taskId: string;
  agent?: string;
  class?: string;
}

/**
 * An observed session's live transcript, read-only (SYR-XHAHC): prompts, replies and tool
 * calls as the agent writes them to its own session file, relayed within a couple of
 * seconds. When a sub-agent is focused (from the Work Queue or the background-jobs dock),
 * opens it in a secondary sub-tab strip inside this session tab.
 */
export function ObservedTranscript(props: ObservedTranscriptProps) {
  const app = useApp();

  const view = createMemo(() => app.observed.views()[props.taskId]);
  const activity = createMemo(() => app.activity.forTask(props.taskId));
  const [cachedJobs, setCachedJobs] = createSignal<Record<string, ActivityNode>>({});
  const [openSubIds, setOpenSubIds] = createSignal<string[]>([]);

  const focusedJobId = createMemo(() => app.ui.focusedSubagent()[props.taskId] ?? null);
  const jobById = (id: string): ActivityNode | null => {
    const live = (activity()?.nodes ?? []).find((j) => j.id === id);
    if (live) return live;
    return cachedJobs()[id] ?? null;
  };
  const focusedJob = createMemo(() => {
    const id = focusedJobId();
    return id ? jobById(id) : null;
  });

  const subTabs = createMemo<SubagentTabEntry[]>(() =>
    openSubIds().map((id) => ({ id, job: jobById(id) })),
  );

  // Remember live node metadata so closed/finished sub-agent tabs keep their title.
  createEffect(
    () => activity()?.nodes ?? [],
    (nodes) => {
      if (!nodes.length) return;
      setCachedJobs((prev) => {
        let next = prev;
        for (const n of nodes) {
          if (n.kind === 'subagent' || n.kind === 'agent') {
            if (next === prev) next = { ...prev };
            next[n.id] = n;
          }
        }
        return next;
      });
    },
  );

  // Auto-add any focused sub-agent to the session's sub-tab strip.
  createEffect(
    () => focusedJobId(),
    (id) => {
      if (!id) return;
      setOpenSubIds((prev) => (prev.includes(id) ? prev : [...prev, id]));
    },
  );

  // Reset open sub-tabs when switching to a different parent task.
  createEffect(
    () => props.taskId,
    (id) => {
      setOpenSubIds([]);
      void app.observed.load(id);
      const timer = setInterval(() => void app.observed.load(id), OBSERVED_RENEW_MS);
      return () => clearInterval(timer);
    },
  );

  const focusSubagent = (jobId: string | null) => {
    app.ui.focusSubagent(props.taskId, jobId);
  };

  const closeSubTab = (jobId: string) => {
    const remaining = openSubIds().filter((id) => id !== jobId);
    setOpenSubIds(remaining);
    if (focusedJobId() === jobId) {
      focusSubagent(remaining.length ? remaining[remaining.length - 1] : null);
    }
  };

  return (
    <div class={['block h-full', props.class]}>
      <Show when={view()}>
        {(v) => (
          <Show
            when={!v().loading}
            fallback={
              <div
                class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
                role="status"
              >
                Reading the session&apos;s transcript…
              </div>
            }
          >
            <Show
              when={v().available}
              fallback={
                <div
                  class="h-full flex items-center justify-center p-6"
                  data-testid="observed-transcript-unavailable"
                >
                  <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-text-secondary)]">
                    <span class="block font-medium text-[var(--sy-text)]">
                      Transcript unavailable
                    </span>
                    {v().reason ||
                      'The machine running this session can not provide its transcript.'}
                  </p>
                </div>
              }
            >
              <div class="h-full flex flex-col min-h-0" data-testid="observed-transcript">
                <p class="m-0 shrink-0 px-4 py-1.5 fs-11 text-[var(--sy-text-muted)] border-b border-[var(--sy-hairline)]">
                  Read-only: relayed from the agent&apos;s own session file
                  {v().truncated ? ' (latest part only)' : ''}. Steer it from its own app or
                  terminal, or Adopt it into Syre.
                </p>
                <SubagentTabStrip
                  tabs={subTabs()}
                  activeId={focusedJobId()}
                  onSelect={focusSubagent}
                  onClose={closeSubTab}
                />
                <Show
                  when={focusedJobId()}
                  fallback={
                    <ChatTranscript
                      class="flex-1 min-h-0"
                      items={v().transcript.items}
                      status={v().transcript.status}
                      agent={props.agent ?? ''}
                      source={{ scope: 'tasks', id: props.taskId }}
                    />
                  }
                >
                  {(subId) => (
                    <SubagentTranscript
                      class="flex-1 min-h-0"
                      sessionKind="task"
                      sessionId={props.taskId}
                      jobId={subId()}
                      job={focusedJob()}
                      agent={props.agent ?? ''}
                    />
                  )}
                </Show>
                <BackgroundJobs
                  class="shrink-0 sy-chat-band"
                  activity={activity()}
                  sessionKind="task"
                  sessionId={props.taskId}
                  focusedJobId={focusedJobId()}
                  canInspectTranscript={true}
                  onOpenSubagent={focusSubagent}
                />
              </div>
            </Show>
          </Show>
        )}
      </Show>
    </div>
  );
}

export default ObservedTranscript;
