import { ChangeDetectionStrategy, Component, OnDestroy, computed, effect, inject, signal, untracked } from '@angular/core';
import { AgentLoginEvent } from '../../core/models/agent-chat.models';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { FleetStore } from '../../core/state/fleet.store';
import { IconComponent } from '../../shared/icon.component';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ReloginHelpComponent } from './relogin-help.component';
import { ReloginRequest, ReloginService } from './relogin.service';

type LoginPhase = 'starting' | 'active' | 'finishing' | 'fallback';

function isSafeHttpUrl(raw: string | undefined): raw is string {
  if (!raw) return false;
  try {
    const u = new URL(raw);
    return u.protocol === 'https:' || u.protocol === 'http:';
  } catch {
    return false;
  }
}

function makeLoginId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `login-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

/**
 * Interactive sign-in dialog for a logged-out agent account (from the footer alert,
 * account picker, or composer warning). Drives agent.login.* over the socket and falls
 * back to the manual copy-command / Open terminal help when no flow is available.
 */
@Component({
  selector: 'sy-relogin-dialog',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ModalDialogComponent, ReloginHelpComponent, IconComponent, TooltipDirective],
  template: `
    @if (svc.request(); as req) {
      <app-modal-dialog
        labelledBy="sy-relogin-title"
        panelClass="w-full max-w-md rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 space-y-4 shadow-[var(--sy-shadow-popover)]"
        (close)="cancel()"
      >
        <div data-dialog-header class="flex items-start gap-3">
          <span class="mt-0.5 text-[var(--sy-red)]"><app-icon name="key" [size]="16" /></span>
          <div class="flex-1 min-w-0">
            <h2 id="sy-relogin-title" class="fs-14 font-semibold text-[var(--sy-text)]">{{ req.label }} needs you to sign in again</h2>
            <p class="fs-12 text-[var(--sy-text-secondary)]">On {{ hostName() }}. Chats with this account are blocked until it is signed in.</p>
          </div>
          <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Close" (click)="cancel()">
            <app-icon name="close" [size]="13" />
          </button>
        </div>

        @switch (phase()) {
          @case ('starting') {
            <div class="flex items-center gap-2.5 py-2 fs-12.5 text-[var(--sy-text-secondary)]" role="status" data-testid="relogin-starting">
              <span class="sy-spinner" style="width: 13px; height: 13px"></span>
              <span>Starting sign-in on {{ hostName() }}…</span>
            </div>
            <div class="flex justify-end gap-1.5 pt-1">
              <button type="button" class="sy-btn sy-btn-sm" data-testid="relogin-cancel" (click)="cancel()">Cancel</button>
            </div>
          }

          @case ('active') {
            <div class="space-y-3" data-testid="relogin-flow">
              @if (url()) {
                <div class="space-y-1.5">
                  <div class="fs-11.5 text-[var(--sy-text-secondary)]">1. Open the sign-in page in your browser:</div>
                  <a
                    class="sy-btn sy-btn-sm sy-btn-primary inline-flex items-center gap-1.5"
                    data-testid="relogin-open-url"
                    [href]="url()"
                    target="_blank"
                    rel="noopener noreferrer"
                  >
                    <app-icon name="globe" [size]="13" />
                    Open sign-in page
                  </a>
                </div>
              }

              @if (userCode()) {
                <div class="space-y-1.5">
                  <div class="fs-11.5 text-[var(--sy-text-secondary)]">
                    {{ url() ? '2. Enter this code on the sign-in page:' : 'Enter this code on the sign-in page:' }}
                  </div>
                  <div class="flex items-center gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] pl-3 pr-1 py-1.5">
                    <code class="flex-1 min-w-0 truncate font-mono-ide fs-14 font-semibold tracking-wider text-[var(--sy-text)]" data-testid="relogin-user-code">{{ userCode() }}</code>
                    <button
                      type="button"
                      class="sy-icon-btn sy-icon-btn-sm"
                      data-testid="relogin-copy-code"
                      [attr.aria-label]="copiedCode() ? 'Copied' : 'Copy code'"
                      [syTooltip]="copiedCode() ? 'Copied' : 'Copy code'"
                      (click)="copyUserCode()"
                    >
                      <app-icon [name]="copiedCode() ? 'check' : 'copy'" [size]="13" />
                    </button>
                  </div>
                </div>
              }

              @if (needsCode()) {
                <form class="space-y-1.5" data-testid="relogin-code-form" (submit)="$event.preventDefault(); submitCode()">
                  <label class="block fs-11.5 text-[var(--sy-text-secondary)]" for="sy-relogin-code-input">
                    Paste the authorization code shown after signing in:
                  </label>
                  <div class="flex items-center gap-1.5">
                    <input
                      id="sy-relogin-code-input"
                      type="text"
                      autocomplete="off"
                      autocapitalize="off"
                      spellcheck="false"
                      data-testid="relogin-code-input"
                      class="flex-1 min-w-0 h-8 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 font-mono-ide fs-12.5 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none focus-visible:bg-[var(--sy-focus-bg)]"
                      placeholder="Paste code…"
                      [value]="codeInput()"
                      (input)="codeInput.set($any($event.target).value)"
                      [disabled]="submittingCode()"
                    />
                    <button
                      type="submit"
                      class="sy-btn sy-btn-sm sy-btn-primary"
                      data-testid="relogin-code-submit"
                      [disabled]="!codeInput().trim() || submittingCode()"
                    >
                      {{ submittingCode() ? 'Submitting…' : 'Submit' }}
                    </button>
                  </div>
                </form>
              }

              @if (codeError()) {
                <div role="alert" class="fs-11.5 text-[var(--sy-red)]">{{ codeError() }}</div>
              }

              <div class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]" role="status">
                <span class="sy-spinner" style="width: 10px; height: 10px"></span>
                <span>{{ submittingCode() ? 'Completing sign-in…' : 'Waiting for sign-in to finish…' }}</span>
              </div>
            </div>

            <div class="flex justify-end gap-1.5 pt-1">
              <button type="button" class="sy-btn sy-btn-sm" data-testid="relogin-cancel" (click)="cancel()">Cancel</button>
            </div>
          }

          @case ('finishing') {
            <div class="flex items-center gap-2.5 py-2 fs-12.5 text-[var(--sy-text-secondary)]" role="status" data-testid="relogin-finishing">
              <span class="sy-spinner" style="width: 13px; height: 13px"></span>
              <span>Verifying sign-in…</span>
            </div>
          }

          @case ('fallback') {
            @if (errorMessage()) {
              <div role="alert" class="fs-11.5 text-[var(--sy-text-muted)]" data-testid="relogin-fallback-reason">{{ errorMessage() }}</div>
            }
            <sy-relogin-help [relogin]="req.relogin" [workerId]="req.workerId" [accountId]="req.accountId" />
            <div class="flex justify-end gap-1.5 pt-1">
              <button type="button" class="sy-btn sy-btn-sm" [disabled]="accounts.refreshing()" (click)="recheck()">
                <app-icon name="refresh" [size]="12" />
                {{ accounts.refreshing() ? 'Checking…' : "I've signed in, check again" }}
              </button>
            </div>
          }
        }
      </app-modal-dialog>
    }
  `,
})
export class ReloginDialogComponent implements OnDestroy {
  readonly svc = inject(ReloginService);
  readonly accounts = inject(AgentAccountsStore);
  private readonly fleet = inject(FleetStore);
  private readonly socket = inject(SyreSocketService);

  readonly phase = signal<LoginPhase>('starting');
  readonly url = signal('');
  readonly userCode = signal('');
  readonly needsCode = signal(false);
  readonly codeInput = signal('');
  readonly submittingCode = signal(false);
  readonly copiedCode = signal(false);
  readonly codeError = signal('');
  readonly errorMessage = signal('');

  readonly hostName = computed(() => {
    const r = this.svc.request();
    return (r && this.fleet.workersById()[r.workerId]?.name) || 'its machine';
  });

  private activeLoginId = '';
  private activeReq: ReloginRequest | null = null;
  private copyTimer: ReturnType<typeof setTimeout> | null = null;
  private readonly unsubEvents: () => void;

  constructor() {
    this.unsubEvents = this.socket.onAgentLoginEvent?.((ev) => this.onEvent(ev)) ?? (() => undefined);

    // Start a fresh login session whenever the dialog opens for a request.
    effect(() => {
      const req = this.svc.request();
      untracked(() => {
        if (!req) {
          this.cancelActiveLogin();
          this.activeReq = null;
          this.clearSensitiveState();
          return;
        }
        if (this.activeReq === req) return;
        this.cancelActiveLogin();
        this.activeReq = req;
        this.startLogin(req);
      });
    });

    // Close automatically once the account's status probe reports it is no longer logged out.
    effect(() => {
      const req = this.svc.request();
      if (!req) return;
      const acct = this.accounts.byWorker()[req.workerId]?.find((a) => a.id === req.accountId);
      if (acct && acct.auth?.state !== 'logged_out') {
        untracked(() => {
          this.activeLoginId = '';
          this.activeReq = null;
          this.clearSensitiveState();
          this.svc.request.set(null);
        });
      }
    });
  }

  ngOnDestroy(): void {
    this.unsubEvents();
    this.cancelActiveLogin();
    this.clearSensitiveState();
  }

  private startLogin(req: ReloginRequest): void {
    this.clearSensitiveState();
    this.errorMessage.set('');
    this.phase.set('starting');

    const loginId = makeLoginId();
    const sent = this.socket.startAgentLogin?.({
      login_id: loginId,
      worker_id: req.workerId,
      account_id: req.accountId,
    });
    if (!sent) {
      this.enterFallback('Live connection is unavailable. Sign in manually below.');
      return;
    }
    this.activeLoginId = loginId;
  }

  private onEvent(ev: AgentLoginEvent): void {
    if (!this.activeLoginId || ev.login_id !== this.activeLoginId) return;
    const req = this.svc.request();
    if (!req) return;

    switch (ev.kind) {
      case 'url':
        if (isSafeHttpUrl(ev.url)) {
          this.url.set(ev.url);
          this.phase.set('active');
        }
        break;
      case 'user_code':
        if (ev.user_code) {
          this.userCode.set(ev.user_code);
          this.phase.set('active');
        }
        break;
      case 'needs_code':
        this.needsCode.set(ev.needs_code !== false);
        this.submittingCode.set(false);
        this.phase.set('active');
        break;
      case 'handover': {
        const loginId = this.activeLoginId;
        this.activeLoginId = '';
        this.activeReq = null;
        this.clearSensitiveState();
        if (ev.pty_id) {
          this.svc.openHandover({
            ptyId: ev.pty_id,
            loginId,
            workerId: req.workerId,
            accountId: req.accountId,
            label: req.label,
            message: ev.message,
          });
        } else {
          this.enterFallback(ev.message || '');
        }
        break;
      }
      case 'done': {
        this.activeLoginId = '';
        this.clearSensitiveState();
        const acct = this.accounts.find(req.workerId, req.accountId);
        if (acct && acct.auth?.state !== 'logged_out') {
          this.activeReq = null;
          this.svc.request.set(null);
          return;
        }
        this.phase.set('finishing');
        void this.verifySignedIn(req);
        break;
      }
      case 'error':
        this.activeLoginId = '';
        this.enterFallback(ev.message || '');
        break;
    }
  }

  private async verifySignedIn(req: ReloginRequest): Promise<void> {
    await this.accounts.refresh(req.workerId, req.accountId);
    if (this.svc.request() !== req) return;
    const acct = this.accounts.find(req.workerId, req.accountId);
    if (acct && acct.auth?.state !== 'logged_out') {
      this.activeReq = null;
      this.svc.request.set(null);
      return;
    }
    this.enterFallback('Sign-in finished, but the account still appears signed out.');
  }

  submitCode(): void {
    const req = this.svc.request();
    const code = this.codeInput().trim();
    if (!req || !this.activeLoginId || !code) return;
    this.submittingCode.set(true);
    this.codeError.set('');
    const sent = this.socket.submitAgentLoginCode?.({
      login_id: this.activeLoginId,
      worker_id: req.workerId,
      account_id: req.accountId,
      code,
    });
    this.codeInput.set('');
    if (!sent) {
      this.submittingCode.set(false);
      this.codeError.set('Connection lost. Try again or cancel.');
    }
  }

  async copyUserCode(): Promise<void> {
    const code = this.userCode();
    if (!code) return;
    try {
      await navigator.clipboard.writeText(code);
      this.copiedCode.set(true);
      if (this.copyTimer) clearTimeout(this.copyTimer);
      this.copyTimer = setTimeout(() => this.copiedCode.set(false), 1500);
    } catch {
      this.codeError.set('Copy failed: select the code and copy it manually.');
    }
  }

  cancel(): void {
    this.cancelActiveLogin();
    this.activeReq = null;
    this.clearSensitiveState();
    this.svc.request.set(null);
  }

  async recheck(): Promise<void> {
    const r = this.svc.request();
    if (!r) return;
    await this.accounts.refresh(r.workerId, r.accountId);
    const acct = this.accounts.find(r.workerId, r.accountId);
    if (acct && acct.auth?.state !== 'logged_out') this.cancel();
  }

  private enterFallback(message: string): void {
    this.clearSensitiveState();
    this.errorMessage.set(message);
    this.phase.set('fallback');
  }

  private cancelActiveLogin(): void {
    if (!this.activeLoginId || !this.activeReq) return;
    const loginId = this.activeLoginId;
    const req = this.activeReq;
    this.activeLoginId = '';
    this.socket.cancelAgentLogin?.({
      login_id: loginId,
      worker_id: req.workerId,
      account_id: req.accountId,
    });
  }

  private clearSensitiveState(): void {
    this.url.set('');
    this.userCode.set('');
    this.needsCode.set(false);
    this.codeInput.set('');
    this.submittingCode.set(false);
    this.copiedCode.set(false);
    this.codeError.set('');
    if (this.copyTimer) {
      clearTimeout(this.copyTimer);
      this.copyTimer = null;
    }
  }
}
