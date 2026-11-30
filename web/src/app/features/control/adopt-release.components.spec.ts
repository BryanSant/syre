import { TestBed } from '@angular/core/testing';
import { Router } from '@angular/router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AdoptObservedResult, ReleaseChatResult } from '../../core/models/control.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { SessionHandoffStore } from '../../core/state/session-handoff.store';
import { ReleasedBannerComponent } from '../chat/released-banner.component';
import { AdoptButtonComponent } from './adopt-button.component';
import { ReleaseButtonComponent } from './release-button.component';

async function settle(fixture: {
  detectChanges(): void;
  whenStable(): Promise<unknown>;
}): Promise<void> {
  fixture.detectChanges();
  await fixture.whenStable();
  await new Promise((r) => setTimeout(r, 0));
  fixture.detectChanges();
}

function byTestId(root: HTMLElement, id: string): HTMLElement | null {
  return root.querySelector(`[data-testid="${id}"]`);
}

describe('AdoptButtonComponent', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('auto-adopts exited session immediately without opening a popover', async () => {
    const navigate = vi.fn(async () => true);
    const api = {
      adoptObservedTask: vi.fn(async (): Promise<AdoptObservedResult> => ({
        ok: true,
        state: 'adopted',
        task_id: 't-obs-1',
        chat_id: 'c-1',
        chat_sid: 'c-adopt1',
      })),
    };
    TestBed.configureTestingModule({
      imports: [AdoptButtonComponent],
      providers: [
        { provide: ApiClientService, useValue: api },
        { provide: Router, useValue: { navigate } },
      ],
    });
    const f = TestBed.createComponent(AdoptButtonComponent);
    f.componentRef.setInput('taskId', 't-obs-1');
    f.componentRef.setInput('agent', 'claude');
    f.componentRef.setInput('status', 'idle');
    await settle(f);

    const btn = byTestId(f.nativeElement, 'session-adopt');
    expect(btn).toBeTruthy();
    btn!.click();
    await settle(f);

    expect(api.adoptObservedTask).toHaveBeenCalledWith('t-obs-1', 'auto');
    expect(byTestId(f.nativeElement, 'adopt-popover')).toBeNull();
    expect(navigate).toHaveBeenCalledWith(['/command', 'c-adopt1']);
  });

  it('shows Adopt when idle (default) and Interrupt & adopt (red) for live working session, then arms Waiting to adopt', async () => {
    const api = {
      adoptObservedTask: vi
        .fn()
        .mockResolvedValueOnce({
          ok: false,
          state: 'conflict',
          task_id: 't-obs-2',
          live: true,
          pid: 4242,
          status: 'working',
          can_stop: true,
          reason: 'active',
        } satisfies AdoptObservedResult)
        .mockResolvedValueOnce({
          ok: true,
          state: 'waiting',
          task_id: 't-obs-2',
        } satisfies AdoptObservedResult),
      cancelPendingAdopt: vi.fn(async () => ({ ok: true, task_id: 't-obs-2', canceled: true })),
    };
    TestBed.configureTestingModule({
      imports: [AdoptButtonComponent],
      providers: [
        { provide: ApiClientService, useValue: api },
        { provide: Router, useValue: { navigate: vi.fn() } },
      ],
    });
    const f = TestBed.createComponent(AdoptButtonComponent);
    f.componentRef.setInput('taskId', 't-obs-2');
    f.componentRef.setInput('agent', 'claude');
    f.componentRef.setInput('status', 'running');
    await settle(f);

    byTestId(f.nativeElement, 'session-adopt')!.click();
    await settle(f);

    const pop = byTestId(f.nativeElement, 'adopt-popover');
    expect(pop).toBeTruthy();
    expect(pop!.textContent).toContain('PID 4242');
    expect(byTestId(f.nativeElement, 'adopt-when-idle')).toBeTruthy();
    expect(byTestId(f.nativeElement, 'adopt-interrupt')).toBeTruthy();

    byTestId(f.nativeElement, 'adopt-when-idle')!.click();
    await settle(f);

    expect(api.adoptObservedTask).toHaveBeenCalledWith('t-obs-2', 'when_idle');
    const waitingBtn = byTestId(f.nativeElement, 'adopt-waiting');
    expect(waitingBtn).toBeTruthy();
    expect(waitingBtn!.textContent).toContain('Waiting to adopt');

    waitingBtn!.click();
    await settle(f);
    expect(api.cancelPendingAdopt).toHaveBeenCalledWith('t-obs-2');
    expect(byTestId(f.nativeElement, 'session-adopt')).toBeTruthy();
  });

  it('hides Adopt for ineligible agents such as cursor', async () => {
    TestBed.configureTestingModule({
      imports: [AdoptButtonComponent],
      providers: [
        { provide: ApiClientService, useValue: {} },
        { provide: Router, useValue: { navigate: vi.fn() } },
      ],
    });
    const f = TestBed.createComponent(AdoptButtonComponent);
    f.componentRef.setInput('taskId', 't-cur');
    f.componentRef.setInput('agent', 'cursor');
    f.componentRef.setInput('status', 'running');
    await settle(f);

    expect(byTestId(f.nativeElement, 'session-adopt')).toBeNull();
  });
});

