import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FIXTURE_WORKER_ID, claude2Account, claudeAccount, codexLoggedOut, grokAccount } from '../../testing/agent-chat.fixtures';
import { Ticket, Worker } from '../core/models/syre.models';
import { ApiClientService, ApiError } from '../core/services/api-client.service';
import { AgentAccountsStore } from '../core/state/agent-accounts.store';
import { AgentChatStore } from '../core/state/agent-chat.store';
import { OrchestratorStore } from '../core/state/orchestrator.store';
import { FleetStore } from '../core/state/fleet.store';
import { TicketStore } from '../core/state/ticket.store';
import { resetTooltipWarmState } from '../shared/tooltip.directive';
import { SessionDispatchModalComponent, SessionDispatchRequest } from './session-dispatch-modal.component';

const worker = (id: string, name: string): Worker => ({
  id,
  sid: id,
  name,
  host_group: 'default',
  os: 'darwin',
  arch: 'arm64',
  isolation: 'host',
  permission_mode: 'full_access',
  agents: ['claude', 'shell'],
  tags: {},
  max_concurrent: 4,
  status: 'online',
  last_seen_at: '',
});

const workTicket: Ticket = {
  id: 't1',
  sid: 'SYR-H2N68',
  project_id: 'p1',
  kind: 'feature',
  title: 'Project-first New session flow',
  acceptance: [],
  labels: [],
  priority: 'P2',
  status: 'ready',
  created_at: '',
  updated_at: '',
};

@Component({
  standalone: true,
  imports: [SessionDispatchModalComponent],
  template: `<app-session-dispatch-modal [request]="request()" (close)="closed = closed + 1" (started)="started.push($event)" />`,
})
class Host {
  readonly request = signal<SessionDispatchRequest>({ kind: 'chat', worker: null });
  closed = 0;
  started: string[] = [];
}

