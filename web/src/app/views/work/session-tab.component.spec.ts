import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChatSession } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { ControlStore } from '../../core/state/control.store';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { TakenControlStore } from '../../core/state/taken-control.store';
import { WorkItem } from '../../core/state/work-logic';
import { claudeAccount } from '../../../testing/agent-chat.fixtures';
import { SessionTabComponent } from './session-tab.component';

const managedChat: ChatSession = {
  id: 'c-managed',
  sid: 'cmng01',
  title: 'Fix flaky test',
  provider: '',
  backend: 'agent',
  worker_id: 'w-1',
  agent: 'claude',
  account_id: 'claude',
  model: 'claude-sonnet-4-6',
  cwd: '/src/syre',
  origin: 'orchestrator',
  parent_chat_id: 'c-exec',
  fleet_tools: false,
  status: 'working',
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
};

const managedItem: WorkItem = {
  id: managedChat.id,
  sid: managedChat.sid,
  kind: 'chat',
  sessionKind: 'chat',
  title: managedChat.title,
  agent: 'claude',
  workerId: 'w-1',
  machine: 'box1',
  projectKey: 'p:def',
  projectName: 'Ad-hoc',
  status: 'working',
  column: 'running',
  control: 'ORCH',
  live: true,
  occupiesSlot: true,
  stale: false,
  observed: false,
  origin: 'orchestrator',
  goal: 'Fix flaky test',
  now: 'Working',
  questions: 0,
  hasChanges: false,
  createdAt: managedChat.created_at,
  updatedAt: managedChat.updated_at,
  chat: managedChat,
};

describe('SessionTabComponent managed chats (SYR-NGE1A)', () => {
  let setChatControl: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    setChatControl = vi.fn(async () => ({ ok: true }));
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            getChatEvents: vi.fn(async () => ({ events: [], total: 0 })),
            setChatControl,
            listHolds: vi.fn(async () => []),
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
    TestBed.inject(OrchestratorStore).sessions.set([managedChat]);
    TestBed.inject(AgentAccountsStore).apply([{ ...claudeAccount(), worker_id: 'w-1' }]);
    const agentChat = TestBed.inject(AgentChatStore);
    vi.spyOn(agentChat, 'open').mockResolvedValue();
    vi.spyOn(TestBed.inject(ControlStore), 'loadHolds').mockResolvedValue();
  });

  afterEach(() => {
    TestBed.inject(TakenControlStore).setInteractiveMode('c-managed', false);
    TestBed.resetTestingModule();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
  });

  it('opens an Orchestrator-managed chat read-only and slides up the composer on Take control', async () => {
    const fixture = TestBed.createComponent(SessionTabComponent);
    fixture.componentRef.setInput('item', managedItem);
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(root.querySelector('app-xterm-pane')).toBeNull();
    expect(root.querySelector('sy-session-chat')).toBeTruthy();
    expect(root.querySelector('sy-chat-composer')).toBeNull();
    expect(root.querySelector('[data-testid="session-readonly-bar"]')).toBeTruthy();
    const takeBtn = root.querySelector('[data-testid="take-control"]') as HTMLButtonElement;
    expect(takeBtn).toBeTruthy();
    expect(takeBtn.textContent).toContain('Take control');

    // Clicking Take control calls POST /api/chats/{id}/control and reveals the composer.
    takeBtn.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(setChatControl).toHaveBeenCalledWith('c-managed', true);
    expect(root.querySelector('sy-chat-composer')).toBeTruthy();
    expect(root.querySelector('.sy-composer-slide-up')).toBeTruthy();
    expect(takeBtn.textContent).toContain('Hand back');

    // Clicking Hand back calls POST /api/chats/{id}/control {enabled: false} and hides composer.
    takeBtn.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(setChatControl).toHaveBeenCalledWith('c-managed', false);
    expect(root.querySelector('sy-chat-composer')).toBeNull();
    expect(root.querySelector('[data-testid="session-readonly-bar"]')).toBeTruthy();
  });

  it('shows a wordless spinner and a single Sentence-case status chip without duplicating done/DONE', () => {
    const idleItem: WorkItem = {
      ...managedItem,
      status: 'idle',
      control: 'IDLE',
      live: false,
      occupiesSlot: false,
      now: 'Waiting for your next message',
    };
    const fixture = TestBed.createComponent(SessionTabComponent);
    fixture.componentRef.setInput('item', idleItem);
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(root.querySelector('[data-testid="activity-word"]')).toBeNull();
    const chip = root.querySelector('sy-control-label [data-control="IDLE"]') as HTMLElement;
    expect(chip).toBeTruthy();
    expect(chip.textContent?.trim()).toContain('Idle');
    expect(chip.textContent?.trim()).not.toContain('DONE');

    const doneItem: WorkItem = { ...idleItem, status: 'done', control: 'DONE' };
    fixture.componentRef.setInput('item', doneItem);
    fixture.detectChanges();
    const doneChip = root.querySelector('sy-control-label [data-control="DONE"]') as HTMLElement;
    expect(doneChip).toBeTruthy();
    expect(doneChip.textContent?.trim()).toContain('Done');
    expect(doneChip.textContent?.trim()).not.toContain('DONE');
  });
});
