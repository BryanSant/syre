import { Injectable, effect, inject, signal, untracked } from '@angular/core';
import { Router } from '@angular/router';
import { AgentRelogin } from '../../core/models/agent-chat.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { SessionNavService } from '../../core/services/session-nav.service';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { FleetStore } from '../../core/state/fleet.store';

/** What the footer alert / chip asks the shell to show (the sign-in dialog). */
export interface ReloginRequest {
  workerId: string;
  accountId: string;
  label: string;
  relogin?: AgentRelogin;
}

/** A live login PTY handed over from the sign-in dialog to the terminal view (memory-only). */
export interface LoginHandover {
  ptyId: string;
  loginId: string;
  workerId: string;
  accountId: string;
  label: string;
  message?: string;
}

/** Shell-level helpers for re-authenticating an agent account on its host. */
@Injectable({ providedIn: 'root' })
export class ReloginService {
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  private readonly nav = inject(SessionNavService);
  private readonly socket = inject(SyreSocketService);
  private readonly accounts = inject(AgentAccountsStore);
  private readonly router = inject(Router);

  /** Set to open the sign-in dialog (footer alert, account chip, composer). */
  readonly request = signal<ReloginRequest | null>(null);

  /** Active handover login PTYs open in the terminal view (never persisted to localStorage). */
  readonly handovers = signal<LoginHandover[]>([]);

  constructor() {
    this.socket.onAgentLoginEvent?.((ev) => {
      if (ev.kind !== 'done' && ev.kind !== 'error') return;
      const match = this.handovers().find((h) => h.loginId === ev.login_id);
      if (!match) return;
      this.closeHandover(match.ptyId);
    });

    // Close a handover terminal tab automatically once the account is no longer logged out.
    effect(() => {
      const list = this.handovers();
      if (list.length === 0) return;
      const byWorker = this.accounts.byWorker();
      const finished = list.filter((h) => {
        const acct = byWorker[h.workerId]?.find((a) => a.id === h.accountId);
        return !!acct && acct.auth?.state !== 'logged_out';
      });
      if (finished.length === 0) return;
      untracked(() => {
        for (const h of finished) this.closeHandover(h.ptyId);
      });
    });
  }

  show(req: ReloginRequest): void {
    this.request.set(req);
  }

  handover(ptyId: string): LoginHandover | undefined {
    return this.handovers().find((h) => h.ptyId === ptyId);
  }

  /** Hands a live login PTY over to the Command terminal view and closes the dialog. */
  openHandover(h: LoginHandover): void {
    this.handovers.update((list) => [
      ...list.filter((x) => x.ptyId !== h.ptyId && !(x.workerId === h.workerId && x.accountId === h.accountId)),
      h,
    ]);
    this.request.set(null);
    void this.router.navigate(['/command'], { queryParams: { login: h.ptyId } });
  }

  /** Cancels a handover login PTY on the worker and closes its tab. */
  cancelHandover(ptyId: string): void {
    const h = this.handover(ptyId);
    if (h) {
      this.socket.cancelAgentLogin?.({
        login_id: h.loginId,
        worker_id: h.workerId,
        account_id: h.accountId,
      });
    }
    this.closeHandover(ptyId);
  }

  /** Removes a handover tab after the login finishes or is cancelled. */
  closeHandover(ptyId: string): void {
    const existed = this.handovers().some((h) => h.ptyId === ptyId);
    if (!existed) return;
    this.handovers.update((list) => list.filter((h) => h.ptyId !== ptyId));
    if (this.isHandoverRoute(ptyId)) {
      void this.router.navigate(['/command']);
    }
  }

  private isHandoverRoute(ptyId: string): boolean {
    const url = this.router.url;
    const q = url.indexOf('?');
    if (q < 0) return false;
    return new URLSearchParams(url.slice(q + 1)).get('login') === ptyId;
  }

  /** The command line to run, with the account's profile env (never secrets). */
  commandLine(relogin: AgentRelogin | undefined): string {
    if (!relogin?.command) return '';
    const env = Object.entries(relogin.env ?? {})
      .map(([k, v]) => `${k}=${/[\s"'$]/.test(v) ? JSON.stringify(v) : v}`)
      .join(' ');
    return env ? `${env} ${relogin.command}` : relogin.command;
  }

  /**
   * Opens a shell on the account's host with the relogin command (session dispatch with
   * agent "shell"; the hub applies the account env via account_id).
   */
  async openTerminal(workerId: string, accountId: string, relogin: AgentRelogin | undefined): Promise<void> {
    const res = await this.api.createSession({
      worker_selector: { worker_id: workerId },
      session_kind: 'terminal',
      agent: 'shell',
      account_id: accountId || undefined,
      prompt: relogin?.command ?? '',
      repo_path: '~',
      mode: 'interactive',
      origin: 'direct',
      permission_mode: this.fleet.settings().default_permission_mode,
    });
    await this.fleet.refresh();
    const task = this.fleet.tasksById()[res.task_id];
    if (task) this.nav.openTask(task);
    // The terminal tab now shows the sign-in flow; don't leave the dialog covering it.
    this.request.set(null);
  }
}
