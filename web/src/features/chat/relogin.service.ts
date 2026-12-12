import { createEffect, createRoot, getOwner } from 'solid-js';
import type { AgentAccount, AgentLoginCancel, AgentLoginEvent, LoginFlowKind } from '../../core/models/agent-chat.models';
import type { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { writableSignal } from '../../core/state/orchestrator.store';

/** Minimal socket contract needed by ReloginService (avoids circular deps with SyreSocketService). */
export interface ReloginSocket {
  onAgentLoginEvent(listener: (ev: AgentLoginEvent) => void): () => void;
  cancelAgentLogin(req: AgentLoginCancel): boolean;
}

function defaultNavigate(to: string): void {
  if (typeof window === 'undefined') return;
  window.history.pushState({}, '', to);
  window.dispatchEvent(new PopStateEvent('popstate'));
}

function defaultCurrentUrl(): string {
  if (typeof window === 'undefined') return '';
  return `${window.location.pathname}${window.location.search}`;
}

export type ReloginMode = 'reauth' | 'add';

/**
 * What the footer alert / chip / Agents view asks the shell to show (the sign-in
 * dialog): a subscription to sign in or reconnect. Its id is the credential
 * profile's (empty when creating a new profile), its label the profile's name, and its
 * provider the agent CLI. loginFlows are the kinds of sign-in that agent's login may take
 * (`AgentRoster.login_flows`; empty when none is built in): the dialog lays out room for
 * every step they can show before the login says which one it is.
 */
export interface ReloginRequest {
  accountId: string;
  provider: string;
  loginFlows: readonly LoginFlowKind[];
  subscriptionName: string;
  label: string;
  mode?: ReloginMode;
  workerId?: string;
  onDone?: () => void;
}

/** The sign-in request for a subscription, with its agent's candidate sign-in kinds. */
export function reloginRequest(
  a: Pick<AgentAccount, 'id' | 'agent' | 'label'>,
  loginFlows: readonly LoginFlowKind[],
): ReloginRequest {
  return { accountId: a.id, provider: a.agent, loginFlows, subscriptionName: a.label, label: a.label, mode: 'reauth' };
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

/** Shell-level state for signing a subscription in again. */
export class ReloginService {
  /** Set to open the sign-in dialog (footer alert, account chip, composer). */
  readonly request = writableSignal<ReloginRequest | null>(null);

  /** Active handover login PTYs open in the terminal view (never persisted to localStorage). */
  readonly handovers = writableSignal<LoginHandover[]>([]);

  private latestHandovers: LoginHandover[] = [];
  private stopRoot: (() => void) | null = null;
  private readonly unsubSocket: (() => void) | void;

  constructor(
    private readonly socket: ReloginSocket,
    private readonly accounts: AgentAccountsStore,
    private readonly navigate: (to: string) => void = defaultNavigate,
    private readonly getUrl: () => string = defaultCurrentUrl,
  ) {
    this.unsubSocket = this.socket.onAgentLoginEvent((ev) => {
      if (ev.kind !== 'done' && ev.kind !== 'error') return;
      const match = this.latestHandovers.find((h) => h.loginId === ev.login_id);
      if (!match) return;
      this.closeHandover(match.ptyId);
    });

    const wireEffect = () => {
      // Close a handover terminal tab automatically once the subscription is signed in.
      createEffect(
        () => {
          const list = this.handovers();
          if (list.length === 0) return [] as string[];
          return list
            .filter((h) => {
              const acct = this.accounts.find(h.accountId);
              return !!acct && acct.auth?.state !== 'logged_out';
            })
            .map((h) => h.ptyId);
        },
        (finishedPtyIds) => {
          for (const ptyId of finishedPtyIds) {
            this.closeHandover(ptyId);
          }
        },
      );
    };

    if (getOwner()) {
      wireEffect();
    } else {
      createRoot((dispose) => {
        this.stopRoot = dispose;
        wireEffect();
      });
    }
  }

  dispose(): void {
    this.stopRoot?.();
    this.stopRoot = null;
    if (typeof this.unsubSocket === 'function') this.unsubSocket();
  }

  show(req: ReloginRequest): void {
    this.request.set(req);
  }

  handover(ptyId: string): LoginHandover | undefined {
    return this.handovers().find((h) => h.ptyId === ptyId);
  }

  /** Hands a live login PTY over to the Command terminal view and closes the dialog. */
  openHandover(h: LoginHandover): void {
    const next = [...this.latestHandovers.filter((x) => x.ptyId !== h.ptyId && x.accountId !== h.accountId), h];
    this.latestHandovers = next;
    this.handovers.set(next);
    this.request.set(null);
    this.navigate(`/work?login=${encodeURIComponent(h.ptyId)}`);
  }

  /** Cancels a handover login PTY on the worker and closes its tab. */
  cancelHandover(ptyId: string): void {
    const h = this.latestHandovers.find((x) => x.ptyId === ptyId);
    if (h) {
      this.socket.cancelAgentLogin({ login_id: h.loginId });
    }
    this.closeHandover(ptyId);
  }

  /** Removes a handover tab after the login finishes or is cancelled. */
  closeHandover(ptyId: string): void {
    const existed = this.latestHandovers.some((h) => h.ptyId === ptyId);
    if (!existed) return;
    const next = this.latestHandovers.filter((h) => h.ptyId !== ptyId);
    this.latestHandovers = next;
    this.handovers.set(next);
    if (this.isHandoverRoute(ptyId)) {
      this.navigate('/work');
    }
  }

  private isHandoverRoute(ptyId: string): boolean {
    const url = this.getUrl();
    const q = url.indexOf('?');
    if (q < 0) return false;
    return new URLSearchParams(url.slice(q + 1)).get('login') === ptyId;
  }
}
