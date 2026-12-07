import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChatSession } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { addPendingUser, emptyTranscript } from '../../core/state/chat-transcript';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { ViewUiStore } from '../../views/view-ui.store';
import { claudeAccount } from '../../../testing/agent-chat.fixtures';
import { SessionChatComponent } from './session-chat.component';

const sampleChat: ChatSession = {
  id: 'c-1',
  sid: 'cabc12',
  title: 'Adopted chat',
  provider: '',
  backend: 'agent',
  worker_id: 'w-1',
  agent: 'claude',
  account_id: 'claude',
  model: 'claude-sonnet-4-6',
  effort: 'medium',
  approval_mode: 'default',
  cwd: '/src/syre',
  status: 'idle',
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
};

describe('SessionChatComponent', () => {
  let agentChat: AgentChatStore;

  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            getChatEvents: vi.fn(async () => ({ events: [], total: 0 })),
            uploadAttachment: vi.fn(),
          },
        },
        {
          provide: SyreSocketService,
          useValue: {
            watchChat: vi.fn(() => vi.fn()),
            send: vi.fn(() => true),
            onAgentLoginEvent: vi.fn(() => vi.fn()),
            cancelAgentLogin: vi.fn(() => true),
          },
        },
      ],
    });
    const orch = TestBed.inject(OrchestratorStore);
    orch.sessions.set([sampleChat]);
    const accounts = TestBed.inject(AgentAccountsStore);
    accounts.apply([{ ...claudeAccount(), worker_id: 'w-1' }]);
    agentChat = TestBed.inject(AgentChatStore);
    vi.spyOn(agentChat, 'open').mockResolvedValue();
    vi.spyOn(agentChat, 'send').mockReturnValue(true);
    vi.spyOn(agentChat, 'control').mockReturnValue(true);
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
  });

  it('renders the full chat composer in Command tabs (!compact) and forwards controls and messages', () => {
    const fixture = TestBed.createComponent(SessionChatComponent);
    fixture.componentRef.setInput('chatId', 'c-1');
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(root.querySelector('sy-chat-composer')).toBeTruthy();
    expect(root.querySelector('sy-chat-composer')?.closest('.sy-chat-band')).toBeTruthy();
    expect(root.querySelector('sy-background-jobs')?.closest('.sy-chat-band')).toBeTruthy();
    expect(root.querySelector('[data-testid="composer-input"]')).toBeTruthy();
    expect(root.querySelector('[data-testid="session-reply"]')).toBeNull();
    expect(root.querySelector('sy-model-picker')).toBeTruthy();
    expect(root.querySelector('sy-approval-picker')).toBeTruthy();
    expect(root.querySelector('sy-account-picker')).toBeTruthy();

    fixture.componentInstance.onControlChange({ model: 'claude-opus-4-6', effort: 'high' });
    expect(agentChat.control).toHaveBeenCalledWith('c-1', { model: 'claude-opus-4-6', effort: 'high', approval_mode: undefined });

    fixture.componentInstance.submitComposer({
      text: 'Hello',
      attachments: [{ filename: 'a.txt', remotePath: '/tmp/a.txt', size: 12, workerId: 'w-1' }],
    });
    expect(agentChat.send).toHaveBeenCalledWith(sampleChat, 'Hello', ['/tmp/a.txt']);
  });

  it('keeps the compact 1-line reply box for Wall tiles (compact=true)', () => {
    const fixture = TestBed.createComponent(SessionChatComponent);
    fixture.componentRef.setInput('chatId', 'c-1');
    fixture.componentRef.setInput('compact', true);
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(root.querySelector('sy-chat-composer')).toBeNull();
    expect(root.querySelector('[data-testid="session-reply"]')).toBeTruthy();
  });

  it('closes the active engine on /clear, creates a fresh New session, and shows the dormant banner when no engine is running', async () => {
    const closeSpy = vi.spyOn(agentChat, 'close').mockReturnValue(true);
    const openSpy = vi.spyOn(TestBed.inject(ViewUiStore), 'openInWork').mockImplementation(() => {});
    const createSpy = vi.spyOn(agentChat, 'create').mockResolvedValue({
      ...sampleChat,
      id: 'c-2',
      sid: 'c2',
      title: 'New session',
      title_source: 'default',
      status: 'ready',
    });
    const orch = TestBed.inject(OrchestratorStore);
    orch.sessions.set([{ ...sampleChat, agent_session_id: 'agy-sess-1' }]);

    const fixture = TestBed.createComponent(SessionChatComponent);
    fixture.componentRef.setInput('chatId', 'c-1');
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(root.querySelector('[data-testid="dormant-banner"]')?.textContent).toContain('Session dormant');

    await fixture.componentInstance.onSlashCommand({ name: 'clear', args: '', raw: '/clear' });
    expect(closeSpy).toHaveBeenCalledWith('c-1');
    expect(createSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        title: '',
        title_source: 'default',
        worker_id: 'w-1',
        agent: 'claude',
        account_id: 'claude',
        fleet_tools: false,
      }),
      { select: false },
    );
    expect(openSpy).toHaveBeenCalledWith('c2');
  });

  it('queues /clear while a turn is running and fires when done, or cancels when stopped', async () => {
    const closeSpy = vi.spyOn(agentChat, 'close').mockReturnValue(true);
    vi.spyOn(TestBed.inject(ViewUiStore), 'openInWork').mockImplementation(() => {});
    vi.spyOn(agentChat, 'create').mockResolvedValue({
      ...sampleChat,
      id: 'c-2',
      sid: 'c2',
      title: 'New session',
      title_source: 'default',
      status: 'ready',
    });
    const cancelSpy = vi.spyOn(agentChat, 'cancel').mockReturnValue(true);
    agentChat.transcripts.set({ 'c-1': emptyTranscript('c-1', 'working') });

    const fixture = TestBed.createComponent(SessionChatComponent);
    fixture.componentRef.setInput('chatId', 'c-1');
    fixture.detectChanges();

    await fixture.componentInstance.onSlashCommand({ name: 'clear', args: '', raw: '/clear' });
    fixture.detectChanges();
    expect(fixture.componentInstance.clearQueued()).toBe(true);
    expect(closeSpy).not.toHaveBeenCalled();

    // Stopping cancels both the turn and the queued clear.
    fixture.componentInstance.stopTurn();
    fixture.detectChanges();
    expect(cancelSpy).toHaveBeenCalledWith('c-1');
    expect(fixture.componentInstance.clearQueued()).toBe(false);

    agentChat.transcripts.set({ 'c-1': emptyTranscript('c-1', 'cancelled') });
    fixture.detectChanges();
    expect(closeSpy).not.toHaveBeenCalled();

    // Queue again on a new running turn and let it finish normally.
    agentChat.transcripts.set({ 'c-1': emptyTranscript('c-1', 'working') });
    fixture.detectChanges();
    await fixture.componentInstance.onSlashCommand({ name: 'clear', args: '', raw: '/clear' });
    fixture.detectChanges();
    expect(fixture.componentInstance.clearQueued()).toBe(true);

    agentChat.transcripts.set({ 'c-1': emptyTranscript('c-1', 'done') });
    fixture.detectChanges();
    expect(closeSpy).toHaveBeenCalledWith('c-1');
    expect(fixture.componentInstance.clearQueued()).toBe(false);
  });

  it('hides the composer in read-only mode, emits takeControl, and slides up the composer on reveal (SYR-2MF6P)', () => {
    const fixture = TestBed.createComponent(SessionChatComponent);
    fixture.componentRef.setInput('chatId', 'c-1');
    fixture.componentRef.setInput('readOnly', true);
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(root.querySelector('sy-chat-transcript')).toBeTruthy();
    expect(root.querySelector('sy-chat-composer')).toBeNull();
    expect(root.querySelector('[data-testid="session-readonly-bar"]')).toBeTruthy();

    let took = 0;
    fixture.componentInstance.takeControl.subscribe(() => took++);
    (root.querySelector('[data-testid="readonly-take-control"]') as HTMLButtonElement).click();
    expect(took).toBe(1);

    // Flipping readOnly -> false slides up the composer.
    fixture.componentRef.setInput('readOnly', false);
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="session-readonly-bar"]')).toBeNull();
    expect(root.querySelector('sy-chat-composer')).toBeTruthy();
    expect(root.querySelector('.sy-composer-slide-up')).toBeTruthy();

    // Handing back collapses the composer again.
    fixture.componentRef.setInput('readOnly', true);
    fixture.detectChanges();
    expect(root.querySelector('sy-chat-composer')).toBeNull();
    expect(root.querySelector('[data-testid="session-readonly-bar"]')).toBeTruthy();
  });

  it('snaps to the bottom with prompt and working spinner visible when submitting from full composer or compact reply while scrolled up', async () => {
    vi.spyOn(agentChat, 'send').mockImplementation((chat, text, files) => {
      agentChat.transcripts.update((m) => ({
        ...m,
        [chat.id]: addPendingUser(m[chat.id] ?? emptyTranscript(chat.id), `t-${text.length}`, text, files),
      }));
      return true;
    });

    const fixture = TestBed.createComponent(SessionChatComponent);
    fixture.componentRef.setInput('chatId', 'c-1');
    fixture.detectChanges();
    await fixture.whenStable();

    const root = fixture.nativeElement as HTMLElement;
    const scroller = root.querySelector('[role="log"]') as HTMLElement;
    let height = 2000;
    Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
    Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });

    // Scroll up, then submit via full composer.
    scroller.scrollTop = 1700;
    scroller.dispatchEvent(new Event('scroll'));
    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
    scroller.scrollTop = 100;
    scroller.dispatchEvent(new Event('scroll'));
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

    height = 2280;
    fixture.componentInstance.submitComposer({ text: 'Full composer prompt', attachments: [] });
    fixture.detectChanges();
    await fixture.whenStable();

    expect(scroller.scrollTop).toBe(2280);
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeNull();
    expect(root.querySelector('[data-testid="user-bubble"]')?.textContent).toContain('Full composer prompt');
    expect(root.querySelector('[data-testid="working-indicator"] .sy-working-wrench')).toBeTruthy();

    // Switch to compact mode, scroll up again, and submit via compact reply box.
    fixture.componentRef.setInput('compact', true);
    fixture.detectChanges();
    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
    scroller.scrollTop = 150;
    scroller.dispatchEvent(new Event('scroll'));
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

    height = 2500;
    fixture.componentInstance.draft.set('Compact wall prompt');
    fixture.componentInstance.send();
    fixture.detectChanges();
    await fixture.whenStable();

    expect(scroller.scrollTop).toBe(2500);
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeNull();
    const bubbles = root.querySelectorAll('[data-testid="user-bubble"]');
    expect(bubbles[bubbles.length - 1].textContent).toContain('Compact wall prompt');
    expect(root.querySelector('[data-testid="working-indicator"] .sy-working-wrench')).toBeTruthy();
  });
});
