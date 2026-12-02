import { ChangeDetectionStrategy, Component, DestroyRef, ElementRef, computed, effect, inject, input, signal, untracked, viewChild } from '@angular/core';
import { AgentAccount } from '../../core/models/agent-chat.models';
import { alternativeAccounts } from '../../core/models/agent-usage';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { ExecutorStore } from '../../core/state/executor.store';
import { IconComponent } from '../../shared/icon.component';
import { ElicitationAnswer } from './transcript/elicitation-card.component';
import { ActivityStore } from '../../core/state/activity.store';
import { BackgroundJobsComponent } from './background-jobs/background-jobs.component';
import { ChatComposerComponent, ComposerSubmit } from './composer/chat-composer.component';
import { ComposerSelection, emptySelection, normalizeSelection } from './composer/composer-logic';
import { ReleasedBannerComponent } from './released-banner.component';
import { ReloginService } from './relogin.service';
import { ChatTranscriptComponent } from './transcript/chat-transcript.component';

/**
 * One agent chat outside the main chat view (a Command tab, a Wall tile): its live
 * transcript and composer (full composer in Command tabs, compact reply box in Wall
 * tiles). It watches the chat's events only while it is on screen.
 */
@Component({
  selector: 'sy-session-chat',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [BackgroundJobsComponent, ChatComposerComponent, ChatTranscriptComponent, IconComponent, ReleasedBannerComponent],
  host: { class: 'flex flex-col min-h-0' },
  template: `
    @if (session(); as s) {
      <sy-chat-transcript
        class="flex-1"
        [items]="transcript().items"
        [status]="transcript().status"
        [subtitle]="transcript().subtitle"
        [source]="{ scope: 'chats', id: s.id }"
        [agent]="s.agent || ''"
        [accountLabel]="account()?.label || s.account_id || ''"
        [workerId]="s.worker_id || ''"
        [accountId]="s.account_id || ''"
        [relogin]="account()?.auth?.relogin"
        [alternatives]="alternatives()"
        [compactedAt]="s.compacted_at"
        [compactedBefore]="s.compacted_before"
        [pager]="agentChat.pager(s.id)"
        (answer)="respond($event)"
        (retry)="agentChat.retry(s)"
        (switchAccount)="switchTo($event)"
        (keepWaiting)="agentChat.dismissError(s.id, $event)"
        (stop)="agentChat.cancel(s.id)"
      />
      @if (released()) {
        <div class="shrink-0" [class.px-4]="!compact()" [class.pb-3]="!compact()" [class.px-2.5]="compact()" [class.pb-2]="compact()">
          <sy-released-banner class="mx-auto" [class.sy-chat-channel]="!compact()" [chatId]="s.id" [sessionId]="s.agent_session_id || ''" [cwd]="s.cwd || ''" />
        </div>
      } @else if (compact()) {
        <form class="shrink-0 px-2.5 pb-2" (submit)="$event.preventDefault(); send()">
          <sy-background-jobs class="mx-auto" [activity]="activity()" sessionKind="chat" [sessionId]="s.id" />
          <div class="mx-auto flex items-end gap-2 rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] px-3 py-2 shadow-[var(--sy-shadow-composer)]">
            <label class="sy-sr-only" [attr.for]="inputId">Reply to {{ s.title || 'this agent' }}</label>
            <textarea
              #box
              [id]="inputId"
              rows="1"
              data-testid="session-reply"
              class="sy-chat-scale flex-1 resize-none bg-transparent fs-13 leading-relaxed text-[var(--sy-text)] placeholder:text-[var(--sy-text-muted)] outline-none max-h-32"
              [placeholder]="placeholder()"
              [disabled]="blocked()"
              [value]="draft()"
              (input)="draft.set($any($event.target).value)"
              (keydown)="onKey($event)"
            ></textarea>
            @if (busy()) {
              <button type="button" class="sy-icon-btn sy-icon-btn-sm sy-btn-danger" aria-label="Stop the turn" (click)="agentChat.cancel(s.id)">
                <app-icon name="stop" [size]="11" />
              </button>
            }
            <button type="submit" class="sy-send-btn !h-[max(1.75rem,var(--sy-hit))] !w-[max(1.75rem,var(--sy-hit))]" aria-label="Send reply" [disabled]="!draft().trim() || blocked()">
              <app-icon name="send-up" [size]="13" />
            </button>
          </div>
          @if (error()) {
            <p role="alert" class="mt-1 fs-11.5 text-[var(--sy-red)]">{{ error() }}</p>
          }
        </form>
      } @else {
        <div class="px-3 sm:px-4 pb-3 pt-2 shrink-0">
          <div class="sy-chat-channel mx-auto">
            @if (error()) {
              <div role="alert" class="mb-2 flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">
                <app-icon name="alert" [size]="13" />
                <span class="flex-1">{{ error() }}</span>
                <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Dismiss" (click)="agentChat.error.set('')">
                  <app-icon name="close" [size]="11" />
                </button>
              </div>
            }
            <sy-background-jobs [activity]="activity()" sessionKind="chat" [sessionId]="s.id" />
            <sy-chat-composer
              [accounts]="composerAccounts()"
              [(selection)]="selection"
              mode="agent"
              [busy]="busy()"
              [contextLocked]="true"
              [sessionId]="s.id"
              [placeholder]="placeholder()"
              approvalNote="Changes apply live when the agent supports it, otherwise from the next turn."
              [blockedReason]="blocked() ? 'Suspended: resume the chat to continue' : ''"
              (submitted)="submitComposer($event)"
              (stop)="agentChat.cancel(s.id)"
              (controlChange)="onControlChange($event)"
              (refreshAccounts)="accounts.refresh(selection().workerId)"
              (showRelogin)="showRelogin($event)"
            />
          </div>
        </div>
      }
    } @else {
      <p class="p-4 fs-12.5 text-[var(--sy-text-muted)]">This chat no longer exists.</p>
    }
  `,
})
export class SessionChatComponent {
  readonly chatId = input.required<string>();
  /** Tight padding and compact 1-line reply box for wall tiles. */
  readonly compact = input(false);

