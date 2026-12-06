import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ChatSession, Task } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { ConfirmDialogService } from '../../shared/confirm-dialog/confirm-dialog.service';
import { END_SESSION_GRACE_S, EndSessionButtonComponent, openIssueSession, sessionTurnRunning } from './end-session-button.component';

function chat(over: Partial<ChatSession> = {}): ChatSession {
  return {
    id: 'c1',
    sid: 'cabc12',
    title: 'Tidy the logs',
    provider: '',
    model: '',
    created_at: '',
    updated_at: '',
    backend: 'agent',
    issue_id: 'i1',
    task_id: 't1',
    status: 'done',
    ...over,
  };
}

function task(over: Partial<Task> = {}): Task {
  return { id: 't1', issue_id: 'i1', parent_chat_id: 'c1', mode: 'chat', origin: 'direct', status: 'idle', ...over } as Task;
}

describe('openIssueSession', () => {
  it('is the open direct session a chat holds on its issue', () => {
    expect(openIssueSession(chat(), task())?.id).toBe('t1');
    expect(openIssueSession(chat({ status: 'working' }), task({ status: 'running' }))?.id).toBe('t1');
  });

  it('is none once the session ended (until the next message starts one)', () => {
    for (const status of ['completed', 'canceled', 'failed'] as const) {
      expect(openIssueSession(chat(), task({ status }))).toBeNull();
    }
  });

  it('is none for plain chats, autopilot issue chats and Orchestrator chats', () => {
    expect(openIssueSession(chat({ issue_id: undefined, task_id: undefined }), null)).toBeNull();
    // Autopilot's issue chat: its task is the lease's run, not a direct chat session.
    expect(openIssueSession(chat({ origin: 'autopilot' }), task({ mode: 'interactive', origin: 'autopilot' }))).toBeNull();
    // An Orchestrator-dispatched chat's task.
    expect(openIssueSession(chat({ origin: 'orchestrator' }), task({ origin: 'orchestrator' }))).toBeNull();
    // The API orchestrator chat.
    expect(openIssueSession(chat({ backend: 'api' }), task())).toBeNull();
  });

  it("is none when the task is not this chat's own session or the task is unknown", () => {
    expect(openIssueSession(chat(), null)).toBeNull();
    expect(openIssueSession(chat(), task({ parent_chat_id: 'other' }))).toBeNull();
    expect(openIssueSession(chat(), task({ id: 't2' }))).toBeNull();
    expect(openIssueSession(chat(), task({ issue_id: 'i2' }))).toBeNull();
  });

  it('knows when a turn is running', () => {
    expect(sessionTurnRunning(chat(), task())).toBe(false);
    expect(sessionTurnRunning(chat(), task({ status: 'running' }))).toBe(true);
    expect(sessionTurnRunning(chat({ status: 'working' }), task())).toBe(true);
  });
});

describe('EndSessionButtonComponent', () => {
  afterEach(() => TestBed.resetTestingModule());

  function setup(c: ChatSession, t: Task | null, opts: { confirm?: boolean; fail?: string } = {}) {
    const sessions = signal<ChatSession[]>([c]);
    const tasks = signal<Record<string, Task>>(t ? { [t.id]: t } : {});
    const api = {
      endChatSession: vi.fn(async () => {
        if (opts.fail) throw new Error(opts.fail);
        return { ok: true, chat_id: c.id, status: c.status ?? '' };
      }),
    };
    const confirm = vi.fn(async () => opts.confirm ?? true);
    TestBed.configureTestingModule({
      imports: [EndSessionButtonComponent],
      providers: [
        { provide: ApiClientService, useValue: api },
        { provide: OrchestratorStore, useValue: { sessions } },
        { provide: FleetStore, useValue: { tasksById: tasks } },
        { provide: ConfirmDialogService, useValue: { confirm } },
      ],
    });
    const f = TestBed.createComponent(EndSessionButtonComponent);
    f.componentRef.setInput('chatId', c.id);
    f.detectChanges();
    const button = () => f.nativeElement.querySelector('[data-testid="end-session"]') as HTMLButtonElement | null;
    return { f, api, confirm, tasks, button };
  }

  it('ends the session at once between turns', async () => {
    const { f, api, confirm, button } = setup(chat(), task());
    expect(button()?.textContent).toContain('End session');
    expect(await f.componentInstance.end()).toBe(true);
    expect(confirm).not.toHaveBeenCalled();
    expect(api.endChatSession).toHaveBeenCalledWith('c1', END_SESSION_GRACE_S);
  });

  it('asks before stopping a turn in progress, and does nothing when declined', async () => {
    const declined = setup(chat({ status: 'working' }), task({ status: 'running' }), { confirm: false });
    expect(await declined.f.componentInstance.end()).toBe(false);
    expect(declined.confirm).toHaveBeenCalledWith(expect.objectContaining({ message: 'Stop the current turn and end the session?' }));
    expect(declined.api.endChatSession).not.toHaveBeenCalled();
    TestBed.resetTestingModule();

    const accepted = setup(chat({ status: 'working' }), task({ status: 'running' }));
    expect(await accepted.f.componentInstance.end()).toBe(true);
    expect(accepted.api.endChatSession).toHaveBeenCalledWith('c1', END_SESSION_GRACE_S);
  });

  it("shows the hub's message when it refuses", async () => {
    const { f, button } = setup(chat(), task(), { fail: 'chat not found' });
    expect(await f.componentInstance.end()).toBe(false);
    f.detectChanges();
    expect(f.nativeElement.querySelector('[data-testid="end-session-error"]')?.textContent).toContain('chat not found');
    expect(button()).toBeTruthy();
  });

  it('hides once the session ended and comes back with the next session', () => {
    const { f, tasks, button } = setup(chat(), task());
    expect(button()).toBeTruthy();
    tasks.set({ t1: task({ status: 'completed' }) });
    f.detectChanges();
    expect(button()).toBeNull();
    tasks.set({ t1: task({ status: 'completed' }), t1b: task({ id: 't1b', status: 'running' }) });
    TestBed.inject(OrchestratorStore).sessions.set([chat({ task_id: 't1b', status: 'working' })]);
    f.detectChanges();
    expect(button()).toBeTruthy();
  });

  it('is not shown for a chat with no session on an issue', () => {
    const { button } = setup(chat({ issue_id: undefined, task_id: undefined }), null);
    expect(button()).toBeNull();
  });
});
