import { fireEvent, render, screen, waitFor, within } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { AgentLoginEvent, AgentLoginStart, LoginFlowKind } from '../../core/models/agent-chat.models';
import type { Worker } from '../../core/models/syre.models';
import { codexLoggedOut, fleetAccount } from '../../testing/agent-chat.fixtures';
import { ReloginDialog } from './ReloginDialog';
import type { ReloginRequest } from './relogin.service';

type LoginEventInit = Omit<AgentLoginEvent, 'login_id' | 'account_id' | 'at'>;

function setup(req: Partial<ReloginRequest> = {}) {
  const app = createAppContainer({ hostWindow: null });
  app.fleet.upsertWorker({ id: 'w-1', name: 'bocabox' } as unknown as Worker);
  let listener: ((ev: AgentLoginEvent) => void) | null = null;
  vi.spyOn(app.socket, 'onAgentLoginEvent').mockImplementation((l) => {
    listener = l;
    return () => {
      listener = null;
    };
  });
  const start = vi.spyOn(app.socket, 'startAgentLogin').mockReturnValue(true);
  const submit = vi.spyOn(app.socket, 'submitAgentLoginCode').mockReturnValue(true);
  const cancel = vi.spyOn(app.socket, 'cancelAgentLogin').mockReturnValue(true);
  vi.spyOn(app.subscriptions, 'refresh').mockResolvedValue(undefined);
  app.relogin.request.set({
    accountId: '',
    provider: 'codex',
    loginFlows: ['device_code'],
    subscriptionName: 'Codex2',
    label: 'Codex2',
    mode: 'add',
    workerId: 'w-1',
    ...req,
  });
  flush();
  const view = render(() => (
    <AppContext value={app}>
      <ReloginDialog />
    </AppContext>
  ));
  flush();
  const loginId = () => (start.mock.calls[0]?.[0] as AgentLoginStart).login_id ?? '';
  const emit = (ev: LoginEventInit) => {
    listener?.({ login_id: loginId(), account_id: '', worker_id: 'w-1', at: '', ...ev });
    flush();
  };
  const dialog = () => screen.getByRole('dialog');
  return { app, view, emit, start, submit, cancel, dialog };
}

function stubClipboard(ok: boolean) {
  const writeText = ok ? vi.fn().mockResolvedValue(undefined) : vi.fn().mockRejectedValue(new Error('denied'));
  Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
  return writeText;
}

function spinners() {
  return screen.queryAllByTestId('relogin-spinner');
}

function ghosts() {
  return [...document.querySelectorAll<HTMLElement>('.sy-relogin-ghost')];
}

function ghostText() {
  return ghosts()
    .map((g) => g.textContent ?? '')
    .join('\n');
}

function progressStates() {
  return [...screen.getByTestId('relogin-progress').querySelectorAll('[data-state]')].map((el) =>
    el.getAttribute('data-state'),
  );
}

