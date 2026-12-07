import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from '../../core/services/api-client.service';
import { ActivityStore } from '../../core/state/activity.store';
import { emptyTranscript } from '../../core/state/chat-transcript';
import { ObservedTranscriptStore } from '../../core/state/observed-transcript.store';
import { ObservedTranscriptComponent } from './observed-transcript.component';

describe('ObservedTranscriptComponent', () => {
  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            getObservedTranscript: vi.fn(async () => ({
              external_id: 'ext-1',
              available: true,
              events: [],
            })),
          },
        },
      ],
    });
  });

  afterEach(() => {
    TestBed.resetTestingModule();
  });

  it('aligns the background-jobs dock to the same chat column band as the transcript', () => {
    const store = TestBed.inject(ObservedTranscriptStore);
    vi.spyOn(store, 'load').mockResolvedValue();
    store.views.set({
      'task-1': {
        loading: false,
        available: true,
        reason: '',
        truncated: false,
        transcript: emptyTranscript('task-1'),
        usageByKey: {},
        tokens: null,
      },
    });
    const now = new Date().toISOString();
    const activity = TestBed.inject(ActivityStore);
    activity.apply({
      task_id: 'task-1',
      state: 'working',
      since: now,
      at: now,
      nodes: [
        {
          id: 'shell-1',
          kind: 'shell',
          title: 'Running tests',
          command: 'go test ./...',
          state: 'running',
          started_at: now,
          since: now,
        },
      ],
    });

    const fixture = TestBed.createComponent(ObservedTranscriptComponent);
    fixture.componentRef.setInput('taskId', 'task-1');
    fixture.componentRef.setInput('agent', 'claude');
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    const scroller = root.querySelector('[role="log"]') as HTMLElement;
    const channel = root.querySelector('[data-testid="transcript-channel"]') as HTMLElement;
    const dock = root.querySelector('sy-background-jobs') as HTMLElement;

    expect(scroller.classList.contains('sy-chat-gutter')).toBe(true);
    expect(channel.classList.contains('sy-chat-channel')).toBe(true);
    expect(dock.classList.contains('sy-chat-band')).toBe(true);
    expect(dock.classList.contains('sy-chat-channel')).toBe(false);
    expect(dock.classList.contains('px-4')).toBe(false);
    expect(root.querySelector('[data-testid="background-jobs"]')).toBeTruthy();
  });
});
