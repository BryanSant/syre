import { Match, Show, Switch, createMemo } from 'solid-js';
import type { SessionActivity } from '../../core/models/activity.models';
import type { ChatStatus } from '../../core/models/agent-chat.models';
import { Icon } from '../../shared/Icon';

export interface PillLook {
  label: string;
  cls: string;
  dot: 'spin' | 'pulse' | 'solid' | 'hollow' | 'pause' | 'brain' | 'wrench' | 'pen' | 'check';
}

export function statusLook(status: ChatStatus | string): PillLook {
  switch (status) {
    case 'starting':
      return { label: 'Starting', cls: 'text-[var(--sy-blue)] bg-[var(--sy-blue-soft)]', dot: 'pulse' };
    case 'working':
      return { label: 'Working', cls: 'text-[var(--sy-blue)] bg-[var(--sy-blue-soft)]', dot: 'wrench' };
    case 'awaiting_decision':
      return { label: 'Awaiting decision', cls: 'text-[var(--sy-amber)] bg-[var(--sy-amber-soft)]', dot: 'pulse' };
    case 'done':
      return { label: 'Done', cls: 'text-[var(--sy-green)] bg-[var(--sy-green-soft)]', dot: 'check' };
    case 'failed':
      return { label: 'Failed', cls: 'text-[var(--sy-red)] bg-[var(--sy-red-soft)]', dot: 'solid' };
    case 'cancelled':
      return { label: 'Cancelled', cls: 'text-[var(--sy-text-secondary)] bg-[var(--sy-raised)]', dot: 'hollow' };
    case 'suspended':
      return { label: 'Suspended', cls: 'text-[var(--sy-violet)] bg-[var(--sy-violet-soft)]', dot: 'pause' };
    case 'dormant':
      return { label: 'Dormant', cls: 'text-[var(--sy-text-muted)] bg-[var(--sy-raised)]', dot: 'hollow' };
    case 'released':
      return { label: 'Released', cls: 'text-[var(--sy-text-secondary)] bg-[var(--sy-raised)]', dot: 'hollow' };
    default:
      return { label: 'Ready', cls: 'text-[var(--sy-text-secondary)] bg-[var(--sy-raised)]', dot: 'hollow' };
  }
}

/**
 * Fine-grained pill look and detail from SessionActivity while a turn is active,
 * keeping the chat header consistent with Queue. Falls back to statusLook when
 * no live activity is reported.
 */
export function activityPillLook(
  status: ChatStatus | string,
  activity: SessionActivity | null | undefined,
  fallbackSubtitle = '',
): { look: PillLook; detail: string } {
  if (status === 'working' && activity) {
    switch (activity.state) {
      case 'thinking':
        return {
          look: {
            label: 'Thinking',
            cls: 'text-[var(--sy-thinking-pink)] bg-[var(--sy-thinking-pink-soft)]',
            dot: 'brain',
          },
          detail: '',
        };
      case 'speaking':
        return {
          look: {
            label: 'Outputting',
            cls: 'text-[var(--sy-green)] bg-[var(--sy-green-soft)]',
            dot: 'pen',
          },
          detail: activity.tokens_per_sec ? `${Math.round(activity.tokens_per_sec)} tok/s` : '',
        };
      case 'working':
        if (activity.waiting) {
          return {
            look: {
              label: 'Waiting on sub-agents',
              cls: 'text-[var(--sy-text-secondary)] bg-[var(--sy-raised)]',
              dot: 'spin',
            },
            detail: '',
          };
        }
        return {
          look: statusLook('working'),
          detail: activity.summary || activity.label || activity.tool || fallbackSubtitle,
        };
      case 'asking':
        return {
          look: statusLook('awaiting_decision'),
          detail: activity.label || '',
        };
    }
  }
  return { look: statusLook(status), detail: status === 'working' ? fallbackSubtitle : '' };
}