describe('ReloginDialog', () => {
  beforeEach(() => {
    stubClipboard(true);
  });
  afterEach(() => {
    Reflect.deleteProperty(navigator, 'clipboard');
    vi.restoreAllMocks();
  });

  it('shows the agent, the label and fleet-wide copy, never the machine, and waits for the link', () => {
    const { dialog, view } = setup({ provider: 'claude', label: 'Claude2', mode: 'reauth', accountId: '' });
    expect(screen.getByRole('heading', { name: 'Claude2 subscription' })).toBeInTheDocument();
    expect(dialog()).toHaveTextContent('Sign in again to renew it for your whole fleet.');
    expect(screen.getByTestId('relogin-starting')).toHaveTextContent('Getting a sign-in link…');
    expect(dialog()).not.toHaveTextContent('bocabox');
    expect(dialog()).not.toHaveTextContent('Work');
    expect(screen.queryByTestId('relogin-progress')).toBeNull();
    view.unmount();
  });

  it('device_code: copy, open, wait, then success', async () => {
    const writeText = stubClipboard(true);
    const { emit, dialog, view } = setup();
    expect(dialog()).toHaveTextContent('Sign in to use it across your fleet.');

    emit({ kind: 'url', flow: 'device_code', url: 'https://auth.openai.com/codex/device' });
    // The copy step needs the code too: still starting.
    expect(screen.getByTestId('relogin-starting')).toBeInTheDocument();
    emit({ kind: 'user_code', flow: 'device_code', user_code: '7KQD-M2XF' });

    const copyStep = screen.getByTestId('relogin-step-copy');
    expect(copyStep).toHaveTextContent('Copy your one-time code');
    expect(copyStep).toHaveTextContent("You'll enter it on OpenAI's website next.");
    expect(screen.getByTestId('relogin-user-code')).toHaveTextContent('7KQD-M2XF');
    expect(progressStates()).toEqual(['current', 'upcoming', 'upcoming']);
    expect(screen.getByTestId('relogin-progress')).toHaveTextContent('Step 1 of 3');
    expect(spinners()).toHaveLength(0);
    expect(screen.queryByTestId('relogin-step-open')).toBeNull();

    fireEvent.click(screen.getByTestId('relogin-copy-code'));
    await waitFor(() => expect(screen.getByTestId('relogin-copy-code')).toHaveTextContent('Copied'));
    expect(writeText).toHaveBeenCalledWith('7KQD-M2XF');

    const openStep = await screen.findByTestId('relogin-step-open');
    expect(openStep).toHaveTextContent("Approve on OpenAI's website");
    expect(openStep).toHaveTextContent('Sign in, enter the code, and approve.');
    expect(openStep).toHaveTextContent('Signing in with another browser profile?');
    const row = screen.getByTestId('relogin-done-row');
    expect(row).toHaveTextContent('Code copied');
    expect(row).toHaveTextContent('7KQD-M2XF');
    expect(progressStates()).toEqual(['done', 'current', 'upcoming']);
    expect(spinners()).toHaveLength(0);
    const open = screen.getByTestId('relogin-open-url');
    expect(open).toHaveAttribute('href', 'https://auth.openai.com/codex/device');
    expect(open).toHaveAttribute('target', '_blank');
    expect(open).toHaveAttribute('rel', 'noopener noreferrer');
    expect(open).toHaveTextContent('Open auth.openai.com');
    await waitFor(() => expect(document.activeElement).toBe(open));

    fireEvent.click(open);
    flush();
    const wait = screen.getByTestId('relogin-step-wait');
    expect(wait).toHaveTextContent('Waiting for OpenAI…');
    expect(wait).toHaveTextContent('Finish in your browser. This moves on by itself once OpenAI confirms.');
    expect(within(wait).getByRole('status')).toBeInTheDocument();
    expect(screen.queryByTestId('relogin-check-code')).toBeNull();
    expect(screen.getAllByTestId('relogin-done-row').map((r) => r.textContent)).toEqual([
      'Code copied7KQD-M2XF',
      'Opened auth.openai.com',
    ]);
    expect(progressStates()).toEqual(['done', 'done', 'current']);
    expect(spinners()).toHaveLength(1);

    emit({ kind: 'done', flow: 'device_code' });
    expect(screen.getByTestId('relogin-success')).toHaveTextContent('Codex2 is connected');
    expect(screen.getByTestId('relogin-success')).toHaveTextContent('Saved to Agents.');
    expect(screen.queryByTestId('relogin-progress')).toBeNull();
    expect(dialog()).not.toHaveTextContent('bocabox');
    view.unmount();
  });

  it('a refused clipboard selects the code, says how to copy it and offers Continue', async () => {
    stubClipboard(false);
    const { emit, view } = setup();
    emit({ kind: 'url', flow: 'device_code', url: 'https://github.com/login/device' });
    emit({ kind: 'user_code', flow: 'device_code', user_code: 'ABCD-1234' });

    fireEvent.click(screen.getByTestId('relogin-copy-code'));
    const manual = await screen.findByTestId('relogin-copy-manual');
    expect(manual).toHaveTextContent(/Press (Ctrl\+C|⌘C) to copy it/);
    expect(window.getSelection()?.toString()).toBe('ABCD-1234');
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.getByTestId('relogin-step-copy')).toBeInTheDocument();

    fireEvent.click(screen.getByTestId('relogin-copy-continue'));
    flush();
    expect(screen.getByTestId('relogin-step-open')).toBeInTheDocument();
    view.unmount();
  });

  it('a folded step reopens, and finishing it returns to the furthest step', async () => {
    const { emit, view } = setup();
    emit({ kind: 'url', flow: 'device_code', url: 'https://auth.openai.com/codex/device' });
    emit({ kind: 'user_code', flow: 'device_code', user_code: '7KQD-M2XF' });
    fireEvent.click(screen.getByTestId('relogin-copy-code'));
    await screen.findByTestId('relogin-step-open');
    fireEvent.click(screen.getByTestId('relogin-open-url'));
    flush();
    expect(screen.getByTestId('relogin-step-wait')).toBeInTheDocument();

    // Reopen the copy step: its card comes back, the open step stays folded, wait hides.
    const copyRow = screen.getAllByTestId('relogin-done-row').find((r) => r.dataset['step'] === 'copy');
    fireEvent.click(copyRow!);
    flush();
    expect(screen.getByTestId('relogin-step-copy')).toBeInTheDocument();
    expect(screen.queryByTestId('relogin-step-wait')).toBeNull();
    expect(screen.getAllByTestId('relogin-done-row').map((r) => r.dataset['step'])).toEqual(['open']);
    expect(progressStates()).toEqual(['current', 'done', 'upcoming']);
    expect(screen.getByTestId('relogin-progress')).toHaveTextContent('Step 1 of 3');

    fireEvent.click(screen.getByTestId('relogin-copy-code'));
    await waitFor(() => expect(screen.getByTestId('relogin-step-wait')).toBeInTheDocument());
    expect(screen.queryByTestId('relogin-step-open')).toBeNull();
    expect(progressStates()).toEqual(['done', 'done', 'current']);
    view.unmount();
  });

  it('device_link: open, then wait shows the code to check', () => {
    const { emit, view } = setup({ provider: 'grok', label: 'Grok', subscriptionName: 'Grok' });
    emit({ kind: 'url', flow: 'device_link', url: 'https://accounts.x.ai/device?code=H4TR-92LC' });
    expect(screen.getByTestId('relogin-starting')).toBeInTheDocument();
    emit({ kind: 'user_code', flow: 'device_link', user_code: 'H4TR-92LC' });

    const open = screen.getByTestId('relogin-step-open');
    expect(open).toHaveTextContent("Approve on xAI's website");
    expect(open).toHaveTextContent('Sign in and approve. The link already carries your code.');
    expect(screen.queryByTestId('relogin-step-copy')).toBeNull();
    expect(screen.getByTestId('relogin-progress')).toHaveTextContent('Step 1 of 2');
    expect(spinners()).toHaveLength(0);

    fireEvent.click(screen.getByTestId('relogin-open-url'));
    flush();
    expect(screen.getByTestId('relogin-done-row')).toHaveTextContent('Opened accounts.x.ai');
    const check = screen.getByTestId('relogin-check-code');
    expect(check).toHaveTextContent('The page should show');
    expect(check).toHaveTextContent('H4TR-92LC');
    expect(screen.getByTestId('relogin-step-wait')).toHaveTextContent('Waiting for xAI…');

    emit({ kind: 'done', flow: 'device_link' });
    expect(screen.getByTestId('relogin-success')).toHaveTextContent('Grok is connected');
    view.unmount();
  });

  it('paste_back: open, paste, Connect shows Checking, then success', async () => {
    const { emit, submit, view } = setup({ provider: 'claude', label: 'Claude2', subscriptionName: 'Claude2' });
    emit({ kind: 'url', flow: 'paste_back', url: 'https://claude.ai/oauth/authorize?x=1' });

    const open = screen.getByTestId('relogin-step-open');
    expect(open).toHaveTextContent("Sign in on Anthropic's website");
    expect(open).toHaveTextContent('Approve access, then copy the code it shows you.');
    expect(spinners()).toHaveLength(0);

    // Copy link finishes the step too.
    fireEvent.click(screen.getByTestId('relogin-copy-url'));
    await screen.findByTestId('relogin-step-paste');
    emit({ kind: 'needs_code', flow: 'paste_back', needs_code: true });

    expect(screen.getByLabelText('Paste your authorization code')).toBe(screen.getByTestId('relogin-code-input'));
    expect(screen.getByTestId('relogin-step-paste')).toHaveTextContent('Anthropic shows it once you approve.');
    expect(screen.getByTestId('relogin-done-row')).toHaveTextContent('Opened claude.ai');
    expect(screen.getByTestId('relogin-progress')).toHaveTextContent('Step 2 of 2');
    expect(screen.getByTestId('relogin-open-again')).toHaveTextContent('Open claude.ai again');
    const connect = screen.getByTestId('relogin-code-submit');
    expect(connect).toBeDisabled();
    expect(connect).toHaveTextContent('Connect');
    expect(spinners()).toHaveLength(0);
    await waitFor(() => expect(document.activeElement).toBe(screen.getByTestId('relogin-code-input')));

    fireEvent.input(screen.getByTestId('relogin-code-input'), { target: { value: 'abc#123' } });
    flush();
    expect(connect).toBeEnabled();
    fireEvent.submit(screen.getByTestId('relogin-step-paste'));
    flush();
    expect(submit).toHaveBeenCalledWith(expect.objectContaining({ code: 'abc#123' }));
    expect(connect).toHaveTextContent('Checking');
    expect(within(connect).getByTestId('relogin-spinner')).toBeInTheDocument();
    expect(spinners()).toHaveLength(1);

    emit({ kind: 'done', flow: 'paste_back' });
    expect(screen.getByTestId('relogin-success')).toHaveTextContent('Claude2 is connected');
    view.unmount();
  });

  it('paste_back that finishes without asking for a code (Antigravity) just succeeds', () => {
    const { emit, view } = setup({ provider: 'agy', label: 'Antigravity', subscriptionName: 'Antigravity' });
    emit({ kind: 'url', flow: 'paste_back', url: 'https://accounts.google.com/o/oauth2/auth?x=1' });
    expect(screen.getByTestId('relogin-step-open')).toHaveTextContent("Sign in on Google's website");
    fireEvent.click(screen.getByTestId('relogin-open-url'));
    flush();
    expect(screen.getByTestId('relogin-step-paste')).toBeInTheDocument();
    emit({ kind: 'done', flow: 'paste_back' });
    expect(screen.getByTestId('relogin-success')).toHaveTextContent('Antigravity is connected');
    view.unmount();
  });

  it('browser_link: open, then wait with the localhost relay and no machine name', () => {
    const { emit, dialog, view } = setup({ provider: 'grok', label: 'Grok' });
    emit({ kind: 'url', flow: 'browser_link', url: 'https://accounts.x.ai/oauth?x=1' });
    expect(screen.getByTestId('relogin-step-open')).toHaveTextContent('Sign in and approve.');
    expect(screen.getByTestId('relogin-progress')).toHaveTextContent('Step 1 of 2');
    fireEvent.click(screen.getByTestId('relogin-open-url'));
    flush();

    expect(screen.getByTestId('relogin-step-wait')).toHaveTextContent('Waiting for xAI…');
    expect(screen.queryByTestId('relogin-check-code')).toBeNull();
    fireEvent.click(screen.getByTestId('relogin-callback-toggle'));
    flush();
    expect(screen.getByTestId('relogin-callback-form')).toHaveTextContent(
      'paste it here so Syre can finish signing in.',
    );
    expect(dialog()).not.toHaveTextContent('bocabox');
    expect(dialog()).not.toHaveTextContent('remote machine');

    emit({ kind: 'done', flow: 'browser_link' });
    expect(screen.getByTestId('relogin-success')).toBeInTheDocument();
    view.unmount();
  });

  it('a reauth trusts done: success at once, while the account still reads signed out', () => {
    const { app, emit, view } = setup({ provider: 'codex', label: 'Codex', mode: 'reauth', accountId: 'codex' });
    app.agentAccounts.apply([fleetAccount(codexLoggedOut(), 'w-1')]);
    flush();
    const refresh = vi.spyOn(app.agentAccounts, 'refresh');
    emit({ kind: 'url', flow: 'device_code', url: 'https://auth.openai.com/codex/device' });
    emit({ kind: 'user_code', flow: 'device_code', user_code: '7KQD-M2XF' });
    emit({ kind: 'done', flow: 'device_code' });
    expect(screen.getByTestId('relogin-success')).toHaveTextContent('Codex is connected');
    expect(app.agentAccounts.find('codex')?.auth?.state).toBe('logged_out');
    expect(refresh).not.toHaveBeenCalled();
    expect(screen.queryByTestId('relogin-fallback-reason')).toBeNull();
    view.unmount();
  });

  it('closing cancels the login on the worker', () => {
    const { emit, cancel, app, view } = setup();
    emit({ kind: 'url', flow: 'browser_link', url: 'https://accounts.x.ai/oauth?x=1' });
    fireEvent.click(screen.getByTestId('relogin-close'));
    flush();
    expect(cancel).toHaveBeenCalledTimes(1);
    expect(app.relogin.request()).toBeNull();
    view.unmount();
  });

  it('an error shows the fallback with Close and Try again', () => {
    const { emit, start, view } = setup();
    emit({ kind: 'error', flow: 'device_code', message: 'The CLI exited.' });
    expect(screen.getByTestId('relogin-fallback-reason')).toHaveTextContent('The CLI exited.');
    expect(screen.getByTestId('relogin-cancel')).toHaveTextContent('Close');
    fireEvent.click(screen.getByTestId('relogin-retry'));
    flush();
    expect(start).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId('relogin-starting')).toBeInTheDocument();
    view.unmount();
  });

  it.each<[LoginFlowKind, string]>([
    ['device_code', 'copy'],
    ['device_link', 'open'],
    ['paste_back', 'open'],
    ['browser_link', 'open'],
  ])('%s starts at the %s step', (flow, first) => {
    const { emit, view } = setup();
    emit({ kind: 'url', flow, url: 'https://example.com/login' });
    emit({ kind: 'user_code', flow, user_code: 'CODE-0000' });
    expect(screen.getByTestId(`relogin-step-${first}`)).toBeInTheDocument();
    view.unmount();
  });
  describe('reserved height', () => {
    it("lays out every state of the agent's candidate kinds while still starting", () => {
      const { view } = setup({ provider: 'grok', label: 'Grok', loginFlows: ['device_link', 'browser_link'] });
      expect(screen.getByTestId('relogin-starting')).toBeInTheDocument();
      const text = ghostText();
      // Both of Grok's flows are reserved before the worker says which one it is.
      expect(text).toContain("Approve on xAI's website");
      expect(text).toContain('Sign in and approve. The link already carries your code.');
      expect(text).toContain('The page should show');
      expect(text).toContain('Browser redirected to a localhost page that failed to load?');
      expect(text).toContain('Opened accounts.example.com');
      expect(text).toContain('Getting a sign-in link…');
      expect(text).toContain('Grok is connected');
      expect(text).not.toContain('Copy your one-time code');
      expect(text).not.toContain('Paste your authorization code');
      view.unmount();
    });

    it('ghosts are hidden, inert and carry no ids, test ids or roles', () => {
      const { emit, view } = setup();
      emit({ kind: 'url', flow: 'device_code', url: 'https://auth.openai.com/codex/device' });
      emit({ kind: 'user_code', flow: 'device_code', user_code: '7KQD-M2XF' });
      expect(ghosts().length).toBeGreaterThan(0);
      for (const g of ghosts()) {
        expect(g).toHaveAttribute('aria-hidden', 'true');
        expect(g).toHaveAttribute('inert');
        expect([...g.querySelectorAll('[data-testid], [id], [role], [data-relogin-focus], [for], a[href]')].map((e) => e.outerHTML.slice(0, 120))).toEqual([]);
      }
      // Every test id is in the live layer, and role queries find only the live controls.
      for (const el of document.querySelectorAll('[data-testid]')) {
        expect(el.closest('.sy-relogin-ghost')).toBeNull();
      }
      expect(screen.getAllByRole('button', { name: 'Copy code' })).toHaveLength(1);
      expect(screen.queryByRole('button', { name: 'Copy link' })).toBeNull();
      expect(screen.queryByRole('status')).toBeNull();
      expect(ghostText()).toContain('Copy link');
      view.unmount();
    });

    it('ghosts show placeholders until the login gives the real code and host', () => {
      const { emit, view } = setup();
      expect(ghostText()).toContain('XXXX-XXXX');
      expect(ghostText()).toContain('Open accounts.example.com');
      emit({ kind: 'url', flow: 'device_code', url: 'https://auth.openai.com/codex/device' });
      emit({ kind: 'user_code', flow: 'device_code', user_code: '7KQD-M2XF' });
      expect(ghostText()).not.toContain('XXXX-XXXX');
      expect(ghostText()).toContain('7KQD-M2XF');
      expect(ghostText()).toContain('Opened auth.openai.com');
      view.unmount();
    });

    it('with no built-in flow it reserves the kind the worker names once it does', () => {
      const { emit, view } = setup({ provider: 'claude', label: 'Claude2', loginFlows: [] });
      expect(ghostText()).not.toContain('Paste your authorization code');
      emit({ kind: 'url', flow: 'paste_back', url: 'https://claude.ai/oauth/authorize?x=1' });
      expect(ghostText()).toContain('Paste your authorization code');
      expect(screen.getByTestId('relogin-step-open')).toBeInTheDocument();
      view.unmount();
    });

    it('the fallback is never reserved', () => {
      const { emit, view } = setup();
      emit({ kind: 'error', flow: 'device_code', message: 'The CLI exited.' });
      expect(ghostText()).not.toContain('The CLI exited.');
      expect(ghostText()).not.toContain('Try again');
      expect(screen.getByTestId('relogin-retry')).toBeInTheDocument();
      view.unmount();
    });
  });
});
