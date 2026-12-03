import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChatStatus } from '../../core/models/agent-chat.models';
import { ChatSession } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { emptyTranscript } from '../../core/state/chat-transcript';
import { ExecutorStore } from '../../core/state/executor.store';
import { claudeAccount } from '../../../testing/agent-chat.fixtures';
import { ChatViewComponent } from './chat-view.component';

const sampleChat: ChatSession = {
  id: 'c-1',
  sid: 'c-abc12',
  title: 'Executor chat',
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
  let orch: ExecutorStore;

  function setStatus(status: ChatStatus): void {
    agentChat.transcripts.set({ 'c-1': emptyTranscript('c-1', status) });
  }

  beforeEach(() => {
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
          },
        },
        {
          provide: SyreSocketService,
          useValue: {
            watchChat: vi.fn(() => vi.fn()),
            send: vi.fn(() => true),
            sendChatMessage: vi.fn(() => true),
          },
        },
      ],
    });
    orch = TestBed.inject(ExecutorStore);
    vi.spyOn(orch, 'init').mockResolvedValue();
    orch.sessions.set([sampleChat]);
    orch.activeSessionId.set('c-1');

    const accounts = TestBed.inject(AgentAccountsStore);
    accounts.byWorker.set({ 'w-1': [claudeAccount()] });
    accounts.loaded.set(true);

    agentChat = TestBed.inject(AgentChatStore);
    vi.spyOn(agentChat, 'open').mockResolvedValue();
    vi.spyOn(agentChat, 'loadScope').mockResolvedValue();
    vi.spyOn(agentChat, 'close').mockReturnValue(true);
    vi.spyOn(agentChat, 'cancel').mockReturnValue(true);
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
  });

  it('starts a new chat immediately when no turn is running', () => {
    setStatus('done');
    const startDraftSpy = vi.spyOn(orch, 'startDraft');
    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    const headerBtn = fixture.nativeElement.querySelector('[data-testid="new-chat"]') as HTMLButtonElement;
    expect(headerBtn.disabled).toBe(false);

    headerBtn.click();
    fixture.detectChanges();

    expect(agentChat.close).toHaveBeenCalledWith('c-1');
    expect(startDraftSpy).toHaveBeenCalledTimes(1);
    expect(fixture.componentInstance.clearQueued()).toBe(false);
  });

  it('queues one + New chat click while a turn is running, disables both buttons, and fires when done', () => {
    setStatus('working');
    const startDraftSpy = vi.spyOn(orch, 'startDraft');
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
    expect(startDraftSpy).not.toHaveBeenCalled();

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

    expect(agentChat.close).toHaveBeenCalledWith('c-1');
    expect(startDraftSpy).toHaveBeenCalledTimes(1);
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
    setStatus('needs_you');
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
    const startDraftSpy = vi.spyOn(orch, 'startDraft');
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

    expect(agentChat.close).toHaveBeenCalledWith('c-1');
    expect(startDraftSpy).toHaveBeenCalledTimes(1);
  });

  it('hides the rename button and blocks renaming for Executor chats', async () => {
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

  it('hides the rename button when allowRename is false even for non-executor chats', async () => {
    const standalone: ChatSession = { ...sampleChat, id: 'c-2', sid: 'c-std12', fleet_tools: false, title: 'Agent chat' };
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

  it('shows the rename button for non-executor chats when allowRename is true', () => {
    const standalone: ChatSession = { ...sampleChat, id: 'c-2', sid: 'c-std12', fleet_tools: false, title: 'Agent chat' };
    orch.sessions.set([standalone]);
    orch.activeSessionId.set('c-2');
    agentChat.transcripts.set({ 'c-2': emptyTranscript('c-2', 'idle') });

    const fixture = TestBed.createComponent(ChatViewComponent);
    fixture.detectChanges();

    expect(fixture.nativeElement.querySelector('button[aria-label="Rename chat"]')).toBeTruthy();
    expect(fixture.componentInstance.slashCommands().map((c) => c.name)).toContain('rename');
  });
});
