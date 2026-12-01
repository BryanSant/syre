import { NgTemplateOutlet } from '@angular/common';
import { ChangeDetectionStrategy, Component, OnInit, computed, effect, inject, input, output, signal, untracked, viewChild } from '@angular/core';
import { AgentAccount } from '../core/models/agent-chat.models';
import { PermissionMode, Repo, SessionKind, Worker } from '../core/models/syre.models';
import { ApiClientService, ApiError } from '../core/services/api-client.service';
import { AgentAccountsStore } from '../core/state/agent-accounts.store';
import { FleetStore } from '../core/state/fleet.store';
import { ChatComposerComponent, ComposerSubmit } from '../features/chat/composer/chat-composer.component';
import { ComposerSelection, emptySelection, findModel, normalizeSelection, pickDefaultAccount } from '../features/chat/composer/composer-logic';
import { ReloginService } from '../features/chat/relogin.service';
import { IconComponent } from '../shared/icon.component';
import { ModalDialogComponent } from '../shared/modal-dialog.component';
import { TooltipDirective } from '../shared/tooltip.directive';
import { WorkContextComponent } from '../shared/work-context/work-context.component';
import { WorkContext, WorkContextSelection, dispatchFields } from '../shared/work-context/work-context-logic';

/** What the session modal was opened for. */
export interface SessionDispatchRequest {
  kind: SessionKind;
  worker: Worker | null;
  repo?: Repo | null;
  /** What the entry point knows about the work (docs/design/work-context.md). */
  context?: Partial<WorkContext>;
}

/**
 * New session dialog: an agent PTY session or a shell terminal. Agent sessions reuse the
 * chat composer (account chip, model·effort, approval mode, machine · folder context bar),
 * so they offer the same real models, efforts and approval modes as a chat.
 */