/** Bottom-of-transcript spinner line derived from SessionActivity, falling back to subtitle. */
export function activityTranscriptSubtitle(
  activity: SessionActivity | null | undefined,
  fallback = '',
): string {
  if (!activity) return fallback;
  switch (activity.state) {
    case 'thinking':
      return 'Thinking…';
    case 'speaking':
      return activity.tokens_per_sec
        ? `Outputting · ${Math.round(activity.tokens_per_sec)} tok/s`
        : 'Outputting…';
    case 'working':
      if (activity.waiting) return 'Waiting on sub-agents';
      return activity.summary || activity.label || activity.tool || fallback;
    default:
      return fallback;
  }
}

export interface StatusPillProps {
  status?: ChatStatus | string;
  subtitle?: string;
  activity?: SessionActivity | null;
  compact?: boolean;
  testId?: string;
  class?: string;
}

/** Chat status pill: starting, thinking, working (+ latest tool), outputting, awaiting decision, done, failed, cancelled. */
export function StatusPill(props: StatusPillProps) {
  const status = () => props.status ?? 'idle';
  const resolved = createMemo(() => activityPillLook(status(), props.activity, props.subtitle ?? ''));
  const compact = () => !!props.compact;

  return (
    <span class={['inline-flex min-w-0', props.class]} data-testid={props.testId ?? 'status-pill'}>
      <span
        class={[
          'inline-flex items-center gap-1.5 min-w-0 rounded-full font-medium',
          resolved().look.cls,
          {
            'px-2.5 py-1 fs-11.5': !compact(),
            'px-2 py-0.5 fs-10.5': compact(),
          },
        ]}
        data-status={status()}
        data-activity={props.activity?.state ?? undefined}
      >
        <Switch
          fallback={
            <span
              class="h-1.5 w-1.5 rounded-full border border-current shrink-0"
              aria-hidden="true"
            />
          }
        >
          <Match when={resolved().look.dot === 'brain'}>
            <span class="sy-thinking-brain" data-testid="pill-brain">
              <Icon name="brain" size={compact() ? 11 : 13} />
            </span>
          </Match>
          <Match when={resolved().look.dot === 'wrench'}>
            <span class="sy-working-wrench" data-testid="pill-wrench">
              <Icon name="wrench" size={compact() ? 11 : 13} />
            </span>
          </Match>
          <Match when={resolved().look.dot === 'pen'}>
            <span class="sy-writing-pen" data-testid="pill-pen">
              <Icon name="edit" size={compact() ? 11 : 13} />
            </span>
          </Match>
          <Match when={resolved().look.dot === 'check'}>
            <span class="inline-flex shrink-0" data-testid="pill-check">
              <Icon name="check" size={compact() ? 11 : 12} />
            </span>
          </Match>
          <Match when={resolved().look.dot === 'spin'}>
            <span
              class="sy-spinner shrink-0"
              style={{ width: '9px', height: '9px' }}
              aria-hidden="true"
            />
          </Match>
          <Match when={resolved().look.dot === 'pulse'}>
            <span
              class="h-1.5 w-1.5 rounded-full bg-current sy-pulse shrink-0"
              aria-hidden="true"
            />
          </Match>
          <Match when={resolved().look.dot === 'solid'}>
            <span class="h-1.5 w-1.5 rounded-full bg-current shrink-0" aria-hidden="true" />
          </Match>
          <Match when={resolved().look.dot === 'pause'}>
            <svg class="shrink-0" width="8" height="8" viewBox="0 0 8 8" aria-hidden="true">
              <rect x="1" y="1" width="2" height="6" rx="0.5" fill="currentColor" />
              <rect x="5" y="1" width="2" height="6" rx="0.5" fill="currentColor" />
            </svg>
          </Match>
        </Switch>
        <span class="shrink-0">{resolved().look.label}</span>
        <Show when={resolved().detail}>
          {(detail) => (
            <span class="truncate font-normal opacity-80 max-w-[260px]">· {detail()}</span>
          )}
        </Show>
      </span>
    </span>
  );
}

export default StatusPill;
