import { Injectable, effect, inject, signal, untracked } from '@angular/core';
import { Router } from '@angular/router';
import { AgentAccount } from '../../core/models/agent-chat.models';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';

/**
 * What the footer alert / chip asks the shell to show (the sign-in dialog): a vaulted
 * subscription to sign in again. Its id is the credential profile's, its label the profile's
 * name, and its agent the profile's provider.
 */
export interface ReloginRequest {
  accountId: string;
  provider: string;
  profileName: string;
  label: string;
}

/** The sign-in request for a subscription. */
export function reloginRequest(a: Pick<AgentAccount, 'id' | 'agent' | 'label'>): ReloginRequest {
  return { accountId: a.id, provider: a.agent, profileName: a.label, label: a.label };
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

/** Shell-level state for signing a vaulted subscription in again. */
@Injectable({ providedIn: 'root' })
export class ReloginService {
  private readonly socket = inject(SyreSocketService);
  private readonly accounts = inject(AgentAccountsStore);
  private readonly router = inject(Router);

  /** Set to open the sign-in dialog (footer alert, account chip, composer). */
  readonly request = signal<ReloginRequest | null>(null);

  /** Active handover login PTYs open in the terminal view (never persisted to localStorage). */
  readonly handovers = signal<LoginHandover[]>([]);

  constructor() {
    this.socket.onAgentLoginEvent((ev) => {
      if (ev.kind !== 'done' && ev.kind !== 'error') return;
      const match = this.handovers().find((h) => h.loginId === ev.login_id);
      if (!match) return;
      this.closeHandover(match.ptyId);
    });

    // Close a handover terminal tab automatically once the subscription is signed in.
    effect(() => {
      const list = this.handovers();
      if (list.length === 0) return;
      const finished = list.filter((h) => {
        const acct = this.accounts.find(h.accountId);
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
      ...list.filter((x) => x.ptyId !== h.ptyId && x.accountId !== h.accountId),
      h,
    ]);
    this.request.set(null);
    void this.router.navigate(['/work'], { queryParams: { login: h.ptyId } });
  }

  /** Cancels a handover login PTY on the worker and closes its tab. */
  cancelHandover(ptyId: string): void {
    const h = this.handover(ptyId);
    if (h) {
      this.socket.cancelAgentLogin({ login_id: h.loginId });
    }
    this.closeHandover(ptyId);
  }

  /** Removes a handover tab after the login finishes or is cancelled. */
  closeHandover(ptyId: string): void {
    const existed = this.handovers().some((h) => h.ptyId === ptyId);
    if (!existed) return;
    this.handovers.update((list) => list.filter((h) => h.ptyId !== ptyId));
    if (this.isHandoverRoute(ptyId)) {
      void this.router.navigate(['/work']);
    }
  }

  private isHandoverRoute(ptyId: string): boolean {
    const url = this.router.url;
    const q = url.indexOf('?');
    if (q < 0) return false;
    return new URLSearchParams(url.slice(q + 1)).get('login') === ptyId;
  }
}