import { phoneSignal } from '../modes/media';
import { TakeControlService } from '../modes/take-control.service';
@Component({
  selector: 'app-session-dispatch-modal',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [NgTemplateOutlet, IconComponent, TooltipDirective, ModalDialogComponent, ChatComposerComponent, WorkContextComponent],
  template: `
    <app-modal-dialog
      labelledBy="session-dispatch-title"
      panelClass="w-full max-w-3xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-6 max-md:p-4 space-y-5"
      (close)="close.emit()"
    >
      <!-- On a phone: the title and close on one line; the session type toggle is on the last screen, full width. -->
      <ng-template #kindToggle>
        <div class="inline-flex rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-0)] p-0.5 fs-12 max-md:order-last max-md:basis-full max-md:flex" role="group" aria-label="Session type">
          <button
            type="button"
            data-testid="dispatch-kind-chat"
            (click)="sessionKind.set('chat')"
            [attr.aria-pressed]="sessionKind() === 'chat'"
            class="sy-hit max-md:flex-1 whitespace-nowrap rounded-[var(--sy-radius-sm)] px-3 py-1.5 font-medium transition cursor-pointer"
            [class.bg-[var(--sy-surface-3)]]="sessionKind() === 'chat'"
            [class.text-[var(--sy-text)]]="sessionKind() === 'chat'"
            [class.text-[var(--sy-text-muted)]]="sessionKind() !== 'chat'"
          >
            Agent session
          </button>
          <button
            type="button"
            data-testid="dispatch-kind-terminal"
            (click)="sessionKind.set('terminal')"
            [attr.aria-pressed]="sessionKind() === 'terminal'"
            class="sy-hit max-md:flex-1 whitespace-nowrap rounded-[var(--sy-radius-sm)] px-3 py-1.5 font-medium transition cursor-pointer"
            [class.bg-[var(--sy-surface-3)]]="sessionKind() === 'terminal'"
            [class.text-[var(--sy-text)]]="sessionKind() === 'terminal'"
            [class.text-[var(--sy-text-muted)]]="sessionKind() !== 'terminal'"
          >
            Terminal
          </button>
        </div>
      </ng-template>
      <div data-dialog-header class="flex items-center gap-3 max-md:flex-wrap max-md:gap-y-2">
        <h2 id="session-dispatch-title" class="fs-15 font-semibold text-[var(--sy-text)] whitespace-nowrap">New session</h2>
        @if (!phone()) {
          <ng-container *ngTemplateOutlet="kindToggle" />
        }
        <span class="flex-1"></span>
        <button type="button" class="sy-icon-btn" aria-label="Close dialog" syTooltip="Close" (click)="close.emit()">
          <app-icon name="close" [size]="15" />
        </button>
      </div>

      <sy-work-context
        class="block"
        data-testid="dispatch-work-context"
        [context]="workContext"
        [defaultWorkerId]="defaultWorkerId"
        [kind]="sessionKind()"
        (selectionChange)="onWorkContext($event)"
      />

      <!-- On a phone, what and Start are on the work context's last screen (hidden before it, so the prompt stays). -->
      @if (phone() && onFinalScreen()) {
        <ng-container *ngTemplateOutlet="kindToggle" />
      }
      @if (sessionKind() === 'chat') {
        @if (accounts().length > 0) {
          <sy-chat-composer
            class="block"
            [style.display]="phoneStep() ? 'none' : null"
            data-testid="dispatch-composer"
            [accounts]="accounts()"
            [selection]="selection()"
            (selectionChange)="onSelection($event)"
            [allowEmpty]="true"
            [allowAttachments]="false"
            [blockedReason]="submitting() ? 'Starting…' : ''"
            sendLabel="Start session"
            [hideSend]="true"
            [showContext]="false"
            placeholder="What should the agent do? Leave empty for an interactive session"
            (submitted)="start($event)"
            (refreshAccounts)="agentAccounts.refresh(selection().workerId)"
            (showRelogin)="showRelogin($event)"
          />
        } @else {
          <!-- Machines that report no agent accounts (older syred): pick the CLI by name. -->
          <div class="space-y-3" [class.hidden]="phoneStep()">
            <p class="fs-12 text-[var(--sy-text-secondary)]" data-testid="dispatch-no-accounts">
              {{ machineName() }} hasn't reported its agent accounts, so models and approval modes aren't available.
              The agent starts with its own defaults.
            </p>
            <div>
              <label for="session-dispatch-agent" class="block fs-11.5 text-[var(--sy-text-muted)] mb-1.5">Agent</label>
              <select
                id="session-dispatch-agent"
                class="w-full rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-0)] px-3 py-2 fs-12.5 text-[var(--sy-text)] focus:outline-none focus-visible:shadow-[var(--sy-focus-ring)]"
                [value]="fallbackAgent()"
                (change)="fallbackAgent.set($any($event.target).value)"
              >
                @for (a of fallbackAgents(); track a) {
                  <option [value]="a" [selected]="a === fallbackAgent()">{{ a }}</option>
                }
              </select>
            </div>
          </div>
        }
      } @else {
        <div class="space-y-3" [class.hidden]="phoneStep()">
          @if (availableShells().length > 0) {
            <div>
              <label for="session-dispatch-shell" class="block fs-11.5 text-[var(--sy-text-muted)] mb-1.5">Shell</label>
              <select
                id="session-dispatch-shell"
                data-testid="dispatch-shell"
                class="w-full rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-0)] px-3 py-2 fs-12.5 text-[var(--sy-text)] focus:outline-none focus-visible:shadow-[var(--sy-focus-ring)]"
                [value]="selectedShell()"
                (change)="selectedShell.set($any($event.target).value)"
              >
                <option value="" [selected]="selectedShell() === ''">{{ defaultShellOptionLabel() }}</option>
                @for (sh of availableShells(); track sh.id) {
                  <option [value]="sh.id" [selected]="sh.id === selectedShell()">{{ sh.label }}</option>
                }
              </select>
            </div>
          }
        </div>
      }

      <div class="fs-12" [class.hidden]="phoneStep()">
        <label class="flex items-start gap-2.5 cursor-pointer">
          <input type="checkbox" class="mt-0.5 accent-[#6d8fbf]" data-testid="dispatch-sandboxed" [checked]="sandboxed()" (change)="sandboxed.set($any($event.target).checked)" />
          <span>
            <span class="block text-[var(--sy-text)]">Run sandboxed</span>
            <span class="block fs-11.5 text-[var(--sy-text-muted)]">Restrict the session to its folder on the machine.</span>
          </span>
        </label>
      </div>

      @if (error()) {
        <div role="alert" class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[#f6c0c0]">{{ error() }}</div>
      }

      @if (!phone()) {
        <div class="flex justify-end gap-2">
          <button type="button" class="sy-btn" (click)="close.emit()">Cancel</button>
          <ng-container *ngTemplateOutlet="startButton" />
        </div>
      } @else if (onFinalScreen()) {
        <div class="flex gap-2" data-testid="dispatch-phone-footer">
          @if (workContextRef()?.canBack()) {
            <button type="button" class="sy-btn" data-testid="dispatch-back" (click)="workContextRef()?.back()">Back</button>
          } @else {
            <button type="button" class="sy-btn" (click)="close.emit()">Cancel</button>
          }
          <ng-container *ngTemplateOutlet="startButton; context: { $implicit: 'flex-1' }" />
        </div>
      }
      <ng-template #startButton let-extra>
        <button type="button" class="sy-btn sy-btn-primary {{ extra }}" data-testid="dispatch-submit" [disabled]="submitting() || !canSubmit()" (click)="submitFromFooter()">
          {{ submitting() ? 'Starting…' : sessionKind() === 'chat' ? 'Start session' : 'Open terminal' }}
        </button>
      </ng-template>
    </app-modal-dialog>
  `,
})
export class SessionDispatchModalComponent implements OnInit {
  private readonly api = inject(ApiClientService);
  private readonly takeControl = inject(TakeControlService);
  private readonly relogin = inject(ReloginService);
  readonly fleet = inject(FleetStore);
  readonly agentAccounts = inject(AgentAccountsStore);

