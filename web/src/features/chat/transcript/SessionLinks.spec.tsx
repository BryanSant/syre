import { fireEvent, render, screen } from '@solidjs/testing-library';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../../core/app-context';
import {
  applyEvents,
  collectSessionLinks,
  emptyTranscript,
  type TranscriptItem,
} from '../../../core/state/chat-transcript';
import { AGENT_EVENT, type AgentChatEvent } from '../../../core/models/agent-chat.models';
import { SessionLinks } from './SessionLinks';
import { ToolCallCard } from './ToolCallCard';

const NOW = '2026-12-08T16:18:10Z';

function artifactEvents(): AgentChatEvent[] {
  return [
    {
      chat_id: 'c1',
      seq: 1,
      kind: AGENT_EVENT.toolCall,
      at: NOW,
      tool_call: {
        id: 'tu1',
        name: 'mcp__claude-artifacts__create_from_type',
        kind: 'other',
        title: 'Artifact: Capacity meter — options',
        status: 'running',
      },
    },
    {
      chat_id: 'c1',
      seq: 2,
      kind: AGENT_EVENT.toolCall,
      at: NOW,
      tool_call: {
        id: 'tu1',
        name: 'mcp__claude-artifacts__create_from_type',
        status: 'completed',
        links: [
          {
            id: 'slug-1',
            url: 'https://claude.ai/artifact/Ex4mpleArtifact000001',
            title: 'Capacity meter — options',
            kind: 'artifact',
          },
        ],
      },
    },
    {
      chat_id: 'c1',
      seq: 3,
      kind: AGENT_EVENT.toolCall,
      at: NOW,
      tool_call: {
        id: 'tu2',
        name: 'mcp__claude-artifacts__publish_files',
        kind: 'other',
        title: 'claude-artifacts: publish_files',
        status: 'completed',
        links: [
          {
            id: 'slug-1',
            url: 'https://claude.ai/artifact/Ex4mpleArtifact000001',
            kind: 'artifact',
          },
        ],
      },
    },
  ];
}

describe('SessionLinks and ToolCallCard artifact links', () => {
  let app: AppContainer;

  beforeEach(() => {
    localStorage.clear();
    app = createAppContainer({ hostWindow: null });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
  });

  it('deduplicates republished artifacts by slug and keeps the title', () => {
    const state = applyEvents(emptyTranscript('c1'), artifactEvents());
    const links = collectSessionLinks(state.items);
    expect(links).toHaveLength(1);
    expect(links[0]).toEqual({
      id: 'slug-1',
      url: 'https://claude.ai/artifact/Ex4mpleArtifact000001',
      title: 'Capacity meter — options',
      kind: 'artifact',
    });
  });

  it('renders a clickable chip in SessionLinks and filters unsafe URLs', () => {
    const state = applyEvents(emptyTranscript('c1'), artifactEvents());
    const items: TranscriptItem[] = [
      ...state.items,
      {
        type: 'tool',
        key: 'tc:bad',
        turnId: 't1',
        at: NOW,
        call: {
          id: 'bad',
          name: 'mcp__x__y',
          status: 'completed',
          links: [{ url: 'javascript:alert(1)', title: 'Bad', kind: 'external' }],
        },
      },
    ];

    render(() => (
      <AppContext value={app}>
        <SessionLinks items={items} />
      </AppContext>
    ));

    const chips = screen.getAllByTestId('session-link-chip');
    expect(chips).toHaveLength(1);
    expect(chips[0]).toHaveAttribute('href', 'https://claude.ai/artifact/Ex4mpleArtifact000001');
    expect(chips[0]).toHaveAttribute('target', '_blank');
    expect(chips[0]).toHaveAttribute('data-link-kind', 'artifact');
    expect(chips[0].textContent).toContain('Capacity meter — options');
    expect(chips[0].textContent).toContain('claude.ai');
  });

  it('renders clickable artifact links directly on a collapsed ToolCallCard', () => {
    render(() => (
      <AppContext value={app}>
        <ToolCallCard
          call={{
            id: 'tu1',
            name: 'mcp__claude-artifacts__create_from_type',
            kind: 'other',
            title: 'Artifact: Capacity meter — options',
            status: 'completed',
            links: [
              {
                id: 'slug-1',
                url: 'https://claude.ai/artifact/Ex4mpleArtifact000001',
                title: 'Capacity meter — options',
                kind: 'artifact',
              },
            ],
          }}
        />
      </AppContext>
    ));

    const link = screen.getByTestId('tool-link');
    expect(link).toHaveAttribute('href', 'https://claude.ai/artifact/Ex4mpleArtifact000001');
    expect(link).toHaveAttribute('target', '_blank');
    expect(link.textContent).toContain('Capacity meter — options');
  });

  it('opens local file artifacts in FileViewer when clicked in SessionLinks', () => {
    const openSpy = vi.spyOn(app.fileViewer, 'open');
    const items: TranscriptItem[] = [
      {
        type: 'tool',
        key: 'tc:agy-art',
        turnId: 't1',
        at: NOW,
        call: {
          id: 'agy-art',
          name: 'write_file',
          kind: 'edit',
          status: 'completed',
          links: [
            {
              id: '/home/alice/.gemini/antigravity-cli/brain/conv-1/plan.md',
              path: '/home/alice/.gemini/antigravity-cli/brain/conv-1/plan.md',
              title: 'plan.md',
              kind: 'file',
            },
          ],
        },
      },
    ];
    const source = { scope: 'tasks' as const, id: 'task-1' };

    render(() => (
      <AppContext value={app}>
        <SessionLinks items={items} source={source} />
      </AppContext>
    ));

    const chip = screen.getByTestId('session-link-chip');
    expect(chip.tagName).toBe('BUTTON');
    expect(chip).toHaveAttribute('data-link-kind', 'file');
    expect(chip.textContent).toContain('plan.md');

    fireEvent.click(chip);
    expect(openSpy).toHaveBeenCalledWith({
      source,
      path: '/home/alice/.gemini/antigravity-cli/brain/conv-1/plan.md',
      mode: 'file',
    });
  });
});