  readonly agentChat = inject(AgentChatStore);
  private readonly orch = inject(ExecutorStore);
  readonly accounts = inject(AgentAccountsStore);
  private readonly socket = inject(SyreSocketService);
  private readonly activityStore = inject(ActivityStore);
  private readonly relogin = inject(ReloginService);
  private readonly box = viewChild<ElementRef<HTMLTextAreaElement>>('box');
  readonly composer = viewChild(ChatComposerComponent);

  private static seq = 0;
  readonly inputId = `sy-session-reply-${++SessionChatComponent.seq}`;
  readonly draft = signal('');
  readonly selection = signal<ComposerSelection>(emptySelection());

  readonly session = computed(() => this.orch.sessions().find((s) => s.id === this.chatId()) ?? null);
  readonly transcript = computed(() => this.agentChat.transcript(this.chatId()));
  readonly activity = computed(() => this.activityStore.forChat(this.chatId()));
  readonly busy = computed(() => ['working', 'starting'].includes(this.transcript().status));
  readonly released = computed(() => this.transcript().status === 'released' || this.session()?.status === 'released');
  readonly blocked = computed(() => this.transcript().status === 'suspended' || this.released());
  readonly placeholder = computed(() =>
    this.blocked() ? 'Suspended: resume it to reply' : `Reply to ${this.session()?.agent || 'this agent'}…`,
  );
  readonly error = computed(() => this.agentChat.error());
  readonly composerAccounts = computed(() => this.accounts.accountsFor(this.selection().workerId));
  readonly account = computed<AgentAccount | null>(() => {
    const s = this.session();
    return s?.worker_id ? (this.accounts.find(s.worker_id, s.account_id || '') ?? null) : null;
  });
  readonly alternatives = computed(() => {
    const s = this.session();
    const a = this.account();
    return s?.worker_id && a ? alternativeAccounts(a, this.accounts.accountsFor(s.worker_id)) : [];
  });

  constructor() {
    // Follow the chat's live events while shown; load what we missed first.
    let stop: (() => void) | null = null;
    effect(() => {
      const id = this.chatId();
      untracked(() => {
        stop?.();
        stop = this.socket.watchChat(id);
        void this.agentChat.open(id);
      });
    });
    // Mirror the session's live account/model/effort/approval/cwd into the composer.
    effect(() => {
      const s = this.session();
      if (!s) return;
      const acct = s.worker_id ? (this.accounts.find(s.worker_id, s.account_id || '') ?? null) : null;
      const next: ComposerSelection = {
        workerId: s.worker_id || '',
        accountId: s.account_id || '',
        model: s.model || '',
        effort: s.effort || '',
        approvalMode: s.approval_mode || '',
        cwd: s.cwd || '~',
        branch: '',
      };
      untracked(() => this.selection.set(acct ? normalizeSelection(next, acct) : next));
    });
    inject(DestroyRef).onDestroy(() => stop?.());
  }

  focus(): void {
    if (this.compact()) this.box()?.nativeElement.focus();
    else this.composer()?.focus();
  }

  onKey(ev: KeyboardEvent): void {
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) {
      ev.preventDefault();
      this.send();
    }
  }

  send(): void {
    const s = this.session();
    const text = this.draft().trim();
    if (!s || !text || this.blocked()) return;
    if (this.agentChat.send(s, text)) this.draft.set('');
  }

  submitComposer(msg: ComposerSubmit): void {
    const s = this.session();
    if (!s || this.blocked()) return;
    const paths = msg.attachments.map((a) => a.remotePath);
    if (this.agentChat.send(s, msg.text, paths)) this.composer()?.clear();
  }

  onControlChange(change: Partial<ComposerSelection>): void {
    const s = this.session();
    if (!s) return;
    if (change.accountId && change.accountId !== s.account_id) {
      void this.agentChat.switchAccount(s.id, change.accountId);
    }
    this.agentChat.control(s.id, { model: change.model, effort: change.effort, approval_mode: change.approvalMode });
  }

  switchTo(acct: AgentAccount): void {
    const s = this.session();
    if (!s) return;
    const next = normalizeSelection(this.selection(), acct);
    this.selection.set(next);
    this.onControlChange({ accountId: acct.id, model: next.model, effort: next.effort, approvalMode: next.approvalMode });
  }

  showRelogin(a: AgentAccount): void {
    this.relogin.show({ workerId: this.selection().workerId, accountId: a.id, label: a.label, relogin: a.auth?.relogin });
  }

  respond(a: ElicitationAnswer): void {
    this.agentChat.respond(this.chatId(), a.elicitationId, { optionId: a.optionId, text: a.text, label: a.label });
  }
}