  readonly request = input.required<SessionDispatchRequest>();
  readonly close = output<void>();
  /** The new session's task id, once it was dispatched. */
  readonly started = output<string>();

  private readonly composer = viewChild(ChatComposerComponent);
  readonly workContextRef = viewChild(WorkContextComponent);

  /** Phone layout (SYR-F74TA): the work context goes one step per screen. */
  readonly phone = phoneSignal();
  /** On a phone: the work context is on its last screen (where, what and Start). */
  readonly onFinalScreen = computed(() => (this.workContextRef()?.screen() ?? 'final') === 'final');
  /** On a phone, an earlier screen: what and Start wait for the last one. */
  readonly phoneStep = computed(() => this.phone() && !this.onFinalScreen());

  readonly sessionKind = signal<SessionKind>('chat');
  readonly selection = signal<ComposerSelection>(emptySelection());
  /** The work context's answers: project, work item, repos, branch, machine and folder. */
  readonly work = signal<WorkContextSelection | null>(null);
  /** The request's context, handed to the work context once. */
  workContext: Partial<WorkContext> = {};
  /** The session-defaults machine (settings, last used). */
  defaultWorkerId = '';
  readonly sandboxed = signal(false);
  readonly fallbackAgent = signal('claude');
  readonly selectedShell = signal('');
  readonly submitting = signal(false);
  readonly error = signal('');
  /**
   * The ticket the hub created for a new task whose session then failed to start: a
   * retry dispatches on it instead of creating another (SYR-177GB).
   */
  private createdTicket: { title: string; ticketId: string } | null = null;

  /** Agent / model the shell's session defaults suggest (settings, last used). */
  private preferredAgent = '';
  private preferredModel = '';

  /** Every agent account on the chosen machine (PTY sessions don't need chat support). */
  readonly accounts = computed(() => this.agentAccounts.accountsFor(this.selection().workerId));
  readonly account = computed<AgentAccount | null>(() => this.accounts().find((a) => a.id === this.selection().accountId) ?? null);
  readonly machineName = computed(() => this.fleet.workersById()[this.selection().workerId]?.name || 'This machine');
  readonly availableShells = computed(() => this.fleet.workersById()[this.selection().workerId]?.facts?.shells ?? []);
  readonly defaultShellOptionLabel = computed(() => {
    const w = this.fleet.workersById()[this.selection().workerId];
    const defId = w?.default_shell;
    if (!defId) return 'Machine default';
    const match = (w?.facts?.shells ?? []).find((s) => s.id === defId);
    return `Machine default (${match?.label || defId})`;
  });

  readonly fallbackAgents = computed(() => {
    const w = this.fleet.workersById()[this.selection().workerId];
    const detected = (w?.agents ?? []).filter((a) => a !== 'shell');
    return Array.from(new Set([...detected, 'claude', 'codex', 'grok', 'copilot', 'agy']));
  });

  constructor() {
    // Accounts arrive (or the machine changes): pick a valid account for that machine.
    effect(() => {
      const list = this.accounts();
      if (list.length === 0) return;
      untracked(() => {
        const sel = this.selection();
        if (list.some((a) => a.id === sel.accountId)) return;
        this.selection.set(this.seed(sel, list));
      });
    });
  }

  ngOnInit(): void {
    const { kind, worker, repo, context } = this.request();
    this.sessionKind.set(kind);
    this.sandboxed.set((this.fleet.settings().default_permission_mode || 'full_access') === 'sandboxed');

    const resolved = this.fleet.resolveSessionDefaults(worker?.id || '');
    this.preferredAgent = resolved.agent;
    this.preferredModel = resolved.model;
    if (resolved.agent) this.fallbackAgent.set(resolved.agent);

    this.defaultWorkerId = resolved.machine_id;
    this.workContext = {
      ...(repo ? { projectId: repo.project_id, repoIds: [repo.id] } : {}),
      ...(worker ? { workerId: worker.id } : {}),
      ...context,
    };
    this.selection.set(this.seed({ ...emptySelection(), workerId: context?.workerId || resolved.machine_id, cwd: '~' }, this.accounts()));
  }

