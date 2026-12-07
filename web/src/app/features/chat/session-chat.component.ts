import { ChangeDetectionStrategy, Component, DestroyRef, ElementRef, computed, effect, inject, input, output, signal, untracked, viewChild } from '@angular/core';
import { AgentAccount } from '../../core/models/agent-chat.models';
import { alternativeAccounts } from '../../core/models/agent-usage';
import { ChatSession } from '../../core/models/syre.models';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { OrchestratorStore, isOrchestratorChat } from '../../core/state/orchestrator.store';
import { IconComponent } from '../../shared/icon.component';
import { ElicitationAnswer } from './transcript/elicitation-card.component';
import { ActivityStore } from '../../core/state/activity.store';
import { chatAlive } from '../../core/state/activity-logic';
import { FleetStore } from '../../core/state/fleet.store';
import { ViewUiStore } from '../../views/view-ui.store';
import { WorkTabsStore } from '../../views/work/work-tabs.store';
import { BackgroundJob } from '../../core/models/activity.models';
import { BackgroundJobsComponent } from './background-jobs/background-jobs.component';
import { SubagentTranscriptComponent } from './background-jobs/subagent-transcript.component';
import { ChatComposerComponent, ComposerSubmit } from './composer/chat-composer.component';
import { ComposerSelection, emptySelection, findModel, normalizeSelection } from './composer/composer-logic';
import {
  SlashCommandInvocation,
  buildChatSlashCommands,
  formatSlashHelp,
  matchOptionByQuery,
} from './composer/slash-commands';
import { ReleasedBannerComponent } from './released-banner.component';
import { ReloginService, reloginRequest } from './relogin.service';
import { activityTranscriptSubtitle } from './status-pill.component';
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
  imports: [BackgroundJobsComponent, ChatComposerComponent, ChatTranscriptComponent, IconComponent, ReleasedBannerComponent, SubagentTranscriptComponent],
  host: { class: 'flex flex-col min-h-0' },
  template: `
    @if (session(); as s) {
      @if (focusedJobId(); as subId) {
        <sy-subagent-transcript
          class="flex-1 min-h-0"
          sessionKind="chat"
          [sessionId]="s.id"
          [jobId]="subId"
          [job]="focusedJob()"
          [agent]="s.agent || ''"
          (back)="focusSubagent(null)"
        />
      } @else {
        <sy-chat-transcript
          class="flex-1"
          [items]="transcript().items"
          [status]="transcript().status"
          [subtitle]="displaySubtitle()"
          [thinking]="activity()?.state === 'thinking'"
          [source]="{ scope: 'chats', id: s.id }"
          [agent]="s.agent || ''"
          [accountLabel]="account()?.label || s.account_id || ''"
          [accountId]="s.account_id || ''"
          [alternatives]="alternatives()"
          [compactedAt]="s.compacted_at"
          [compactedBefore]="s.compacted_before"
          [pager]="agentChat.pager(s.id)"
          (answer)="respond($event)"
          (retry)="retryTurn()"
          (switchAccount)="switchTo($event)"
          (keepWaiting)="agentChat.dismissError(s.id, $event)"
          (stop)="stopTurn()"
        />
      }
      @if (released()) {
        <div class="shrink-0" [class.sy-chat-band]="!compact()" [class.pb-3]="!compact()" [class.px-2.5]="compact()" [class.pb-2]="compact()">
          <sy-released-banner [chatId]="s.id" [sessionId]="s.agent_session_id || ''" [cwd]="s.cwd || ''" />
        </div>
      } @else if (readOnly()) {
        <div class="shrink-0" [class.sy-chat-band]="!compact()" [class.pb-3]="!compact()" [class.pt-1]="!compact()" [class.px-2.5]="compact()" [class.pb-2]="compact()">
          <sy-background-jobs
            [activity]="activity()"
            sessionKind="chat"
            [sessionId]="s.id"
            [focusedJobId]="focusedJobId()"
            [canInspectTranscript]="!compact()"
            (openSubagent)="focusSubagent($event)"
          />
          <div
            class="flex items-center justify-between gap-2 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] px-3 py-1.5 fs-12 text-[var(--sy-text-secondary)]"
            data-testid="session-readonly-bar"
          >
            <span class="truncate">{{ readOnlyNote() }}</span>
            <button
              type="button"
              class="sy-btn sy-btn-sm shrink-0"
              data-testid="readonly-take-control"
              (click)="takeControl.emit()"
            >
              <app-icon name="hand" [size]="11" />
              Take control
            </button>
          </div>
        </div>
      } @else if (compact()) {
        <form class="shrink-0 px-2.5 pb-2" [class.sy-composer-slide-up]="animateComposer()" (submit)="$event.preventDefault(); send()">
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
              <button type="button" class="sy-icon-btn sy-icon-btn-sm sy-btn-danger" aria-label="Stop the turn" (click)="stopTurn()">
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
        <div class="sy-chat-band pb-3 pt-2 shrink-0" [class.sy-composer-slide-up]="animateComposer()">
          @if (error()) {
            <div role="alert" class="mb-2 flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">
              <app-icon name="alert" [size]="13" />
              <span class="flex-1">{{ error() }}</span>
              <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Dismiss" (click)="agentChat.error.set('')">
                <app-icon name="close" [size]="11" />
              </button>
            </div>
          }
          @if (dormant()) {
            <div role="status" class="mb-2 flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-1.5 fs-11.5 text-[var(--sy-text-muted)]" data-testid="dormant-banner">
              <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-text-muted)] opacity-60 shrink-0"></span>
              <span>Session dormant — no agent running. Send a message to revive.</span>
            </div>
          }
          <sy-background-jobs
            [activity]="activity()"
            sessionKind="chat"
            [sessionId]="s.id"
            [focusedJobId]="focusedJobId()"
            [canInspectTranscript]="!compact()"
            (openSubagent)="focusSubagent($event)"
          />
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
            [commands]="slashCommands()"
            (submitted)="submitComposer($event)"
            (command)="onSlashCommand($event)"
            (stop)="stopTurn()"
            (controlChange)="onControlChange($event)"
            (refreshAccounts)="accounts.refresh()"
            (showRelogin)="showRelogin($event)"
          />
        </div>
      }
    } @else {
      <p class="p-4 fs-12.5 text-[var(--sy-text-muted)]">This chat no longer exists.</p>
    }
  `,
  styles: `
    .sy-composer-slide-up {
      animation: sy-composer-slide-up 190ms cubic-bezier(0.2, 0.8, 0.2, 1) both;
    }
    @keyframes sy-composer-slide-up {
      from {
        opacity: 0;
        transform: translateY(14px);
      }
      to {
        opacity: 1;
        transform: translateY(0);
      }
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-composer-slide-up {
        animation: none;
      }
    }
  `,
})
export class SessionChatComponent {
  readonly chatId = input.required<string>();
  /** Tight padding and compact 1-line reply box for wall tiles. */
  readonly compact = input(false);
  /** Managed sessions open read-only (composer hidden) until the user takes control. */
  readonly readOnly = input(false);
  /** Subtle label shown in the read-only footer bar. */
  readonly readOnlyNote = input('Managed by Orchestrator · Read-only');
  /** Emitted when the user clicks Take control in the read-only footer bar. */
  readonly takeControl = output<void>();
  /** When hosted in a tab that supports in-place renaming, bare `/rename` triggers it. */
  readonly canInlineRename = input(false);
  /** Emitted when the user invokes `/rename` with no argument in a tab supporting inline rename. */
  readonly requestRename = output<void>();
  /** True after transitioning from readOnly -> interactive so the composer slides up. */
  readonly animateComposer = signal(false);

