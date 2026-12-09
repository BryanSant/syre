import { For, Match, Show, Switch } from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { NoticeItem, PlanItem } from '../../../core/state/chat-transcript';
import { Icon } from '../../../shared/Icon';
import { MachineSwitchDivider } from '../switch/MachineSwitchDivider';
import { ActivityStamp } from './ActivityStamp';

/** Item renderers the transcript and the turn trace drawer share; `dense` is the drawer's size. */
export interface TranscriptPartProps {
  dense?: boolean;
}

/** A plan's steps with their state (done, in progress, to do). */
export function PlanCard(props: TranscriptPartProps & { plan: PlanItem }) {
  const app = useApp();
  const icon = () => (props.dense ? 14 : 16);
  return (
    <div
      class={[
        'bg-[var(--sy-surface-1)]',
        props.dense ? 'rounded-[var(--sy-radius-md)] px-3 py-2.5' : 'rounded-[var(--sy-radius-lg)] px-3.5 py-3',
      ]}
      data-testid="plan"
    >
      <div
        class={[
          'flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]',
          props.dense ? 'mb-1.5' : 'mb-2',
        ]}
      >
        <Icon name="list-todo" size={icon()} />
        <span>Plan</span>
        <Show when={app.chatActivityPref.showTimestamps()}>
          <ActivityStamp at={props.plan.at} showTime={true} class="ml-auto normal-case font-normal tracking-normal" />
        </Show>
      </div>
      <ul class={['m-0 p-0 list-none', props.dense ? 'space-y-1' : 'space-y-1.5']}>
        <For each={props.plan.items} keyed={false}>
          {(p) => (
            <li class={['flex items-start gap-2', props.dense ? 'fs-12' : 'fs-12.5']}>
              <span class="mt-0.5 shrink-0">
                <Switch
                  fallback={
                    <span
                      class={[
                        'mt-[3px] block rounded-full border border-[var(--sy-text-muted)]',
                        props.dense ? 'h-2 w-2' : 'h-2.5 w-2.5',
                      ]}
                      role="img"
                      aria-label="To do"
                    />
                  }
                >
                  <Match when={p().status === 'completed'}>
                    <span class="text-[var(--sy-green)]" role="img" aria-label="Done">
                      <Icon name="check-circle" size={icon()} />
                    </span>
                  </Match>
                  <Match when={p().status === 'in_progress'}>
                    <span
                      class="sy-spinner text-[var(--sy-blue)] mt-0.5"
                      style={{ width: props.dense ? '10px' : '11px', height: props.dense ? '10px' : '11px' }}
                      role="img"
                      aria-label="In progress"
                    />
                  </Match>
                </Switch>
              </span>
              <span
                class={['min-w-0 break-words', { 'text-[var(--sy-text-muted)] line-through': p().status === 'completed' }]}
              >
                {p().text}
              </span>
            </li>
          )}
        </For>
      </ul>
    </div>
  );
}

/** A muted note, or the divider of a machine switch. */
export function NoticeLine(props: TranscriptPartProps & { notice: NoticeItem }) {
  const app = useApp();
  return (
    <Show
      when={props.notice.switched}
      fallback={
        <div
          class={['flex min-w-0 items-start gap-1.5 fs-11.5 text-[var(--sy-text-muted)]', { 'px-1': props.dense }]}
          role="note"
          data-testid="chat-notice"
        >
          <Icon name="info" size={props.dense ? 14 : 16} class="mt-[2px] shrink-0" />
          <span class="min-w-0 flex-1 break-words">{props.notice.text}</span>
          <Show when={app.chatActivityPref.showTimestamps()}>
            <ActivityStamp at={props.notice.at} showTime={true} class="mt-[2px]" />
          </Show>
        </div>
      }
    >
      {(sw) => <MachineSwitchDivider detail={sw()} text={props.notice.text} />}
    </Show>
  );
}
