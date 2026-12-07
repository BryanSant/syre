import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { SessionActivity } from '../../core/models/activity.models';
import { ChatStatus } from '../../core/models/agent-chat.models';
import { IconComponent } from '../../shared/icon.component';

interface PillLook {
  label: string;
  cls: string;
  dot: 'spin' | 'pulse' | 'solid' | 'hollow' | 'pause' | 'brain' | 'wrench' | 'check';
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
          look: { label: 'Thinking', cls: 'text-[var(--sy-thinking-pink)] bg-[var(--sy-thinking-pink-soft)]', dot: 'brain' },
          detail: '',
        };
      case 'speaking':
        return {
          look: { label: 'Outputting', cls: 'text-[var(--sy-green)] bg-[var(--sy-green-soft)]', dot: 'pulse' },
          detail: activity.tokens_per_sec ? `${Math.round(activity.tokens_per_sec)} tok/s` : '',
        };
      case 'working':
        if (activity.waiting) {
          return {
            look: { label: 'Waiting on sub-agents', cls: 'text-[var(--sy-text-secondary)] bg-[var(--sy-raised)]', dot: 'spin' },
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
export function activityTranscriptSubtitle(activity: SessionActivity | null | undefined, fallback = ''): string {
  if (!activity) return fallback;
  switch (activity.state) {
    case 'thinking':
      return 'Thinking…';
    case 'speaking':
      return activity.tokens_per_sec ? `Outputting · ${Math.round(activity.tokens_per_sec)} tok/s` : 'Outputting…';
    case 'working':
      if (activity.waiting) return 'Waiting on sub-agents';
      return activity.summary || activity.label || activity.tool || fallback;
    default:
      return fallback;
  }
}

/** Chat status pill: starting, thinking, working (+ latest tool), outputting, awaiting decision, done, failed, cancelled. */
@Component({
  selector: 'sy-status-pill',
  standalone: true,
  imports: [IconComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { class: 'inline-flex min-w-0' },
  template: `
    <span
      class="inline-flex items-center gap-1.5 min-w-0 rounded-full font-medium"
      [class]="resolved().look.cls"
      [class.px-2.5]="!compact()"
      [class.py-1]="!compact()"
      [class.fs-11.5]="!compact()"
      [class.px-2]="compact()"
      [class.py-0.5]="compact()"
      [class.fs-10.5]="compact()"
      [attr.data-status]="status()"
      [attr.data-activity]="activity()?.state ?? null"
    >
      @switch (resolved().look.dot) {
        @case ('brain') {
          <span class="sy-thinking-brain" data-testid="pill-brain">
            <app-icon name="brain" [size]="compact() ? 11 : 13" />
          </span>
        }
        @case ('wrench') {
          <span class="sy-working-wrench" data-testid="pill-wrench">
            <app-icon name="wrench" [size]="compact() ? 11 : 13" />
          </span>
        }
        @case ('check') {
          <app-icon name="check" [size]="compact() ? 11 : 12" class="shrink-0" data-testid="pill-check" />
        }
        @case ('spin') {
          <span class="sy-spinner shrink-0" style="width: 9px; height: 9px" aria-hidden="true"></span>
        }
        @case ('pulse') {
          <span class="h-1.5 w-1.5 rounded-full bg-current sy-pulse shrink-0" aria-hidden="true"></span>
        }
        @case ('solid') {
          <span class="h-1.5 w-1.5 rounded-full bg-current shrink-0" aria-hidden="true"></span>
        }
        @case ('pause') {
          <svg class="shrink-0" width="8" height="8" viewBox="0 0 8 8" aria-hidden="true">
            <rect x="1" y="1" width="2" height="6" rx="0.5" fill="currentColor" />
            <rect x="5" y="1" width="2" height="6" rx="0.5" fill="currentColor" />
          </svg>
        }
        @default {
          <span class="h-1.5 w-1.5 rounded-full border border-current shrink-0" aria-hidden="true"></span>
        }
      }
      <span class="shrink-0">{{ resolved().look.label }}</span>
      @if (resolved().detail) {
        <span class="truncate font-normal opacity-80 max-w-[260px]">· {{ resolved().detail }}</span>
      }
    </span>
  `,
})
export class StatusPillComponent {
  readonly status = input<ChatStatus | string>('idle');
  readonly subtitle = input('');
  readonly activity = input<SessionActivity | null | undefined>(null);
  readonly compact = input(false);
  readonly resolved = computed(() => activityPillLook(this.status(), this.activity(), this.subtitle()));
  readonly look = computed(() => this.resolved().look);
}