  private seed(sel: ComposerSelection, accounts: AgentAccount[]): ComposerSelection {
    if (accounts.length === 0) return sel;
    const account = pickDefaultAccount(accounts, { agent: this.preferredAgent });
    const withModel = findModel(account, this.preferredModel) ? { ...sel, model: this.preferredModel } : sel;
    return normalizeSelection(withModel, account);
  }

  onSelection(next: ComposerSelection): void {
    const prev = this.selection();
    if (next.workerId !== prev.workerId) {
      // Another machine: its own accounts (keep the agent if it has it there) and shells.
      this.selectedShell.set('');
      const account = this.account();
      if (account) this.preferredAgent = account.agent;
      this.selection.set(this.seed({ ...next, accountId: '' }, this.agentAccounts.accountsFor(next.workerId)));
      return;
    }
    this.selection.set(next);
  }

  /** The work context changed: its machine and folder drive the composer's accounts. */
  onWorkContext(w: WorkContextSelection): void {
    this.work.set(w);
    const s = this.selection();
    const workerId = w.workerId || s.workerId;
    if (workerId === s.workerId && w.cwd === s.cwd && (w.branch ?? '') === s.branch) return;
    this.onSelection({ ...s, workerId, cwd: w.cwd, branch: w.branch ?? '' });
  }

  showRelogin(a: AgentAccount): void {
    this.relogin.show({ workerId: this.selection().workerId, accountId: a.id, label: a.label, relogin: a.auth?.relogin });
  }

  canSubmit(): boolean {
    if (!this.selection().cwd.trim()) return false;
    if (this.work()?.problem) return false;
    if (this.sessionKind() === 'chat') {
      if (this.accounts().length === 0) return !!this.fallbackAgent();
      const a = this.account();
      return !!a && a.auth?.state !== 'logged_out';
    }
    return true;
  }

  /** The footer button sends the composer's prompt (or opens the terminal). */
  submitFromFooter(): void {
    const composer = this.composer();
    if (this.sessionKind() === 'chat' && composer) {
      composer.submit();
      return;
    }
    void this.start({ text: '', attachments: [] });
  }

  /** The same new task again after a failed start: use the ticket the hub already created. */
  private retryOnCreatedTicket(w: WorkContextSelection): WorkContextSelection {
    const c = this.createdTicket;
    if (!c || w.ticketId || (w.newTaskTitle ?? '').trim() !== c.title) return w;
    return { ...w, ticketId: c.ticketId, newTaskTitle: undefined };
  }

  async start(ev: ComposerSubmit): Promise<void> {
    if (this.submitting() || !this.canSubmit()) return;
    this.submitting.set(true);
    this.error.set('');
    const sel = this.selection();
    const isChat = this.sessionKind() === 'chat';
    const account = isChat ? this.account() : null;
    const where = dispatchFields(this.retryOnCreatedTicket(this.work() ?? { repoIds: [], paths: [], worktree: false, kind: this.sessionKind(), cwd: sel.cwd, problem: '', workerId: sel.workerId }));
    const perm: PermissionMode = this.sandboxed() ? 'sandboxed' : 'full_access';
    try {
      const res = await this.api.createSession({
        worker_selector: sel.workerId ? { worker_id: sel.workerId } : undefined,
        project_id: where.project_id,
        ticket_id: where.ticket_id,
        new_task: where.new_task,
        repo_id: where.repo_id,
        session_kind: this.sessionKind(),
        agent: isChat ? account?.agent || this.fallbackAgent() : 'shell',
        account_id: account?.id || undefined,
        model: (account && sel.model) || undefined,
        effort: (account && sel.effort) || undefined,
        approval_mode: (account && sel.approvalMode) || undefined,
        shell: !isChat && this.selectedShell() ? this.selectedShell() : undefined,
        repo_path: where.repo_path,
        branch: where.branch,
        use_worktree: where.use_worktree,
        prompt: isChat ? ev.text.trim() : '',
        mode: 'interactive',
        origin: 'direct',
        permission_mode: perm,
      });
      // A terminal the user starts is theirs: they hold control from the start (the same
      // audited take-control as the button, so attribution still works). Agent sessions
      // open read-only.
      if (!isChat) await this.takeControl.set(res.task_id, true);
      await Promise.all([this.fleet.refresh(), this.fleet.loadSettings()]);
      const task = this.fleet.tasksById()[res.task_id];
      if (task) {
        this.started.emit(task.id);
      }
      this.composer()?.clear();
      this.close.emit();
    } catch (err) {
      const created = err instanceof ApiError ? err.details['ticket_id'] : undefined;
      if (where.new_task && typeof created === 'string' && created) this.createdTicket = { title: where.new_task.title, ticketId: created };
      this.error.set(err instanceof Error ? err.message : 'Failed to start session');
    } finally {
      this.submitting.set(false);
    }
  }
}
