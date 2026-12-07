import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChatStatus } from '../../core/models/agent-chat.models';
import { ChatSession } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { addPendingUser, emptyTranscript } from '../../core/state/chat-transcript';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { ConfirmDialogHostComponent } from '../../shared/confirm-dialog/confirm-dialog-host.component';
import { claudeAccount } from '../../../testing/agent-chat.fixtures';
import { ChatViewComponent } from './chat-view.component';

@Component({
  standalone: true,
  imports: [ChatViewComponent, ConfirmDialogHostComponent],
  template: `<app-chat-view /><sy-confirm-dialog-host />`,
})
class ChatWithConfirmHostComponent {}

const sampleChat: ChatSession = {
  id: 'c-1',
  sid: 'cabc12',
  title: 'Orchestrator chat',
  provider: '',
  backend: 'agent',
  worker_id: 'w-1',
  agent: 'claude',
  account_id: 'claude',
  model: 'claude-sonnet-4-6',
  effort: 'medium',
  approval_mode: 'default',
  cwd: '/src/syre',
  fleet_tools: true,
  status: 'idle',
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
};

describe('ChatViewComponent queued new chat / clear', () => {
  let agentChat: AgentChatStore;
  let orch: OrchestratorStore;
  let deleteChatSession: ReturnType<typeof vi.fn>;

  function setStatus(status: ChatStatus): void {
    agentChat.transcripts.set({ 'c-1': emptyTranscript('c-1', status) });
  }

  beforeEach(() => {
    deleteChatSession = vi.fn(async (id: string) => ({ ok: true, id }));
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            getWorkspaceFolders: vi.fn(async () => ({ effective: '' })),
            getChatWorkFolder: vi.fn(async () => ({ effective: '' })),
            getChatScope: vi.fn(async () => ({ chat_id: 'c-1', scope: { all: true } })),
            listChatSessions: vi.fn(async () => [sampleChat]),
            getChatMessages: vi.fn(async () => ({ messages: [] })),
            deleteChatSession,
          },
        },
        {
          provide: SyreSocketService,
          useValue: {
            watchChat: vi.fn(() => vi.fn()),
            send: vi.fn(() => true),
            onAgentLoginEvent: vi.fn(() => vi.fn()),
            cancelAgentLogin: vi.fn(() => true),
            sendChatMessage: vi.fn(() => true),
          },
        },
      ],
    });
    orch = TestBed.inject(OrchestratorStore);
    vi.spyOn(orch, 'init').mockResolvedValue();
    orch.sessions.set([sampleChat]);
    orch.activeSessionId.set('c-1');

    const accounts = TestBed.inject(AgentAccountsStore);
    accounts.apply([{ ...claudeAccount(), worker_id: 'w-1' }]);
    accounts.loaded.set(true);

    agentChat = TestBed.inject(AgentChatStore);
    vi.spyOn(agentChat, 'open').mockResolvedValue();
    vi.spyOn(agentChat, 'loadScope').mockResolvedValue();
    vi.spyOn(agentChat, 'close').mockReturnValue(true);
    vi.spyOn(agentChat, 'cancel').mockReturnValue(true);
    let createdSeq = 1;
    vi.spyOn(agentChat, 'create').mockImplementation(async (req) => {
      const id = `c-new-${++createdSeq}`;
      const next: ChatSession = {
        ...sampleChat,
        id,
        sid: `cn${createdSeq}`,
        title: req.title || 'New session',
        title_source: req.title_source || 'default',
        status: 'ready',
        fleet_tools: req.fleet_tools ?? true,
      };
      orch.sessions.update((list) => [next, ...list]);
      orch.activeSessionId.set(id);
      return next;
    });
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
  });

  it('starts a new chat immediately when no turn is running', async () => {
    setStatus('done');
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    const headerBtn = fixture.nativeElement.querySelector('[data-testid="new-chat"]') as HTMLButtonElement;
    expect(headerBtn.disabled).toBe(false);

    headerBtn.click();
    fixture.detectChanges();
    await fixture.whenStable();

    expect(agentChat.close).toHaveBeenCalledWith('c-1');
    expect(agentChat.create).toHaveBeenCalledWith(
      expect.objectContaining({ title: '', title_source: 'default', fleet_tools: true }),
    );
    expect(fixture.componentInstance.clearQueued()).toBe(false);
    expect(fixture.componentInstance.title()).toBe('New session');
    expect(fixture.componentInstance.titleUntitled()).toBe(true);
  });

  it('queues one + New chat click while a turn is running, disables both buttons, and fires when done', async () => {
    setStatus('working');
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    const headerBtn = fixture.nativeElement.querySelector('[data-testid="new-chat"]') as HTMLButtonElement;
    expect(headerBtn.disabled).toBe(false);

    // First click queues the clear and disables the buttons without clearing mid-turn.
    headerBtn.click();
    fixture.detectChanges();

    expect(fixture.componentInstance.clearQueued()).toBe(true);
    expect(headerBtn.disabled).toBe(true);
    expect(agentChat.close).not.toHaveBeenCalled();
    expect(agentChat.create).not.toHaveBeenCalled();

    // Open the switcher popover and verify the menu + New chat button is also disabled.
    fixture.componentInstance.switcherOpen.set(true);
    fixture.detectChanges();
    const menuBtn = document.querySelector('[data-testid="menu-new-chat"]') as HTMLButtonElement;
    expect(menuBtn).toBeTruthy();
    expect(menuBtn.disabled).toBe(true);
    expect(menuBtn.getAttribute('aria-disabled')).toBe('true');

    // A second programmatic call while already queued does not clear early.
    fixture.componentInstance.newChat();
    fixture.detectChanges();
    expect(agentChat.close).not.toHaveBeenCalled();

    // When the turn finishes normally, the queued clear fires.
    setStatus('done');
    fixture.detectChanges();
    await fixture.whenStable();

    expect(agentChat.close).toHaveBeenCalledWith('c-1');
    expect(agentChat.create).toHaveBeenCalledTimes(1);
    expect(fixture.componentInstance.clearQueued()).toBe(false);
    expect(headerBtn.disabled).toBe(false);
  });

  it('cancels the queued clear when the user stops the running turn', () => {
    setStatus('working');
    const startDraftSpy = vi.spyOn(orch, 'startDraft');
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    const headerBtn = fixture.nativeElement.querySelector('[data-testid="new-chat"]') as HTMLButtonElement;
    headerBtn.click();
    fixture.detectChanges();
    expect(fixture.componentInstance.clearQueued()).toBe(true);
    expect(headerBtn.disabled).toBe(true);

    // Stopping the turn cancels both the turn and the queued clear.
    const stopBtn = fixture.nativeElement.querySelector('[data-testid="header-stop"]') as HTMLButtonElement;
    stopBtn.click();
    fixture.detectChanges();

    expect(agentChat.cancel).toHaveBeenCalledWith('c-1');
    expect(fixture.componentInstance.clearQueued()).toBe(false);
    expect(headerBtn.disabled).toBe(false);

    // Even when status transitions to cancelled (or later done), the canceled clear does not fire.
    setStatus('cancelled');
    fixture.detectChanges();
    expect(agentChat.close).not.toHaveBeenCalled();
    expect(startDraftSpy).not.toHaveBeenCalled();
  });

  it('cancels the queued clear if the turn ends in cancelled status externally', () => {
    setStatus('awaiting_decision');
    const startDraftSpy = vi.spyOn(orch, 'startDraft');
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    fixture.componentInstance.newChat();
    fixture.detectChanges();
    expect(fixture.componentInstance.clearQueued()).toBe(true);

    setStatus('cancelled');
    fixture.detectChanges();

    expect(fixture.componentInstance.clearQueued()).toBe(false);
    expect(agentChat.close).not.toHaveBeenCalled();
    expect(startDraftSpy).not.toHaveBeenCalled();
  });

  it('queues /clear while a turn is running and fires when the turn completes', async () => {
    setStatus('working');
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    await fixture.componentInstance.onSlashCommand({ name: 'clear', args: '', raw: '/clear' });
    fixture.detectChanges();

    const headerBtn = fixture.nativeElement.querySelector('[data-testid="new-chat"]') as HTMLButtonElement;
    expect(fixture.componentInstance.clearQueued()).toBe(true);
    expect(headerBtn.disabled).toBe(true);
    expect(agentChat.close).not.toHaveBeenCalled();

    setStatus('done');
    fixture.detectChanges();
    await fixture.whenStable();

    expect(agentChat.close).toHaveBeenCalledWith('c-1');
    expect(agentChat.create).toHaveBeenCalledTimes(1);
  });

  it('hides the rename button and blocks renaming for Orchestrator chats', async () => {
    setStatus('idle');
    const renameSpy = vi.spyOn(orch, 'renameSession').mockResolvedValue();
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    expect(fixture.nativeElement.querySelector('button[aria-label="Rename chat"]')).toBeNull();
    expect(fixture.componentInstance.slashCommands().map((c) => c.name)).not.toContain('rename');

    fixture.componentInstance.startRename();
    fixture.detectChanges();
    expect(fixture.componentInstance.renaming()).toBe(false);
    expect(fixture.nativeElement.querySelector('#sy-chat-rename')).toBeNull();

    await fixture.componentInstance.onSlashCommand({ name: 'rename', args: 'Other', raw: '/rename Other' });
    expect(renameSpy).not.toHaveBeenCalled();
  });

  it('hides the rename button when allowRename is false even for non-orchestrator chats', async () => {
    const standalone: ChatSession = { ...sampleChat, id: 'c-2', sid: 'cstd12', fleet_tools: false, title: 'Agent chat' };
    orch.sessions.set([standalone]);
    orch.activeSessionId.set('c-2');
    agentChat.transcripts.set({ 'c-2': emptyTranscript('c-2', 'idle') });

    const renameSpy = vi.spyOn(orch, 'renameSession').mockResolvedValue();
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.componentRef.setInput('allowRename', false);
    fixture.detectChanges();

    expect(fixture.nativeElement.querySelector('button[aria-label="Rename chat"]')).toBeNull();
    expect(fixture.componentInstance.slashCommands().map((c) => c.name)).not.toContain('rename');

    fixture.componentInstance.startRename();
    expect(fixture.componentInstance.renaming()).toBe(false);
    await fixture.componentInstance.onSlashCommand({ name: 'rename', args: 'Renamed', raw: '/rename Renamed' });
    expect(renameSpy).not.toHaveBeenCalled();
  });

  it('shows the rename button for non-orchestrator chats when allowRename is true', () => {
    const standalone: ChatSession = { ...sampleChat, id: 'c-2', sid: 'cstd12', fleet_tools: false, title: 'Agent chat' };
    orch.sessions.set([standalone]);
    orch.activeSessionId.set('c-2');
    agentChat.transcripts.set({ 'c-2': emptyTranscript('c-2', 'idle') });

    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    expect(fixture.nativeElement.querySelector('button[aria-label="Rename chat"]')).toBeTruthy();
    expect(fixture.componentInstance.slashCommands().map((c) => c.name)).toContain('rename');
  });

  it('snaps to the bottom with the user prompt and working spinner visible when submitting while scrolled up (agent chat)', async () => {
    setStatus('done');
    vi.spyOn(agentChat, 'send').mockImplementation((chat, text, files) => {
      agentChat.transcripts.update((m) => ({
        ...m,
        [chat.id]: addPendingUser(m[chat.id] ?? emptyTranscript(chat.id), 't-submit', text, files),
      }));
      return true;
    });

    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();
    await fixture.whenStable();

    const root = fixture.nativeElement as HTMLElement;
    const scroller = root.querySelector('[role="log"]') as HTMLElement;
    let height = 2000;
    Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
    Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });

    // User scrolls up (unstuck).
    scroller.scrollTop = 1700;
    scroller.dispatchEvent(new Event('scroll'));
    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
    scroller.scrollTop = 100;
    scroller.dispatchEvent(new Event('scroll'));
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

    // Submit a new prompt.
    height = 2320;
    await fixture.componentInstance.submit({ text: 'Run all checks', attachments: [] });
    fixture.detectChanges();
    await fixture.whenStable();

    expect(scroller.scrollTop).toBe(2320);
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeNull();
    expect(root.querySelector('[data-testid="user-bubble"]')?.textContent).toContain('Run all checks');
    const indicator = root.querySelector('[data-testid="working-indicator"]') as HTMLElement;
    expect(indicator).toBeTruthy();
    expect(indicator.querySelector('.sy-working-wrench')).toBeTruthy();
  });

  it('snaps to the bottom with the user prompt and working spinner visible when submitting while scrolled up (API-key orchestrator chat)', async () => {
    const apiChat: ChatSession = {
      ...sampleChat,
      id: 'api-1',
      backend: 'api',
      agent: undefined,
      fleet_tools: false,
    };
    orch.sessions.set([apiChat]);
    orch.activeSessionId.set('api-1');
    const socket = TestBed.inject(SyreSocketService);
    vi.spyOn(socket, 'sendChatMessage').mockImplementation((sessionId, content) => {
      orch.beginSend(sessionId, content);
      return true;
    });

    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();
    await fixture.whenStable();

    const root = fixture.nativeElement as HTMLElement;
    const scroller = root.querySelector('[role="log"]') as HTMLElement;
    let height = 1800;
    Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
    Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });

    scroller.scrollTop = 1500;
    scroller.dispatchEvent(new Event('scroll'));
    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
    scroller.scrollTop = 80;
    scroller.dispatchEvent(new Event('scroll'));
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

    height = 2100;
    await fixture.componentInstance.submit({ text: 'API prompt', attachments: [] });
    fixture.detectChanges();
    await fixture.whenStable();

    expect(scroller.scrollTop).toBe(2100);
    expect(root.querySelector('[data-testid="jump-latest"]')).toBeNull();
    expect(root.querySelector('[data-testid="user-bubble"]')?.textContent).toContain('API prompt');
    expect(root.querySelector('[data-testid="working-indicator"] .sy-working-wrench')).toBeTruthy();
  });

  it('renders the blank chat screen with a tilted grayscale watermark and no Fleet tools toggle', () => {
    const orch = TestBed.inject(OrchestratorStore);
    orch.sessions.set([]);
    orch.activeSessionId.set('');

    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(root.textContent).not.toContain('Fleet tools');
    expect(fixture.componentInstance.isOrchestratorChat()).toBe(true);

    const watermark = root.querySelector('[data-testid="chat-empty-watermark"]') as HTMLImageElement | null;
    expect(watermark).toBeTruthy();
    expect(watermark?.getAttribute('src')).toBe('logo.svg');
    expect(watermark?.className).toContain('w-[1080px]');
    expect(watermark?.className).toContain('h-[1080px]');
    expect(watermark?.className).toContain('top-0');
    expect(watermark?.className).toContain('left-0');
    expect(watermark?.className).toContain('ml-[-16%]');
    expect(watermark?.className).toContain('-rotate-[22deg]');
    expect(watermark?.className).toContain('grayscale');
  });

  it('focuses the prompt textarea after clicking New chat or running /clear', async () => {
    setStatus('idle');
    const fixture = TestBed.createComponent(ChatViewComponent);
    document.body.appendChild(fixture.nativeElement);
    try {
      fixture.detectChanges();
      await fixture.whenStable();

      // Clicking the header New chat button moves focus straight to the prompt textarea.
      const headerBtn = fixture.nativeElement.querySelector('[data-testid="new-chat"]') as HTMLButtonElement;
      headerBtn.focus();
      expect(document.activeElement).toBe(headerBtn);
      headerBtn.click();
      fixture.detectChanges();
      await fixture.whenStable();

      const ta = fixture.nativeElement.querySelector('[data-testid="composer-input"]') as HTMLTextAreaElement;
      expect(ta).toBeTruthy();
      expect(document.activeElement).toBe(ta);

      // Running /clear from an active chat keeps focus in the prompt textarea.
      orch.sessions.set([sampleChat]);
      orch.activeSessionId.set(sampleChat.id);
      fixture.detectChanges();
      await fixture.whenStable();
      headerBtn.focus();
      expect(document.activeElement).toBe(headerBtn);

      await fixture.componentInstance.onSlashCommand({ name: 'clear', args: '', raw: '/clear' });
      fixture.detectChanges();
      await fixture.whenStable();

      const taAfterClear = fixture.nativeElement.querySelector('[data-testid="composer-input"]') as HTMLTextAreaElement;
      expect(document.activeElement).toBe(taAfterClear);
    } finally {
      fixture.destroy();
    }
  });

  it('focusPromptIfPinned focuses when pinned to bottom and skips when scrolled up', async () => {
    setStatus('idle');
    const fixture = TestBed.createComponent(ChatViewComponent);
    document.body.appendChild(fixture.nativeElement);
    try {
      fixture.detectChanges();
      await fixture.whenStable();

      const headerBtn = fixture.nativeElement.querySelector('[data-testid="new-chat"]') as HTMLButtonElement;
      const ta = fixture.nativeElement.querySelector('[data-testid="composer-input"]') as HTMLTextAreaElement;

      // Pinned to bottom: focuses the prompt textarea.
      headerBtn.focus();
      expect(fixture.componentInstance.focusPromptIfPinned()).toBe(true);
      expect(document.activeElement).toBe(ta);

      // Scrolled up (paused): leaves focus alone.
      fixture.componentInstance.transcriptView()!.stuck.set(false);
      headerBtn.focus();
      expect(fixture.componentInstance.focusPromptIfPinned()).toBe(false);
      expect(document.activeElement).toBe(headerBtn);
    } finally {
      fixture.destroy();
    }
  });

  it('confirms deletion in-app, deletes the chat, resets to a new chat draft, and focuses the prompt textarea', async () => {
    const otherChat: ChatSession = { ...sampleChat, id: 'c-2', sid: 'cxyz99', title: 'Other chat' };
    orch.sessions.set([sampleChat, otherChat]);
    orch.activeSessionId.set('c-1');
    setStatus('failed');

    const fixture = TestBed.createComponent(ChatWithConfirmHostComponent);
    document.body.appendChild(fixture.nativeElement);
    try {
      fixture.detectChanges();
      await fixture.whenStable();

      const deleteBtn = fixture.nativeElement.querySelector('[data-testid="delete-chat"]') as HTMLButtonElement;
      expect(deleteBtn).toBeTruthy();

      // Cancelling leaves the chat untouched.
      deleteBtn.click();
      fixture.detectChanges();
      await fixture.whenStable();
      const cancelBtn = fixture.nativeElement.querySelector('[data-testid="confirm-dialog-cancel"]') as HTMLButtonElement;
      expect(cancelBtn).toBeTruthy();
      cancelBtn.click();
      fixture.detectChanges();
      await fixture.whenStable();
      expect(deleteChatSession).not.toHaveBeenCalled();
      expect(orch.activeSessionId()).toBe('c-1');

      // Confirming deletes the chat, resets to a blank new chat (not otherChat), and focuses the prompt.
      deleteBtn.click();
      fixture.detectChanges();
      await fixture.whenStable();
      const acceptBtn = fixture.nativeElement.querySelector('[data-testid="confirm-dialog-accept"]') as HTMLButtonElement;
      expect(acceptBtn).toBeTruthy();
      acceptBtn.click();

      await vi.waitFor(() => {
        fixture.detectChanges();
        expect(deleteChatSession).toHaveBeenCalledWith('c-1');
        expect(orch.sessions().map((s) => s.id)).toEqual(['c-2']);
        expect(orch.activeSessionId()).toBe('');
        expect(agentChat.transcripts()['c-1']).toBeUndefined();
      });
      await fixture.whenStable();
      fixture.detectChanges();

      const ta = fixture.nativeElement.querySelector('[data-testid="composer-input"]') as HTMLTextAreaElement;
      expect(ta).toBeTruthy();
      expect(document.activeElement).toBe(ta);
    } finally {
      fixture.destroy();
    }
  });

  it('surfaces an error banner if deleting a chat fails', async () => {
    setStatus('idle');
    deleteChatSession.mockRejectedValueOnce(new Error('server error'));

    const fixture = TestBed.createComponent(ChatWithConfirmHostComponent);
    document.body.appendChild(fixture.nativeElement);
    try {
      fixture.detectChanges();
      await fixture.whenStable();

      const deleteBtn = fixture.nativeElement.querySelector('[data-testid="delete-chat"]') as HTMLButtonElement;
      deleteBtn.click();
      fixture.detectChanges();
      await fixture.whenStable();

      const acceptBtn = fixture.nativeElement.querySelector('[data-testid="confirm-dialog-accept"]') as HTMLButtonElement;
      acceptBtn.click();

      await vi.waitFor(() => {
        fixture.detectChanges();
        expect(orch.error()).toContain('Could not delete chat: server error');
      });
      expect(orch.activeSessionId()).toBe('c-1');
    } finally {
      fixture.destroy();
    }
  });
});