  readonly agentChat = inject(AgentChatStore);
  private readonly orch = inject(OrchestratorStore);
  private readonly fleet = inject(FleetStore);
  readonly accounts = inject(AgentAccountsStore);
  private readonly socket = inject(SyreSocketService);
  private readonly activityStore = inject(ActivityStore);
  private readonly relogin = inject(ReloginService);
  private readonly ui = inject(ViewUiStore, { optional: true });
  private readonly tabStore = inject(WorkTabsStore, { optional: true });
  private readonly box = viewChild<ElementRef<HTMLTextAreaElement>>('box');
  readonly composer = viewChild(ChatComposerComponent);
  readonly transcriptView = viewChild(ChatTranscriptComponent);

  readonly canRename = computed(() => !!this.session() && !isOrchestratorChat(this.session()));

  readonly slashCommands = computed(() =>
    buildChatSlashCommands({
      hasActiveChat: !!this.session(),
      canNewChat: !!this.ui,
      canRename: this.canRename(),
      canSwitchControls: true,
    }),
  );

  private static seq = 0;
  readonly inputId = `sy-session-reply-${++SessionChatComponent.seq}`;
  readonly draft = signal('');
  readonly selection = signal<ComposerSelection>(emptySelection());

  readonly session = computed(() => this.orch.sessions().find((s) => s.id === this.chatId()) ?? null);
  readonly transcript = computed(() => this.agentChat.transcript(this.chatId()));
  readonly activity = computed(() => this.activityStore.forChat(this.chatId()));
  private readonly localFocused = signal<string | null>(null);
  private readonly lastJob = signal<BackgroundJob | null>(null);
  readonly focusedJobId = computed(() => (this.ui ? (this.ui.focusedSubagent()[this.chatId()] ?? null) : this.localFocused()));
  readonly focusedJob = computed(() => {
    const id = this.focusedJobId();
    if (!id) return null;
    const live = (this.activity()?.jobs ?? []).find((j) => j.id === id);
    if (live) return live;
    const prev = this.lastJob();
    return prev && prev.id === id ? prev : null;
  });

