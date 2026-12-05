import { TestBed } from '@angular/core/testing';
import { Router } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AgentLoginEvent } from '../../core/models/agent-chat.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { SessionNavService } from '../../core/services/session-nav.service';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { FleetStore } from '../../core/state/fleet.store';
import { FIXTURE_WORKER_ID, codexLoggedOut } from '../../../testing/agent-chat.fixtures';
import { ReloginDialogComponent } from './relogin-dialog.component';
import { ReloginRequest, ReloginService, reloginRequest } from './relogin.service';

describe('ReloginDialogComponent (SYR-0SQ9T)', () => {
  let listeners: Set<(ev: AgentLoginEvent) => void>;
  let startAgentLogin: ReturnType<typeof vi.fn>;
  let submitAgentLoginCode: ReturnType<typeof vi.fn>;
  let cancelAgentLogin: ReturnType<typeof vi.fn>;
  let navigate: ReturnType<typeof vi.fn>;
  let refreshAgentAccounts: ReturnType<typeof vi.fn>;
  let listAgentAccounts: ReturnType<typeof vi.fn>;
  let socketOpen: boolean;

  const baseReq: ReloginRequest = reloginRequest(codexLoggedOut());

  function emitLoginEvent(ev: Partial<AgentLoginEvent> & { kind: AgentLoginEvent['kind'] }): void {
    const loginId = ev.login_id ?? (startAgentLogin.mock.calls.at(-1)?.[0]?.login_id as string);
    const full: AgentLoginEvent = {
      login_id: loginId,
      worker_id: FIXTURE_WORKER_ID,
      account_id: 'codex',
      at: new Date().toISOString(),
      ...ev,
    };
    for (const fn of listeners) fn(full);
  }

  beforeEach(() => {
    listeners = new Set();
    socketOpen = true;
    startAgentLogin = vi.fn(() => socketOpen);
    submitAgentLoginCode = vi.fn(() => socketOpen);
    cancelAgentLogin = vi.fn(() => true);
    navigate = vi.fn(async () => true);
    refreshAgentAccounts = vi.fn(async () => ({}));
    listAgentAccounts = vi.fn(async () => ({ accounts: [] }));

    TestBed.configureTestingModule({
      imports: [ReloginDialogComponent],
      providers: [
        {
          provide: SyreSocketService,
          useValue: {
            onAgentLoginEvent: (fn: (ev: AgentLoginEvent) => void) => {
              listeners.add(fn);
              return () => listeners.delete(fn);
            },
            startAgentLogin,
            submitAgentLoginCode,
            cancelAgentLogin,
          },
        },
        {
          provide: ApiClientService,
          useValue: {
            listAgentAccounts,
            refreshAgentAccounts,
            createSession: vi.fn(async () => ({ task_id: 't-new' })),
          },
        },
        {
          provide: Router,
          useValue: {
            url: '/work',
            navigate,
          },
        },
        {
          provide: SessionNavService,
          useValue: { openTask: vi.fn() },
        },
      ],
    });

    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker({
      id: FIXTURE_WORKER_ID,
      sid: 'mdesk',
      name: 'desk',
      status: 'online',
    } as never);
    const accounts = TestBed.inject(AgentAccountsStore);
    accounts.apply([{ ...codexLoggedOut(), worker_id: FIXTURE_WORKER_ID }]);
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    vi.restoreAllMocks();
  });

  async function openDialog(req: ReloginRequest = baseReq) {
    const fixture = TestBed.createComponent(ReloginDialogComponent);
    const svc = TestBed.inject(ReloginService);
    svc.show({ ...req });
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement, svc };
  }

  it('starts agent.login.start and shows the sign-in page link and copyable device code without opening a terminal', async () => {
    const localSet = vi.spyOn(Storage.prototype, 'setItem');
    const consoleLog = vi.spyOn(console, 'log').mockImplementation(() => undefined);
    const consoleInfo = vi.spyOn(console, 'info').mockImplementation(() => undefined);
    const consoleWarn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });

    const { fixture, el } = await openDialog();

    expect(startAgentLogin).toHaveBeenCalledTimes(1);
    const startArg = startAgentLogin.mock.calls[0][0];
    expect(startArg).toEqual({ login_id: startArg.login_id, account_id: 'codex', provider: 'codex', profile_name: 'Codex' });
    expect(startArg).not.toHaveProperty('worker_id');
    expect(startArg.login_id).toBeTruthy();
    expect(el.querySelector('[data-testid="relogin-starting"]')).not.toBeNull();

    const secretUrl = 'https://auth.example.com/device?token=secret-url-token';
    const secretCode = 'ABCD-1234';
    emitLoginEvent({ kind: 'url', url: secretUrl });
    emitLoginEvent({ kind: 'user_code', user_code: secretCode });
    fixture.detectChanges();

    const link = el.querySelector('[data-testid="relogin-open-url"]') as HTMLAnchorElement;
    expect(link).not.toBeNull();
    expect(link.href).toBe(secretUrl);
    expect(link.target).toBe('_blank');
    expect(link.rel).toContain('noopener');

    const codeEl = el.querySelector('[data-testid="relogin-user-code"]')!;
    expect(codeEl.textContent?.trim()).toBe(secretCode);
    expect(el.querySelector('[data-testid="relogin-command"]')).toBeNull();

    (el.querySelector('[data-testid="relogin-copy-code"]') as HTMLButtonElement).click();
    await Promise.resolve();
    expect(writeText).toHaveBeenCalledWith(secretCode);

    // URL and code must never be written to localStorage or console output.
    for (const call of localSet.mock.calls) {
      expect(call.join(' ')).not.toContain(secretUrl);
      expect(call.join(' ')).not.toContain(secretCode);
    }
    for (const spy of [consoleLog, consoleInfo, consoleWarn]) {
      for (const call of spy.mock.calls) {
        expect(call.join(' ')).not.toContain(secretUrl);
        expect(call.join(' ')).not.toContain(secretCode);
      }
    }
  });

  it('ignores non-http(s) URLs and events for other login IDs', async () => {
    const { fixture, el } = await openDialog();
    emitLoginEvent({ kind: 'url', login_id: 'some-other-login', url: 'https://wrong.example.com' });
    emitLoginEvent({ kind: 'url', url: 'javascript:alert(1)' });
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="relogin-open-url"]')).toBeNull();
  });

  it('submits a pasted authorization code via agent.login.code and closes once the status probe says signed in', async () => {
    const { fixture, el, svc } = await openDialog();
    const loginId = startAgentLogin.mock.calls[0][0].login_id as string;

    emitLoginEvent({ kind: 'url', url: 'https://auth.example.com/oauth' });
    emitLoginEvent({ kind: 'needs_code', needs_code: true });
    fixture.detectChanges();

    const input = el.querySelector('[data-testid="relogin-code-input"]') as HTMLInputElement;
    expect(input).not.toBeNull();
    input.value = '  auth-code-999  ';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    (el.querySelector('[data-testid="relogin-code-form"]') as HTMLFormElement).dispatchEvent(new Event('submit'));
    fixture.detectChanges();

    expect(submitAgentLoginCode).toHaveBeenCalledWith({
      login_id: loginId,
      code: 'auth-code-999',
    });
    expect(input.value).toBe('');

    // Status probe updates the account to signed in -> dialog closes without cancelling.
    const accounts = TestBed.inject(AgentAccountsStore);
    const signedIn = { ...codexLoggedOut(), auth: { state: 'ok' as const } };
    accounts.apply([{ ...signedIn, worker_id: FIXTURE_WORKER_ID }]);
    fixture.detectChanges();
    await fixture.whenStable();

    expect(svc.request()).toBeNull();
    expect(cancelAgentLogin).not.toHaveBeenCalled();
  });

  it('stays open for an account the probe still reports signed in (its agent rejected the login)', async () => {
    const accounts = TestBed.inject(AgentAccountsStore);
    const signedIn = { ...codexLoggedOut(), auth: { state: 'ok' as const } };
    accounts.apply([{ ...signedIn, worker_id: FIXTURE_WORKER_ID }]);
    const { fixture, el, svc } = await openDialog();
    expect(svc.request()).not.toBeNull();
    expect(el.textContent).toContain('needs you to sign in again');
    expect(startAgentLogin).toHaveBeenCalledTimes(1);
    // A later probe that still says signed in does not close it either.
    accounts.apply([{ ...signedIn, worker_id: FIXTURE_WORKER_ID }]);
    fixture.detectChanges();
    await fixture.whenStable();
    expect(svc.request()).not.toBeNull();
  });

  it('refreshes account status on done event and closes when probe confirms signed in', async () => {
    const signedIn = { ...codexLoggedOut(), auth: { state: 'ok' as const } };
    listAgentAccounts.mockResolvedValue({
      accounts: [{ ...signedIn, worker_id: FIXTURE_WORKER_ID }],
    });

    const { fixture, svc } = await openDialog();
    emitLoginEvent({ kind: 'done' });
    fixture.detectChanges();
    await fixture.whenStable();
    await Promise.resolve();
    fixture.detectChanges();

    expect(refreshAgentAccounts).toHaveBeenCalledWith({ account_id: 'codex' });
    expect(svc.request()).toBeNull();
    expect(cancelAgentLogin).not.toHaveBeenCalled();
  });

  it('opens the live login PTY in the terminal view on handover without cancelling it', async () => {
    const { fixture, svc } = await openDialog();
    const loginId = startAgentLogin.mock.calls[0][0].login_id as string;

    emitLoginEvent({ kind: 'handover', pty_id: 'pty-login-42', message: 'unrecognized screen' });
    fixture.detectChanges();

    expect(svc.request()).toBeNull();
    expect(cancelAgentLogin).not.toHaveBeenCalled();
    expect(svc.handover('pty-login-42')).toMatchObject({
      ptyId: 'pty-login-42',
      loginId,
      workerId: FIXTURE_WORKER_ID,
      accountId: 'codex',
      label: 'Codex',
    });
    expect(navigate).toHaveBeenCalledWith(['/work'], { queryParams: { login: 'pty-login-42' } });

    // Cancelling the handover tab sends agent.login.cancel and removes the tab.
    svc.cancelHandover('pty-login-42');
    expect(cancelAgentLogin).toHaveBeenCalledWith({ login_id: loginId });

    expect(svc.handover('pty-login-42')).toBeUndefined();
  });

  it('sends agent.login.cancel on Cancel and stops the login on the worker', async () => {
    const { fixture, el, svc } = await openDialog();
    const loginId = startAgentLogin.mock.calls[0][0].login_id as string;

    emitLoginEvent({ kind: 'url', url: 'https://auth.example.com/device' });
    fixture.detectChanges();

    (el.querySelector('[data-testid="relogin-cancel"]') as HTMLButtonElement).click();
    fixture.detectChanges();

    expect(cancelAgentLogin).toHaveBeenCalledWith({ login_id: loginId });

    expect(svc.request()).toBeNull();
  });

  it('names the machine running the sign-in once the hub picks one', async () => {
    const { fixture, el } = await openDialog();
    expect(el.querySelector('[data-testid="relogin-starting"]')?.textContent).toContain('Starting sign-in…');
    expect(fixture.componentInstance.hostName()).toBe('');
    emitLoginEvent({ kind: 'user_code', user_code: 'X' });
    fixture.detectChanges();
    expect(fixture.componentInstance.hostName()).toBe('desk');
  });

  it('shows the error and a vault hint when the sign-in fails, and Try again restarts it', async () => {
    const { fixture, el, svc } = await openDialog();
    const firstId = startAgentLogin.mock.calls[0][0].login_id as string;

    emitLoginEvent({ kind: 'error', message: 'no login command registered for agent "custom" ("login")' });
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="relogin-fallback-reason"]')?.textContent).toContain('no login command registered');
    expect(el.querySelector('[data-testid="relogin-vault-hint"]')?.textContent).toContain('Credential Vault');
    expect(el.querySelector('[data-testid="relogin-command"]')).toBeNull();

    (el.querySelector('[data-testid="relogin-retry"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(startAgentLogin).toHaveBeenCalledTimes(2);
    const again = startAgentLogin.mock.calls[1][0];
    expect(again).toMatchObject({ account_id: 'codex', provider: 'codex', profile_name: 'Codex' });
    expect(again.login_id).not.toBe(firstId);
    expect(el.querySelector('[data-testid="relogin-starting"]')).not.toBeNull();
    expect(svc.request()).not.toBeNull();

    // Close from the fallback closes the dialog.
    emitLoginEvent({ kind: 'error', message: 'boom' });
    fixture.detectChanges();
    (el.querySelector('[data-testid="relogin-cancel"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(svc.request()).toBeNull();
  });

  it('shows the fallback immediately if the live socket is not connected', async () => {
    socketOpen = false;
    const { el } = await openDialog();

    expect(el.querySelector('[data-testid="relogin-fallback-reason"]')?.textContent).toContain('live connection to the hub is down');
    expect(el.querySelector('[data-testid="relogin-vault-hint"]')).not.toBeNull();
  });
});