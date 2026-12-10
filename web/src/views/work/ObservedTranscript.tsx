import { Show, createEffect, createMemo, createUniqueId } from 'solid-js';
import { useApp } from '../../core/app-context';
import { OBSERVED_RENEW_MS } from '../../core/state/observed-transcript.store';
import { BackgroundJobs } from '../../features/chat/background-jobs/BackgroundJobs';
import { SubagentTabStrip, subagentTabId } from '../../features/chat/background-jobs/SubagentTabStrip';
import { createSubagentTabs } from '../../features/chat/background-jobs/subagent-tabs';
import { SubagentTranscript } from '../../features/chat/background-jobs/SubagentTranscript';
import { activityTranscriptSubtitle } from '../../features/chat/StatusPill';
import { ChatTranscript } from '../../features/chat/transcript/ChatTranscript';
import { SessionLinks } from '../../features/chat/transcript/SessionLinks';
import { TimestampsToggle } from '../../features/chat/transcript/TimestampsToggle';

export interface ObservedTranscriptProps {
  taskId: string;
  agent?: string;
  class?: string;
}

/**
 * An observed session's live transcript, read-only (SYR-XHAHC): prompts, replies and tool
 * calls as the agent writes them to its own session file, relayed within a couple of
 * seconds. When a sub-agent is focused (from the Work Pipeline or the background-jobs dock),
 * opens it in a secondary sub-tab strip inside this session tab.
 */
export function ObservedTranscript(props: ObservedTranscriptProps) {
  const app = useApp();

  const view = createMemo(() => app.observed.views()[props.taskId]);
  const activity = createMemo(() => app.activity.forTask(props.taskId));
  const focusedJobId = createMemo(() => app.ui.focusedSubagent()[props.taskId] ?? null);
  const focusSubagent = (jobId: string | null) => {
    app.ui.focusSubagent(props.taskId, jobId);
  };
  const subTabs = createSubagentTabs({
    parentId: () => props.taskId,
    nodes: () => activity()?.nodes,
    focusedId: focusedJobId,
    focus: focusSubagent,
  });
  const subPanelId = `sy-subpanel-${createUniqueId()}`;

  // Fetched once per task: the hub's live events keep it current. The memo holds the id
  // still while the row changes (a status, a title), which an effect does not: its compute
  // reruns, and its apply with it, whenever the item behind props.taskId is replaced, and a
  // refetch then could replace live events (a /clear's reset) with an older reply.
  const taskId = createMemo(() => props.taskId);
  createEffect(
    taskId,
    (id) => {
      void app.observed.load(id);
      const timer = setInterval(() => void app.observed.load(id), OBSERVED_RENEW_MS);
      return () => clearInterval(timer);
    },
  );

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
                <div class="shrink-0 flex items-center gap-2 px-4 py-1.5 fs-11 text-[var(--sy-text-muted)] border-b border-[var(--sy-hairline)]">
                  <p class="m-0 flex-1 min-w-0">
                    Read-only: relayed from the agent&apos;s own session file
                    {v().truncated ? ' (latest part only)' : ''}. Steer it from its own app or
                    terminal, or Adopt it into Syre.
                  </p>
                  <TimestampsToggle size={15} />
                </div>
                <SubagentTabStrip
                  tabs={subTabs.tabs()}
                  activeId={focusedJobId()}
                  panelId={subPanelId}
                  onSelect={focusSubagent}
                  onClose={subTabs.close}
                />
                <div
                  id={subPanelId}
                  role={subTabs.tabs().length ? 'tabpanel' : undefined}
                  aria-labelledby={
                    subTabs.tabs().length ? subagentTabId(subPanelId, focusedJobId()) : undefined
                  }
                  class="flex-1 min-h-0 flex flex-col"
                >
                  <Show
                    when={focusedJobId()}
                    fallback={
                      <ChatTranscript
                        class="flex-1 min-h-0"
                        items={v().transcript.items}
                        status={v().transcript.status}
                        subtitle={activityTranscriptSubtitle(activity())}
                        thinking={activity()?.state === 'thinking'}
                        speaking={activity()?.state === 'speaking'}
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
                        job={subTabs.focusedJob()}
                        agent={props.agent ?? ''}
                      />
                    )}
                  </Show>
                </div>
                <SessionLinks
                  class="shrink-0 sy-chat-band pt-1.5"
                  items={v().transcript.items}
                  source={{ scope: 'tasks', id: props.taskId }}
                />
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
