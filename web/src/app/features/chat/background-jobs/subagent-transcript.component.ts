import { ChangeDetectionStrategy, Component, computed, effect, inject, input, output, signal, untracked } from '@angular/core';
import { ActivityNode, NodeDetail, isNodeFinished, agentStateOfNode } from '../../../core/models/activity.models';
import { AgentChatEvent, ChatStatus } from '../../../core/models/agent-chat.models';
import { ApiClientService } from '../../../core/services/api-client.service';
import { applyEvents, emptyTranscript } from '../../../core/state/chat-transcript';
import { IconComponent } from '../../../shared/icon.component';
import { ChatTranscriptComponent } from '../transcript/chat-transcript.component';
import { elapsedText } from './background-jobs-logic';

/** How often an active sub-agent's transcript refreshes (ms). */
const SUBAGENT_REFRESH_MS = 2000;

/**
 * Full live transcript view for one sub-agent (both Syre-owned chats and observed
 * external sessions). Reuses `<sy-chat-transcript>` with normalized events from
 * `GET /api/{chats,tasks}/{id}/nodes/{node}` so users can watch a running sub-agent
 * step-by-step and switch back to the main conversation with one click.
 */
@Component({
  selector: 'sy-subagent-transcript',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ChatTranscriptComponent, IconComponent],
  host: { class: 'flex flex-col min-h-0 h-full' },
  template: `
    <div class="shrink-0 flex items-center gap-2.5 px-4 py-2 bg-[var(--sy-surface-1)] border-b border-[var(--sy-hairline)] fs-12" data-testid="subagent-transcript-bar">
      <button
        type="button"
        class="sy-btn sy-btn-sm shrink-0"
        data-testid="subagent-back"
        (click)="back.emit()"
      >
        <app-icon name="arrow-left" [size]="12" />
        Back to main
      </button>
      <span class="sy-sub-dot" [attr.data-state]="liveState()" aria-hidden="true"></span>
      <span class="font-medium text-[var(--sy-text)] truncate">{{ title() }}</span>
      @if (agentType(); as t) {
        <span class="px-1.5 py-0.5 rounded bg-[var(--sy-surface-2)] font-mono-ide fs-10.5 text-[var(--sy-text-muted)] shrink-0">{{ t }}</span>
      }
      @if (statusLine(); as line) {
        <span class="flex-1 min-w-0 truncate fs-11.5 text-[var(--sy-text-secondary)] font-mono-ide">{{ line }}</span>
      } @else {
        <span class="flex-1"></span>
      }
      @if (elapsed(); as age) {
        <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0">{{ age }}</span>
      }
    </div>
    @if (loading() && !detail()) {
      <div class="flex-1 flex items-center justify-center fs-12 text-[var(--sy-text-muted)]" role="status">
        Loading sub-agent transcript…
      </div>
    } @else if (error() && !detail()) {
      <div class="flex-1 flex items-center justify-center p-6">
        <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
      </div>
    } @else if (detail(); as d) {
      @if (!d.available) {
        <div class="flex-1 flex items-center justify-center p-6" data-testid="subagent-transcript-unavailable">
          <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-text-secondary)]">
            <span class="block font-medium text-[var(--sy-text)]">Sub-agent transcript unavailable</span>
            {{ d.reason || 'This sub-agent has not written any steps yet.' }}
          </p>
        </div>
      } @else {
        @if (d.events_truncated) {
          <p class="m-0 shrink-0 px-4 py-1 fs-11 text-[var(--sy-text-muted)] border-b border-[var(--sy-hairline)]">
            Showing the latest steps of this sub-agent.
          </p>
        }
        <sy-chat-transcript
          class="flex-1 min-h-0"
          [items]="transcript().items"
          [status]="chatStatus()"
          [subtitle]="liveSubtitle()"
          [thinking]="liveState() === 'thinking'"
          [agent]="agent()"
          [source]="{ scope: sessionKind() === 'chat' ? 'chats' : 'tasks', id: sessionId() }"
        />
      }
    }
  `,
  styles: `
    .sy-sub-dot {
      flex: none;
      width: 9px;
      height: 9px;
      border-radius: 50%;
      border: 1.5px solid var(--sy-text-muted);
    }
    .sy-sub-dot[data-state='working'] {
      border-color: rgba(230, 232, 238, 0.25);
      border-top-color: var(--sy-blue);
      animation: sy-sub-spin 0.9s linear infinite;
    }
    .sy-sub-dot[data-state='thinking'] {
      border-color: var(--sy-thinking-pink);
      animation: sy-sub-pulse 1.8s ease-in-out infinite;
    }
    .sy-sub-dot[data-state='speaking'] {
      border-color: var(--sy-green);
      background: rgba(143, 224, 176, 0.35);
    }
    .sy-sub-dot[data-state='asking'] {
      border-color: var(--sy-amber);
      background: var(--sy-amber);
    }
    .sy-sub-dot[data-state='ended'] {
      border-color: var(--sy-text-muted);
      opacity: 0.6;
    }
    @keyframes sy-sub-spin {
      to {
        transform: rotate(360deg);
      }
    }
    @keyframes sy-sub-pulse {
      0%,
      100% {
        opacity: 0.45;
      }
      50% {
        opacity: 1;
      }
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-sub-dot {
        animation: none !important;
      }
    }
  `,
})
export class SubagentTranscriptComponent {
  readonly sessionKind = input.required<'task' | 'chat'>();
  readonly sessionId = input.required<string>();
  readonly jobId = input.required<string>();
  readonly job = input<ActivityNode | null | undefined>(null);
  readonly agent = input('');
  readonly back = output<void>();

