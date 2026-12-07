import { For, Show } from 'solid-js';
import {
  type ActivityNode,
  agentStateOfNode,
  isNodeFinished,
} from '../../../core/models/activity.models';
import { Icon } from '../../../shared/Icon';
import './BackgroundJobs.css';

export interface SubagentTabEntry {
  id: string;
  job: ActivityNode | null;
}

export interface SubagentTabStripProps {
  /** Opened sub-agent tabs for this parent session. */
  tabs: readonly SubagentTabEntry[];
  /** Currently active sub-agent id, or null when viewing the main session transcript. */
  activeId: string | null;
  onSelect: (jobId: string | null) => void;
  onClose: (jobId: string) => void;
}

function tabDotState(job: ActivityNode | null): 'thinking' | 'working' | 'speaking' | 'asking' | 'ended' {
  if (!job || isNodeFinished(job)) return 'ended';
  return agentStateOfNode(job.state);
}

function tabTitle(entry: SubagentTabEntry): string {
  return entry.job?.title || entry.job?.agent_type || 'Sub-agent';
}

/**
 * Secondary tab bar inside a parent session tab so the user can switch between the main
 * transcript and one or more inspected sub-agent transcripts without leaving the parent tab.
 */
export function SubagentTabStrip(props: SubagentTabStripProps) {
  return (
    <Show when={props.tabs.length > 0}>
      <div
        class="sy-subtabs"
        role="tablist"
        aria-label="Session and sub-agent transcripts"
        data-testid="subagent-tab-strip"
      >
        <button
          type="button"
          role="tab"
          aria-selected={props.activeId === null ? 'true' : 'false'}
          class={['sy-focusable sy-subtab', { 'sy-subtab-active': props.activeId === null }]}
          data-testid="subagent-tab-main"
          onClick={() => props.onSelect(null)}
        >
          <span>Main</span>
        </button>

        <For each={props.tabs} keyed={(t) => t.id}>
          {(t) => {
            const active = () => props.activeId === t().id;
            return (
              <div
                class={['sy-subtab-wrap', { 'sy-subtab-active': active() }]}
                data-testid="subagent-tab"
                data-subagent-id={t().id}
              >
                <button
                  type="button"
                  role="tab"
                  aria-selected={active() ? 'true' : 'false'}
                  class="sy-focusable sy-subtab sy-subtab-btn"
                  onClick={() => props.onSelect(t().id)}
                >
                  <span class="sy-sub-dot" data-state={tabDotState(t().job)} aria-hidden="true" />
                  <span class="truncate">{tabTitle(t())}</span>
                </button>
                <button
                  type="button"
                  class="sy-focusable sy-subtab-close"
                  aria-label={`Close ${tabTitle(t())}`}
                  data-testid="subagent-tab-close"
                  onClick={(ev) => {
                    ev.stopPropagation();
                    props.onClose(t().id);
                  }}
                >
                  <Icon name="close" size={10} />
                </button>
              </div>
            );
          }}
        </For>
      </div>
    </Show>
  );
}

export default SubagentTabStrip;
