import { For, createMemo } from 'solid-js';
import { Icon } from '../../../shared/Icon';
import { Collapse } from '../../../shared/motion/Collapse';
import { ENTER_POP, createFlip } from '../../../shared/motion/motion';
import { SPINNER_WORDS } from '../../../shared/spinner-logic';
import { onTabListKeyDown } from '../../../shared/tablist-keys';
import { type SubagentDotState, subagentDotState } from './background-jobs-logic';
import type { SubagentTabEntry } from './subagent-tabs';
import './BackgroundJobs.css';

export interface SubagentTabStripProps {
  /** Opened sub-agent tabs for this parent session. */
  tabs: readonly SubagentTabEntry[];
  /** Currently active sub-agent id, or null when viewing the main session transcript. */
  activeId: string | null;
  /** The id of the panel the tabs show (`role="tabpanel"`), and the stem of the tabs' ids. */
  panelId: string;
  onSelect: (jobId: string | null) => void;
  onClose: (jobId: string) => void;
}

/** The DOM id of a tab in the strip whose panel is panelId (null: Main). */
export function subagentTabId(panelId: string, jobId: string | null): string {
  return jobId === null ? `${panelId}-main` : `${panelId}-sub-${jobId.replace(/[^\w-]/g, '_')}`;
}

function tabTitle(entry: SubagentTabEntry): string {
  return entry.job?.title || entry.job?.agent_type || 'Sub-agent';
}

function stateWord(s: SubagentDotState): string {
  return s === 'ended' ? 'finished' : SPINNER_WORDS[s];
}

/**
 * Secondary tab bar inside a parent session tab so the user can switch between the main
 * transcript and one or more inspected sub-agent transcripts without leaving the parent tab.
 *
 * A WAI-ARIA tab list like the work tabs: the tablist owns only its tabs (the close buttons
 * sit beside it, out of the tab order); the arrows, Home and End move between tabs and
 * choose, and Delete or Backspace closes the sub-agent tab in focus.
 */
export function SubagentTabStrip(props: SubagentTabStripProps) {
  const ownedIds = createMemo(() => props.tabs.map((t) => subagentTabId(props.panelId, t.id)).join(' '));
  let stripEl: HTMLDivElement | undefined;
  createFlip({
    host: () => stripEl,
    keys: () => props.tabs.map((t) => t.id),
    enter: ENTER_POP,
  });

  const onKeyDown = (ev: KeyboardEvent & { currentTarget: HTMLDivElement }) => {
    const tab = ev.target as HTMLElement;
    if (tab.getAttribute('role') !== 'tab') return;
    const id = tab.dataset['subagentId'];
    if ((ev.key === 'Delete' || ev.key === 'Backspace') && id) {
      ev.preventDefault();
      const strip = ev.currentTarget;
      props.onClose(id);
      // Focus follows to the tab now showing, once it has rendered.
      queueMicrotask(() =>
        strip.querySelector<HTMLElement>('[role="tab"][aria-selected="true"]')?.focus(),
      );
      return;
    }
    onTabListKeyDown(ev);
  };

  return (
    <Collapse open={props.tabs.length > 0} class="shrink-0">
      <div
        ref={(el) => {
          stripEl = el;
        }}
        class="sy-subtabs relative"
        data-testid="subagent-tab-strip"
        onKeyDown={onKeyDown}
      >
        <div
          class="sy-subtabs-list"
          role="tablist"
          aria-label="Session and sub-agent transcripts"
          aria-owns={ownedIds()}
        >
          <button
            type="button"
            role="tab"
            id={subagentTabId(props.panelId, null)}
            aria-selected={props.activeId === null ? 'true' : 'false'}
            aria-controls={props.panelId}
            tabindex={props.activeId === null ? 0 : -1}
            class={['sy-focusable sy-subtab', { 'sy-subtab-active': props.activeId === null }]}
            data-testid="subagent-tab-main"
            onClick={() => props.onSelect(null)}
          >
            <span>Main</span>
          </button>
        </div>

        <For each={props.tabs} keyed={(t) => t.id}>
          {(t) => {
            const active = () => props.activeId === t().id;
            const dot = () => subagentDotState(t().job);
            return (
              <div
                class={['sy-subtab-wrap', { 'sy-subtab-active': active() }]}
                data-flip-id={t().id}
                data-testid="subagent-tab"
                data-subagent-id={t().id}
              >
                <button
                  type="button"
                  role="tab"
                  id={subagentTabId(props.panelId, t().id)}
                  aria-selected={active() ? 'true' : 'false'}
                  aria-controls={props.panelId}
                  tabindex={active() ? 0 : -1}
                  class="sy-focusable sy-subtab sy-subtab-closable"
                  data-subagent-id={t().id}
                  onClick={() => props.onSelect(t().id)}
                >
                  <span class="sy-sub-dot" data-state={dot()} aria-hidden="true" />
                  <span class="truncate">{tabTitle(t())}</span>
                  <span class="sy-sr-only">({stateWord(dot())})</span>
                </button>
                <button
                  type="button"
                  class="sy-focusable sy-subtab-close"
                  tabindex={-1}
                  aria-label={`Close ${tabTitle(t())}`}
                  data-testid="subagent-tab-close"
                  onClick={() => props.onClose(t().id)}
                >
                  <Icon name="close" size={10} />
                </button>
              </div>
            );
          }}
        </For>
      </div>
    </Collapse>
  );
}

export default SubagentTabStrip;
