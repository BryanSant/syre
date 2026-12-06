import { ChangeDetectionStrategy, Component, DestroyRef, computed, effect, inject, input, signal, untracked } from '@angular/core';
import { BackgroundJob } from '../../core/models/activity.models';
import { BackgroundJobsComponent } from '../../features/chat/background-jobs/background-jobs.component';
import { SubagentTranscriptComponent } from '../../features/chat/background-jobs/subagent-transcript.component';
import { ChatTranscriptComponent } from '../../features/chat/transcript/chat-transcript.component';
import { ActivityStore } from '../../core/state/activity.store';
import { OBSERVED_RENEW_MS, ObservedTranscriptStore } from '../../core/state/observed-transcript.store';
import { ViewUiStore } from '../view-ui.store';

/**
 * An observed session's live transcript, read-only (SYR-XHAHC): prompts, replies and tool
 * calls as the agent writes them to its own session file, relayed within a couple of
 * seconds. When a sub-agent is focused (from the Work Queue or the background-jobs dock),
 * shows the sub-agent's live transcript with a one-click return to main.
 */
@Component({
  selector: 'sy-observed-transcript',
  standalone: true,
  imports: [BackgroundJobsComponent, ChatTranscriptComponent, SubagentTranscriptComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (view(); as v) {
      @if (v.loading) {
        <div class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]" role="status">Reading the session's transcript…</div>
      } @else if (!v.available) {
        <div class="h-full flex items-center justify-center p-6" data-testid="observed-transcript-unavailable">
          <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-text-secondary)]">
            <span class="block font-medium text-[var(--sy-text)]">Transcript unavailable</span>
            {{ v.reason || 'The machine running this session can not provide its transcript.' }}
          </p>
        </div>
      } @else {
        <div class="h-full flex flex-col min-h-0" data-testid="observed-transcript">
          <p class="m-0 shrink-0 px-4 py-1.5 fs-11 text-[var(--sy-text-muted)] border-b border-[var(--sy-hairline)]">
            Read-only: relayed from the agent's own session file{{ v.truncated ? ' (latest part only)' : '' }}. Steer it from its own app or terminal, or Adopt it into Syre.
          </p>
          @if (focusedJobId(); as subId) {
            <sy-subagent-transcript
              class="flex-1 min-h-0"
              sessionKind="task"
              [sessionId]="taskId()"
              [jobId]="subId"
              [job]="focusedJob()"
              [agent]="agent()"
              (back)="focusSubagent(null)"
            />
          } @else {
            <sy-chat-transcript class="flex-1 min-h-0" [items]="v.transcript.items" [status]="v.transcript.status" [agent]="agent()" [source]="{ scope: 'tasks', id: taskId() }" />
          }
          <sy-background-jobs
            class="shrink-0 px-4 sy-chat-channel w-full mx-auto"
            [activity]="activity()"
            sessionKind="task"
            [sessionId]="taskId()"
            [focusedJobId]="focusedJobId()"
            [canInspectTranscript]="true"
            (openSubagent)="focusSubagent($event)"
          />
        </div>
      }
    }
  `,
})
export class ObservedTranscriptComponent {
  private readonly store = inject(ObservedTranscriptStore);
  private readonly activityStore = inject(ActivityStore);
  private readonly ui = inject(ViewUiStore, { optional: true });
  readonly taskId = input.required<string>();
  readonly agent = input('');
  readonly view = computed(() => this.store.views()[this.taskId()]);
  readonly activity = computed(() => this.activityStore.forTask(this.taskId()));
  private readonly localFocused = signal<string | null>(null);
  private readonly lastJob = signal<BackgroundJob | null>(null);

  readonly focusedJobId = computed(() => (this.ui ? (this.ui.focusedSubagent()[this.taskId()] ?? null) : this.localFocused()));
  readonly focusedJob = computed(() => {
    const id = this.focusedJobId();
    if (!id) return null;
    const live = (this.activity()?.jobs ?? []).find((j) => j.id === id);
    if (live) return live;
    const prev = this.lastJob();
    return prev && prev.id === id ? prev : null;
  });

  constructor() {
    const destroyRef = inject(DestroyRef);
    let timer: ReturnType<typeof setInterval> | null = null;
    effect(() => {
      const id = this.focusedJobId();
      const live = id ? (this.activity()?.jobs ?? []).find((j) => j.id === id) : undefined;
      if (live) untracked(() => this.lastJob.set(live));
    });
    effect((onCleanup) => {
      const id = this.taskId();
      // untracked: load reads the views it updates; tracking them would reload (and drop
      // live events) on every change.
      untracked(() => void this.store.load(id));
      // While the tab is open, keep the machine's watch alive (and catch up after gaps).
      timer = setInterval(() => void this.store.load(id), OBSERVED_RENEW_MS);
      onCleanup(() => {
        if (timer) clearInterval(timer);
      });
    });
    destroyRef.onDestroy(() => {
      if (timer) clearInterval(timer);
    });
  }

  focusSubagent(jobId: string | null): void {
    if (this.ui) this.ui.focusSubagent(this.taskId(), jobId);
    else this.localFocused.set(jobId);
  }
}