describe('ReleaseButtonComponent & ReleasedBannerComponent', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('prompts inline confirmation when releasing a working chat and releases on force confirm', async () => {
    const api = {
      releaseChat: vi
        .fn()
        .mockResolvedValueOnce({
          ok: false,
          chat_id: 'c-1',
          conflict: true,
          status: 'working',
          reason: 'A turn is still in progress.',
        } satisfies ReleaseChatResult)
        .mockResolvedValueOnce({
          ok: true,
          chat_id: 'c-1',
          status: 'released',
          session_id: 'sess-1',
          cwd: '/tmp/repo',
          cli_command: 'cd /tmp/repo && claude --resume sess-1',
        } satisfies ReleaseChatResult),
    };
    TestBed.configureTestingModule({
      imports: [ReleaseButtonComponent],
      providers: [{ provide: ApiClientService, useValue: api }],
    });
    const f = TestBed.createComponent(ReleaseButtonComponent);
    f.componentRef.setInput('chatId', 'c-1');
    f.componentRef.setInput('status', 'working');
    f.componentRef.setInput('hasAgentSession', true);
    await settle(f);

    byTestId(f.nativeElement, 'session-release-chat')!.click();
    await settle(f);

    expect(byTestId(f.nativeElement, 'release-force-confirm')).toBeTruthy();
    byTestId(f.nativeElement, 'release-force-confirm')!.click();
    await settle(f);

    expect(api.releaseChat).toHaveBeenCalledWith('c-1', true);
    const store = TestBed.inject(SessionHandoffStore);
    expect(store.releaseHint('c-1')?.cli_command).toContain('claude --resume sess-1');
  });

  it('renders generic Released banner with session ID, optional CLI hint, and Re-adopt action', async () => {
    const api = {
      chatReleaseHint: vi.fn(async (): Promise<ReleaseChatResult> => ({
        ok: true,
        chat_id: 'c-2',
        status: 'released',
        session_id: 'sess-xyz',
        cwd: '/src/syre',
        cli_command: 'cd /src/syre && claude --resume sess-xyz',
      })),
      readoptChat: vi.fn(async (): Promise<AdoptObservedResult> => ({
        ok: true,
        state: 'adopted',
        chat_id: 'c-2',
      })),
    };
    TestBed.configureTestingModule({
      imports: [ReleasedBannerComponent],
      providers: [{ provide: ApiClientService, useValue: api }],
    });
    const f = TestBed.createComponent(ReleasedBannerComponent);
    f.componentRef.setInput('chatId', 'c-2');
    f.componentRef.setInput('sessionId', 'sess-xyz');
    f.componentRef.setInput('cwd', '/src/syre');
    await settle(f);

    expect(byTestId(f.nativeElement, 'chat-released-banner')).toBeTruthy();
    expect(byTestId(f.nativeElement, 'released-session-id')!.textContent).toContain('sess-xyz');
    expect(byTestId(f.nativeElement, 'released-cli-command')!.textContent).toContain('claude --resume sess-xyz');

    byTestId(f.nativeElement, 'chat-readopt')!.click();
    await settle(f);
    expect(api.readoptChat).toHaveBeenCalledWith('c-2', 'auto');
  });
});