  focusSubagent(jobId: string | null): void {
    if (this.ui) this.ui.focusSubagent(this.chatId(), jobId);
    else this.localFocused.set(jobId);
  }
  readonly displaySubtitle = computed(() => activityTranscriptSubtitle(this.activity(), this.transcript().subtitle));
  readonly busy = computed(() => ['working', 'starting'].includes(this.transcript().status));
  readonly turnRunning = computed(() => {
    const st = this.transcript().status;
    return st === 'working' || st === 'starting' || st === 'awaiting_decision';
  });
  /** Chat ID waiting to clear once its running turn finishes. */
  private readonly queuedClearChatId = signal<string | null>(null);
  readonly clearQueued = computed(() => {
    const id = this.session()?.id;
    return !!id && this.queuedClearChatId() === id && this.turnRunning();
  });
  readonly released = computed(() => this.transcript().status === 'released' || this.session()?.status === 'released');
  readonly blocked = computed(() => this.transcript().status === 'suspended' || this.released());
  readonly dormant = computed(() => {
    const s = this.session();
    if (!s || this.blocked() || this.busy() || this.transcript().status === 'awaiting_decision') return false;
    if (s.status === 'ready') return false;
    if (this.transcript().items.length === 0 && !s.agent_session_id) return false;
    return !chatAlive(s, this.fleet.workers());
  });
  readonly placeholder = computed(() =>
    this.blocked() ? 'Suspended: resume it to reply' : `Reply to ${this.session()?.agent || 'this agent'}…`,
  );
  readonly error = computed(() => this.agentChat.error());
  readonly composerAccounts = computed(() => this.accounts.accountsFor(this.selection().workerId));
  readonly account = computed<AgentAccount | null>(() => {
    const s = this.session();
    return s?.account_id ? (this.accounts.find(s.account_id) ?? null) : null;
  });
  readonly alternatives = computed(() => {
    const s = this.session();
    const a = this.account();
    return s?.worker_id && a ? alternativeAccounts(a, this.accounts.accountsFor(s.worker_id)) : [];
  });