  private readonly api = inject(ApiClientService);

  readonly loading = signal(false);
  readonly detail = signal<NodeDetail | null>(null);
  readonly error = signal('');
  readonly now = signal(Date.now());

  readonly finished = computed(() => {
    const j = this.job();
    return !j || isNodeFinished(j);
  });

  readonly liveState = computed<'thinking' | 'working' | 'speaking' | 'asking' | 'ended'>(() => {
    const j = this.job();
    if (!j || isNodeFinished(j)) return 'ended';
    return agentStateOfNode(j.state);
  });

  readonly title = computed(() => this.job()?.title || this.agentType() || 'Sub-agent');
  readonly agentType = computed(() => this.detail()?.agent_type || this.job()?.agent_type || '');

  readonly statusLine = computed(() => {
    const j = this.job();
    if (!j) return 'finished';
    if (isNodeFinished(j)) {
      if (j.state === 'failed') return 'failed';
      if (j.state === 'killed') return 'stopped';
      return 'finished';
    }
    return j.label || this.liveState();
  });

  readonly elapsed = computed(() => {
    const j = this.job();
    if (!j) return '';
    const start = Date.parse(j.started_at || j.since || '');
    if (!start) return '';
    const end = j.ended_at ? Date.parse(j.ended_at) || this.now() : this.now();
    return elapsedText(end - start);
  });

  readonly chatStatus = computed<ChatStatus>(() => {
    const st = this.liveState();
    if (st === 'ended') return 'done';
    if (st === 'asking') return 'awaiting_decision';
    return 'working';
  });

  readonly liveSubtitle = computed(() => {
    const st = this.liveState();
    if (st === 'ended') return '';
    const j = this.job();
    return j?.label || (st === 'speaking' ? 'Writing reply…' : st === 'thinking' ? 'Thinking…' : 'Working…');
  });

  readonly transcript = computed(() => {
    const d = this.detail();
    const base = emptyTranscript(this.jobId(), this.chatStatus());
    if (!d?.available) return base;
    const evs: AgentChatEvent[] = [];
    const startedAt = this.job()?.started_at || new Date().toISOString();
    if (d.prompt) {
      evs.push({
        chat_id: this.jobId(),
        turn_id: 'prompt',
        seq: 0,
        kind: 'user_message',
        at: startedAt,
        message_id: 'sub-prompt',
        text: d.prompt,
      });
    }
    for (const ev of d.events ?? []) {
      evs.push({ ...ev, chat_id: this.jobId(), turn_id: ev.turn_id || 'sub' });
    }
    return applyEvents(base, evs);
  });

  constructor() {
    effect((onCleanup) => {
      const kind = this.sessionKind();
      const sid = this.sessionId();
      const jid = this.jobId();
      if (!sid || !jid) return;
      untracked(() => {
        this.detail.set(null);
        this.error.set('');
      });
      void this.fetch(kind, sid, jid);
      const t = setInterval(() => {
        this.now.set(Date.now());
        if (!untracked(this.finished)) {
          void this.fetch(kind, sid, jid);
        }
      }, SUBAGENT_REFRESH_MS);
      onCleanup(() => clearInterval(t));
    });
  }

  private async fetch(kind: 'task' | 'chat', sid: string, jid: string): Promise<void> {
    if (!this.detail()) this.loading.set(true);
    try {
      const data = await this.api.nodeDetail(kind, sid, jid);
      if (this.sessionId() === sid && this.jobId() === jid) {
        this.detail.set(data);
        this.error.set('');
      }
    } catch (e) {
      if (this.sessionId() === sid && this.jobId() === jid) {
        this.error.set(e instanceof Error ? e.message : String(e));
      }
    } finally {
      this.loading.set(false);
    }
  }
}