describe('SessionDispatchModalComponent (shared composer)', () => {
  let createSession: ReturnType<typeof vi.fn>;
  let createAgentChat: ReturnType<typeof vi.fn>;
  let setTaskControl: ReturnType<typeof vi.fn>;
  let getTicket: ReturnType<typeof vi.fn>;
  let sendTurn: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    resetTooltipWarmState();
    createSession = vi.fn(async () => ({ task_id: 'task-1', status: 'queued' }));
    createAgentChat = vi.fn(async (req: Record<string, unknown>) => ({
      id: 'chat-1',
      sid: 'c-new01',
      title: (req['title'] as string) || 'New chat',
      backend: 'agent',
      status: 'idle',
      created_at: '',
      updated_at: '',
      ...req,
    }));
    setTaskControl = vi.fn(async () => ({ ok: true }));
    getTicket = vi.fn(async () => ({ ticket: workTicket, blocked_by: [], repo_bindings: [{ ticket_id: 't1', repo_id: 'r1' }] }));
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: { createSession, createAgentChat, setTaskControl, loadHolds: vi.fn(), listHolds: vi.fn(async () => ({ holds: [] })), setUnauthorizedHandler: vi.fn(), uploadAttachment: vi.fn(), listDirectory: vi.fn(async () => ({ entries: [] })), getTicket },
        },
      ],
    });
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker(FIXTURE_WORKER_ID, 'studio'));
    fleet.upsertWorker(worker('w-empty', 'oldbox'));
    vi.spyOn(fleet, 'refresh').mockResolvedValue();
    vi.spyOn(fleet, 'loadSettings').mockResolvedValue();
    const accounts = TestBed.inject(AgentAccountsStore);
    accounts.byWorker.set({ [FIXTURE_WORKER_ID]: [claudeAccount(), claude2Account(), codexLoggedOut(), grokAccount()] });
    const agentChat = TestBed.inject(AgentChatStore);
    sendTurn = vi.spyOn(agentChat, 'send').mockReturnValue(true);
    TestBed.inject(OrchestratorStore).activeSessionId.set('exec-chat-1');
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    TestBed.resetTestingModule();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
  });

  async function setup(req: SessionDispatchRequest = { kind: 'chat', worker: worker(FIXTURE_WORKER_ID, 'studio') }) {
    const fixture = TestBed.createComponent(Host);
    fixture.componentInstance.request.set(req);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    const render = async () => {
      fixture.detectChanges();
      await fixture.whenStable();
      // Let the async createSession / refresh chain settle.
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
    };
    const $ = <T extends Element = HTMLElement>(sel: string) => el.querySelector(sel) as T;
    return { fixture, el, render, $, host: fixture.componentInstance };
  }

  it('reuses the composer pickers with the machine’s real models, efforts and approval modes', async () => {
    const { $, el, render } = await setup();
    expect($('[data-testid="dispatch-composer"]')).toBeTruthy();
    expect($('[data-testid="account-chip"]').textContent).toContain('Claude');
    expect($('[data-testid="model-trigger"]').textContent?.trim()).toBe('Sonnet 5.5 Med');
    expect($('[data-testid="approval-chip"]').textContent).toContain('Ask for approval');
    expect($('[data-testid="context-machine"]').textContent).toContain('studio');
    // No attachments (the dispatch API has none) and no legacy selects.
    expect($('[aria-label="Attach file"]')).toBeNull();
    expect(el.querySelector('select:not(#wc-project)')).toBeNull();

    $<HTMLButtonElement>('[data-testid="approval-chip"]').click();
    await render();
    (el.querySelector('[data-mode="acceptEdits"]') as HTMLButtonElement).click();
    await render();
    $<HTMLButtonElement>('[data-testid="model-trigger"]').click();
    await render();
    (el.querySelector('[data-effort="high"]') as HTMLButtonElement).click();
    await render();

    const ta = $<HTMLTextAreaElement>('textarea');
    ta.value = 'Fix the flaky test';
    ta.dispatchEvent(new Event('input'));
    // No project: the repo step is a folder; the branch appears once one is typed.
    expect($('[data-testid="wc-branch"]')).toBeNull();
    const folder = $<HTMLInputElement>('[data-testid="wc-repo-input"]');
    folder.value = '~/src/app';
    folder.dispatchEvent(new Event('input'));
    folder.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    await render();
    $<HTMLInputElement>('[data-testid="wc-branch"]').value = 'feat/x';
    $<HTMLInputElement>('[data-testid="wc-branch"]').dispatchEvent(new Event('input'));
    await render();
    $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
    await render();

    expect(createSession).not.toHaveBeenCalled();
    expect(createAgentChat).toHaveBeenCalledTimes(1);
    expect(createAgentChat.mock.calls[0][0]).toMatchObject({
      worker_id: FIXTURE_WORKER_ID,
      agent: 'claude',
      account_id: 'claude',
      model: 'sonnet',
      effort: 'high',
      approval_mode: 'acceptEdits',
      cwd: '~/src/app',
      branch: 'feat/x',
      use_worktree: true,
      fleet_tools: false,
      title: 'Fix the flaky test',
      title_source: 'prompt',
    });
    expect(sendTurn).toHaveBeenCalledTimes(1);
    expect(sendTurn).toHaveBeenCalledWith(expect.objectContaining({ id: 'chat-1', sid: 'c-new01' }), 'Fix the flaky test', []);
    expect(TestBed.inject(OrchestratorStore).activeSessionId()).toBe('exec-chat-1');
  });

  it('starts a blank chat session with an empty prompt from the single primary button without sending a turn', async () => {
    const { $, render, host } = await setup();
    // One primary action: the composer's own send button is hidden inside the dialog.
    expect($('[data-testid="send-button"]')).toBeNull();
    const send = $<HTMLButtonElement>('[data-testid="dispatch-submit"]');
    expect(send.textContent?.trim()).toBe('Start session');
    expect(send.disabled).toBe(false);
    send.click();
    await render();
    expect(createSession).not.toHaveBeenCalled();
    expect(createAgentChat).toHaveBeenCalledTimes(1);
    expect(createAgentChat.mock.calls[0][0]).toMatchObject({ account_id: 'claude', use_worktree: false, fleet_tools: false });
    expect(sendTurn).not.toHaveBeenCalled();
    expect(host.started).toEqual(['c-new01']);
    expect(host.closed).toBe(1);
    expect(TestBed.inject(OrchestratorStore).activeSessionId()).toBe('exec-chat-1');
  });

  it('switching account sends that account’s agent and defaults', async () => {
    const { $, el, render } = await setup();
    $<HTMLButtonElement>('[data-testid="account-chip"]').click();
    await render();
    (el.querySelector('[data-account="grok"]') as HTMLButtonElement).click();
    await render();
    $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
    await render();
    expect(createSession).not.toHaveBeenCalled();
    expect(createAgentChat.mock.calls[0][0]).toMatchObject({ agent: 'grok', account_id: 'grok', model: 'auto', approval_mode: 'ask' });
    expect(createAgentChat.mock.calls[0][0].effort).toBeUndefined();
  });

  it('does not offer a Terminal toggle in the New session dialog (SYR-82KQ8)', async () => {
    const { $ } = await setup();
    expect($('[data-testid="dispatch-kind-terminal"]')).toBeNull();
    expect($('[data-testid="dispatch-shell"]')).toBeNull();
  });

  it('opens an agent chat session without taking PTY terminal control', async () => {
    const { $, render } = await setup();
    $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
    await render();
    expect(createAgentChat).toHaveBeenCalledTimes(1);
    expect(createSession).not.toHaveBeenCalled();
    expect(setTaskControl).not.toHaveBeenCalled();
  });

  it('falls back to an agent select on machines without reported accounts', async () => {
    const { $, render } = await setup({ kind: 'chat', worker: worker('w-empty', 'oldbox') });
    expect($('[data-testid="dispatch-no-accounts"]').textContent).toContain('oldbox');
    expect($('[data-testid="dispatch-composer"]')).toBeNull();
    $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
    await render();
    expect(createSession).not.toHaveBeenCalled();
    expect(createAgentChat.mock.calls[0][0]).toMatchObject({ agent: 'claude', worker_id: 'w-empty', fleet_tools: false });
    expect(createAgentChat.mock.calls[0][0].account_id).toBeUndefined();
  });

  it('shows API errors and stays open', async () => {
    createAgentChat.mockRejectedValueOnce(new Error('No machine online'));
    const { $, render, host } = await setup();
    $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
    await render();
    expect($('[role="alert"]').textContent).toContain('No machine online');
    expect(host.closed).toBe(0);
  });

  it('places initial focus straight into the prompt textarea when opened', async () => {
    const { $, el, fixture } = await setup();
    document.body.appendChild(el);
    try {
      const ta = $<HTMLTextAreaElement>('[data-testid="composer-input"]');
      expect(ta).toBeTruthy();
      expect(ta.hasAttribute('data-dialog-focus')).toBe(true);
    } finally {
      fixture.destroy();
    }
  });
  describe('work context (SYR-K4JBS)', () => {
    function seedProject() {
      const fleet = TestBed.inject(FleetStore);
      fleet.projects.set([{ id: 'p1', sid: 'p1', name: 'Syre', is_default: false, created_at: '' }]);
      fleet.repos.set([
        { id: 'r1', sid: 'r1', project_id: 'p1', name: 'syre', remote_url: 'github.com/acme/syre', created_at: '' },
        { id: 'r2', sid: 'r2', project_id: 'p1', name: 'syre-web', remote_url: 'github.com/acme/syre-web', created_at: '' },
      ]);
      fleet.upsertWorker({
        ...worker(FIXTURE_WORKER_ID, 'studio'),
        facts: { cpu_cores: 8, ram_total_mb: 1, swap_total_mb: 0, swap_used_mb: 0, disk_total_gb: 100, disk_free_gb: 18, tmp_is_tmpfs: false, is_wsl: false, is_container: false, is_mac_container: false, is_vm: false, checkouts: [{ path: '/src/syre', remote_url: 'git@github.com:acme/syre.git' }] },
      });
      TestBed.inject(TicketStore).tickets.set([workTicket]);
    }

    it('from a ticket: the summary line, the derived branch, and the ticket, repo and checkout in the request', async () => {
      seedProject();
      const { $, el, render } = await setup({ kind: 'chat', worker: null, context: { ticketId: 't1' } });
      await render();
      const segments = Array.from(el.querySelectorAll('[data-testid^="wc-summary-"]')).map((b) => b.textContent?.trim());
      expect(segments).toEqual(['Syre', 'SYR-H2N68 Project-first New session flow', 'syre']);
      expect(el.querySelector('[data-testid="wc-project"]')).toBeNull();
      expect($<HTMLInputElement>('[data-testid="wc-branch"]').value).toBe('feat/syr-h2n68-project-first-new');
      expect($('[data-testid="wc-where-hint"]').textContent).toContain('checkout here · 18 GB free');
      $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
      await render();
      expect(createSession).not.toHaveBeenCalled();
      expect(createAgentChat.mock.calls[0][0]).toMatchObject({
        project_id: 'p1',
        ticket_id: 't1',
        repo_id: 'r1',
        cwd: '/src/syre',
        branch: 'feat/syr-h2n68-project-first-new',
        use_worktree: true,
        worker_id: FIXTURE_WORKER_ID,
      });
    });

    it('a new task: the request asks the hub to create its ticket, with the repos and the branch the dialog showed (SYR-177GB)', async () => {
      seedProject();
      const { $, render } = await setup({ kind: 'chat', worker: null, context: { projectId: 'p1', newTaskTitle: 'Fix the flaky proctree test', repoIds: ['r1'] } });
      await render();
      const branch = $<HTMLInputElement>('[data-testid="wc-branch"]').value;
      expect(branch).toBe('fix-the-flaky-proctree-test');
      $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
      await render();
      expect(createSession).not.toHaveBeenCalled();
      expect(createAgentChat).toHaveBeenCalledTimes(1);
      const req = createAgentChat.mock.calls[0][0];
      expect(req).toMatchObject({ project_id: 'p1', repo_id: 'r1', cwd: '/src/syre', branch, use_worktree: true, new_task: { title: 'Fix the flaky proctree test', repo_ids: ['r1'] } });
      expect(req.ticket_id).toBeUndefined();
    });

    it('a new task whose session failed to start: the error names the ticket, and a retry uses it', async () => {
      seedProject();
      createAgentChat.mockRejectedValueOnce(new ApiError('created SYR-NEW01 "Fix it", but the session didn\'t start: no machine', 400, { ticket_id: 't-new', ticket_sid: 'SYR-NEW01' }));
      const { $, render, host } = await setup({ kind: 'chat', worker: null, context: { projectId: 'p1', newTaskTitle: 'Fix it', repoIds: ['r1'] } });
      await render();
      $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
      await render();
      expect($('[role="alert"]').textContent).toContain('SYR-NEW01');
      expect(host.closed).toBe(0);
      $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
      await render();
      expect(createAgentChat).toHaveBeenCalledTimes(2);
      const retry = createAgentChat.mock.calls[1][0];
      expect(retry).toMatchObject({ ticket_id: 't-new', repo_id: 'r1', project_id: 'p1' });
      expect(retry.new_task).toBeUndefined();
    });

    it('a repo without a checkout on the machine blocks Start and says why', async () => {
      seedProject();
      const { $, render } = await setup({ kind: 'chat', worker: worker(FIXTURE_WORKER_ID, 'studio'), context: { projectId: 'p1', repoIds: ['r2'] } });
      await render();
      expect($('[data-testid="wc-where-hint"]').textContent).toContain('No checkout of syre-web on studio');
      expect($<HTMLButtonElement>('[data-testid="dispatch-submit"]').disabled).toBe(true);
    });

    it('no worktree: the session works in the checkout', async () => {
      seedProject();
      const { $, render } = await setup({ kind: 'chat', worker: null, context: { ticketId: 't1' } });
      await render();
      $<HTMLInputElement>('[data-testid="wc-no-worktree"]').click();
      await render();
      expect($<HTMLInputElement>('[data-testid="wc-branch"]').disabled).toBe(true);
      $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
      await render();
      expect(createAgentChat.mock.calls[0][0]).toMatchObject({ cwd: '/src/syre', use_worktree: false, ticket_id: 't1' });
      expect(createAgentChat.mock.calls[0][0].branch).toBeUndefined();
    });

    it('on a phone: what and Start wait for the last screen, Back goes to the step before it (SYR-F74TA)', async () => {
      vi.stubGlobal('matchMedia', (query: string) => ({ matches: query.includes('max-width: 767px'), media: query, onchange: null, addListener: vi.fn(), removeListener: vi.fn(), addEventListener: vi.fn(), removeEventListener: vi.fn(), dispatchEvent: vi.fn() }));
      seedProject();
      const { $, el, render } = await setup({ kind: 'chat', worker: null, context: { projectId: 'p1' } });
      await render();
      const visible = (sel: string) => {
        const n = $<HTMLElement>(sel);
        return !!n && !n.closest('[style*="display: none"], .hidden');
      };
      expect(el.querySelector('[data-testid="wc-screen-work"]')).toBeTruthy();
      expect($('[data-testid="dispatch-submit"]')).toBeNull();
      expect($('[data-testid="dispatch-kind-chat"]')).toBeNull();
      expect(visible('[data-testid="dispatch-composer"]')).toBe(false);

      // Pick the ticket: its one repo binding skips the repo screen.
      const work = $<HTMLInputElement>('[data-testid="wc-work"]');
      work.value = 'SYR-H2N68';
      work.dispatchEvent(new Event('input'));
      work.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
      await render();
      await render();
      expect(el.querySelector('[data-testid="wc-screen-final"]')).toBeTruthy();
      expect(visible('[data-testid="dispatch-composer"]')).toBe(true);
      expect(visible('[data-testid="dispatch-submit"]')).toBe(true);
      const ta = $<HTMLTextAreaElement>('textarea');
      ta.value = 'Build the phone layout';
      ta.dispatchEvent(new Event('input'));
      await render();

      // Back to the work item and forward again: the prompt is kept.
      $<HTMLButtonElement>('[data-testid="dispatch-back"]').click();
      await render();
      expect(el.querySelector('[data-testid="wc-screen-work"]')).toBeTruthy();
      expect($('[data-testid="dispatch-submit"]')).toBeNull();
      $<HTMLButtonElement>('[data-testid="wc-next"]').click();
      await render();
      expect($<HTMLTextAreaElement>('textarea').value).toBe('Build the phone layout');

      $<HTMLButtonElement>('[data-testid="dispatch-submit"]').click();
      await render();
      expect(createSession).not.toHaveBeenCalled();
      expect(createAgentChat.mock.calls[0][0]).toMatchObject({ project_id: 'p1', ticket_id: 't1', repo_id: 'r1', cwd: '/src/syre', title: 'Build the phone layout' });
      expect(sendTurn).toHaveBeenCalledWith(expect.objectContaining({ id: 'chat-1' }), 'Build the phone layout', []);
    });
  });
});