  constructor() {
    effect(() => {
      const id = this.focusedJobId();
      const live = id ? (this.activity()?.jobs ?? []).find((j) => j.id === id) : undefined;
      if (live) untracked(() => this.lastJob.set(live));
    });
    // Follow the chat's live events while shown; load what we missed first.
    let stop: (() => void) | null = null;
    let prevChatId: string | null = null;
    effect(() => {
      const id = this.chatId();
      const switched = prevChatId !== null && prevChatId !== id;
      prevChatId = id;
      untracked(() => {
        if (switched) this.draft.set('');
        stop?.();
        stop = this.socket.watchChat(id);
        void this.agentChat.open(id);
      });
    });
    // Mirror the session's live account/model/effort/approval/cwd into the composer.
    effect(() => {
      const s = this.session();
      if (!s) return;
      const acct = s.account_id ? (this.accounts.find(s.account_id) ?? null) : null;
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
    // Fire or cancel a queued /clear when the running turn finishes.
    effect(() => {
      const queuedId = this.queuedClearChatId();
      const s = this.session();
      const st = this.transcript().status;
      if (!queuedId) return;
      if (!s || s.id !== queuedId) {
        untracked(() => this.queuedClearChatId.set(null));
        return;
      }
      if (st === 'working' || st === 'starting' || st === 'awaiting_decision') return;
      untracked(() => {
        this.queuedClearChatId.set(null);
        if (st === 'done' || st === 'idle' || st === 'ready') {
          void this.executeClear(s);
        } else {
          this.composer()?.showNotice('');
        }
      });
    });
    // Animate and focus the composer when transitioning from read-only -> interactive (Take control).
    let prevReadOnly = false;
    effect(() => {
      const ro = this.readOnly();
      if (prevReadOnly && !ro) {
        untracked(() => {
          this.animateComposer.set(true);
          queueMicrotask(() => this.focus());
        });
      } else if (ro) {
        untracked(() => this.animateComposer.set(false));
      }
      prevReadOnly = ro;
    });
    inject(DestroyRef).onDestroy(() => stop?.());
  }

  focus(): void {
    if (this.compact()) {
      const el = this.box()?.nativeElement;
      if (!el) return;
      el.focus();
      const end = el.value.length;
      el.setSelectionRange?.(end, end);
    } else {
      this.composer()?.focus();
    }
  }

  /** Focuses the prompt textarea if this chat has an active, unblocked prompt and is pinned to the bottom. */
  focusPromptIfPinned(): boolean {
    if (this.readOnly() || this.released() || this.blocked()) return false;
    const tv = this.transcriptView();
    if (tv && (!tv.stuck() || tv.findOpen())) return false;
    if (this.compact()) {
      const el = this.box()?.nativeElement;
      if (!el) return false;
      el.focus();
      const end = el.value.length;
      el.setSelectionRange?.(end, end);
      return true;
    }
    const comp = this.composer();
    if (!comp) return false;
    comp.focus();
    return true;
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
    if (this.agentChat.send(s, text)) {
      this.draft.set('');
      void this.transcriptView()?.jumpToLatest();
    }
  }

  submitComposer(msg: ComposerSubmit): void {
    const s = this.session();
    if (!s || this.blocked()) return;
    const paths = msg.attachments.map((a) => a.remotePath);
    if (this.agentChat.send(s, msg.text, paths)) {
      this.composer()?.clear();
      void this.transcriptView()?.jumpToLatest();
    }
  }

  retryTurn(): void {
    const s = this.session();
    if (s && this.agentChat.retry(s)) {
      void this.transcriptView()?.jumpToLatest();
    }
  }

  async onSlashCommand(inv: SlashCommandInvocation): Promise<void> {
    const s = this.session();
    const comp = this.composer();
    if (!s) return;
    switch (inv.name) {
      case 'clear':
        if (this.turnRunning()) {
          if (this.queuedClearChatId() === s.id) {
            comp?.showNotice('New chat is already queued for when this turn finishes. Stop the turn to cancel.');
            return;
          }
          this.queuedClearChatId.set(s.id);
          comp?.showNotice('New chat queued — will start when this turn finishes. Stop the turn to cancel.');
          return;
        }
        this.queuedClearChatId.set(null);
        await this.executeClear(s);
        return;
      case 'compact':
        if (!this.blocked() && this.agentChat.send(s, inv.raw)) {
          void this.transcriptView()?.jumpToLatest();
        }
        return;
      case 'stop':
        if (this.turnRunning()) {
          this.stopTurn();
        } else {
          comp?.showNotice('No turn is currently running.');
        }
        return;
      case 'rename':
        if (!this.canRename()) return;
        if (!inv.args) {
          if (this.canInlineRename()) {
            this.requestRename.emit();
          } else {
            comp?.showNotice('Usage: /rename <new title>');
          }
          return;
        }
        try {
          await this.orch.renameSession(s.id, inv.args);
          comp?.showNotice(`Renamed chat to "${inv.args}".`);
        } catch {
          comp?.showNotice('Could not rename this chat.');
        }
        return;
      case 'model': {
        const acct = comp?.selectedAccount();
        const models = acct?.models ?? [];
        if (!models.length) {
          comp?.showNotice('No models available for the selected account.');
          return;
        }
        const match = matchOptionByQuery(models, inv.args);
        if (match) {
          comp?.chooseModel(match.id);
          comp?.showNotice(`Model switched to ${match.display_name || match.id}.`);
        } else {
          const list = models.map((m) => m.display_name || m.id).join(', ');
          comp?.showNotice(inv.args ? `No model matching "${inv.args}". Available: ${list}` : `Available models: ${list}`);
        }
        return;
      }
      case 'effort': {
        const acct = comp?.selectedAccount();
        const model = findModel(acct ?? null, this.selection().model);
        const efforts = model?.efforts ?? [];
        if (!efforts.length) {
          comp?.showNotice('This model does not have selectable effort levels.');
          return;
        }
        const match = matchOptionByQuery(efforts, inv.args);
        if (match) {
          comp?.chooseEffort(match.id);
          comp?.showNotice(`Effort set to ${match.label || match.id}.`);
        } else {
          const list = efforts.map((e) => e.label || e.id).join(', ');
          comp?.showNotice(inv.args ? `No effort matching "${inv.args}". Available: ${list}` : `Available effort levels: ${list}`);
        }
        return;
      }
      case 'approval': {
        const acct = comp?.selectedAccount();
        const modes = acct?.approval_modes ?? [];
        if (!modes.length) {
          comp?.showNotice('No approval modes available for the selected account.');
          return;
        }
        const match = matchOptionByQuery(modes, inv.args);
        if (match) {
          comp?.chooseApproval(match);
          comp?.showNotice(`Approval mode set to ${match.label || match.id}.`);
        } else {
          const list = modes.map((m) => m.label || m.id).join(', ');
          comp?.showNotice(inv.args ? `No approval mode matching "${inv.args}". Available: ${list}` : `Available approval modes: ${list}`);
        }
        return;
      }
      case 'help':
        comp?.showNotice(formatSlashHelp(this.slashCommands()));
        return;
    }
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
    this.relogin.show(reloginRequest(a));
  }

  stopTurn(): void {
    if (this.queuedClearChatId()) {
      this.queuedClearChatId.set(null);
      this.composer()?.showNotice('');
    }
    const s = this.session();
    if (s) this.agentChat.cancel(s.id);
  }

  /**
   * /clear: detaches this chat (it leaves the Work Queue, and its next message revives
   * it) and puts a new one with the same settings in its tab, made on the hub now so its
   * italic "New session" row shows at once. If the hub refuses, a new-session draft
   * takes its place.
   */
  private async executeClear(s: ChatSession): Promise<void> {
    this.agentChat.close(s.id);
    this.composer()?.clear();
    this.composer()?.showNotice('');
    try {
      const created = await this.agentChat.create(
        {
          title: '',
          title_source: 'default',
          worker_id: s.worker_id || undefined,
          agent: s.agent || undefined,
          account_id: s.account_id || undefined,
          model: s.model || undefined,
          effort: s.effort || undefined,
          approval_mode: s.approval_mode || undefined,
          cwd: s.cwd || undefined,
          project_id: s.project_id || undefined,
          fleet_tools: !!s.fleet_tools,
        },
        { select: false },
      );
      this.tabStore?.replace(s.id, created.id);
      this.ui?.openInWork(created.sid || created.id);
    } catch (err) {
      this.agentChat.error.set(err instanceof Error ? `Could not start a new session: ${err.message}` : 'Could not start a new session');
      this.ui?.newSession('chat', null, {
        workerId: s.worker_id || undefined,
        paths: s.cwd ? [s.cwd] : [],
      });
    }
  }

  respond(a: ElicitationAnswer): void {
    this.agentChat.respond(this.chatId(), a.elicitationId, { optionId: a.optionId, text: a.text, label: a.label });
  }
}
