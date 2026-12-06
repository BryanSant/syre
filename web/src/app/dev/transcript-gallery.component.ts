import { ChangeDetectionStrategy, Component, computed, signal } from '@angular/core';
import { AgentChatEvent, ChatEventKind } from '../core/models/agent-chat.models';
import { applyEvents, emptyTranscript } from '../core/state/chat-transcript';
import { ChatTranscriptComponent } from '../features/chat/transcript/chat-transcript.component';
import { ToolCallCardComponent } from '../features/chat/transcript/tool-call-card.component';
import { toolView } from '../features/chat/transcript/tool-view';
import { TOOL_FIXTURES } from '../../testing/agent-output.fixtures';
import { FileViewerHostComponent } from '../shared/file-viewer/file-viewer-host.component';

let seq = 0;
function ev(kind: ChatEventKind, fields: Partial<AgentChatEvent> = {}): AgentChatEvent {
  seq++;
  return { chat_id: 'gallery', turn_id: 't1', seq, kind, at: new Date(Date.UTC(2026, 10, 29, 20, 0, seq * 7)).toISOString(), ...fields };
}

/**
 * Prose and transcript shapes agents produce (SYR-XBS8G): GFM markdown, CLI wrappers in
 * prompts, terminal escapes, a background job's notification, a folded long turn.
 */
export function galleryEvents(): AgentChatEvent[] {
  seq = 0;
  const tool = (turn: string, i: number) => ev('tool_call', { turn_id: turn, tool_call: TOOL_FIXTURES[i].call });
  return [
    ev('user_message', { turn_id: 't1', text: 'Where does every agent stand?\n<system-reminder>\nplan mode is on\n</system-reminder>' }),
    ev('thought_delta', { turn_id: 't1', text: 'Check each \x1b[1msource\x1b[0m first.' }),
    tool('t1', 0),
    tool('t1', 4),
    tool('t1', 7),
    ev('plan', { turn_id: 't1', plan: [{ text: 'Read sources', status: 'completed' }, { text: 'Write the table', status: 'in_progress' }] }),
    ev('message', {
      turn_id: 't1',
      message_id: 'm1',
      text: [
        'Where every agent stands now:',
        '',
        '| Agent | Background shells | Sub-agents |',
        '|:---|:---:|---:|',
        '| Claude | ✓ observed + managed | ✓ with steps |',
        '| Grok | process tree only (`SYR-KN6ZV`) | — |',
        '',
        '1. Nested list',
        '   - [x] done item',
        '   - [ ] open item',
        '',
        '> A quote with ~~strike~~ and https://example.com',
        '',
        'The cards come from [tool-view.ts](/Users/bsant/src/oss/syre/web/src/app/features/chat/transcript/tool-view.ts#L34).',
        '',
        '```go',
        'func main() {\n\tprintln("exact  whitespace")\n}',
        '```',
      ].join('\n'),
    }),
    ev('usage', { turn_id: 't1', usage: { input_tokens: 1200, output_tokens: 340, cache_read_tokens: 9000 } }),
    ev('turn_end', { turn_id: 't1', stop_reason: 'end_turn' }),
    ev('user_message', {
      turn_id: 't2',
      text: '<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n<summary>Background command "make test" completed (exit code 0)</summary>\n</task-notification>',
    }),
    ev('message', { turn_id: 't2', message_id: 'm2', text: '\x1b[32mTests passed.\x1b[0m Anything else?' }),
    ev('turn_end', { turn_id: 't2', stop_reason: 'end_turn' }),
  ];
}

/**
 * Dev-only gallery (/dev/transcript): every collected agent output shape rendered by the
 * real transcript and tool cards, so rendering regressions are visible in one place.
 */
@Component({
  selector: 'sy-transcript-gallery',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ChatTranscriptComponent, ToolCallCardComponent, FileViewerHostComponent],
  host: { class: 'block h-screen overflow-y-auto bg-[var(--sy-bg)] text-[var(--sy-text)]' },
  template: `
    <div class="sy-chat-band space-y-8 py-6">
      <header class="space-y-1">
        <h1 class="fs-16 font-semibold">Transcript gallery</h1>
        <p class="fs-12 text-[var(--sy-text-muted)]">
          {{ fixtures.length }} tool calls from {{ agents().length }} agents, and the prose shapes agents write (SYR-XBS8G).
        </p>
        <label class="flex items-center gap-2 fs-12">
          <input type="checkbox" [checked]="open()" (change)="open.set(!open())" />
          Expand every card
        </label>
      </header>

      <section aria-labelledby="g-turns">
        <h2 id="g-turns" class="mb-2 fs-13.5 font-semibold">Turns</h2>
        <sy-chat-transcript class="h-[720px] rounded-[var(--sy-radius-lg)] border border-[var(--sy-hairline)]" [items]="transcript.items" status="done" agent="claude" />
      </section>

      @for (a of agents(); track a) {
        <section [attr.aria-labelledby]="'g-' + a" data-testid="gallery-agent" [attr.data-agent]="a">
          <h2 [id]="'g-' + a" class="mb-2 fs-13.5 font-semibold">{{ a }}</h2>
          <div class="space-y-3">
            @for (f of byAgent(a); track f.call.id) {
              <div data-testid="gallery-tool" [attr.data-shape]="shape(f.call)">
                <div class="mb-1 flex gap-2 fs-11 text-[var(--sy-text-muted)]">
                  <span>{{ f.label }}</span>
                  <span>· {{ shape(f.call) }}</span>
                  <span>· {{ f.source }}</span>
                </div>
                <sy-tool-call-card [call]="f.call" [open]="open()" />
              </div>
            }
          </div>
        </section>
      }
    </div>
    <sy-file-viewer-host />
  `,
})
export class TranscriptGalleryComponent {
  readonly fixtures = TOOL_FIXTURES;
  readonly open = signal(true);
  readonly transcript = applyEvents(emptyTranscript('gallery'), galleryEvents());
  readonly agents = computed(() => [...new Set(TOOL_FIXTURES.map((f) => f.agent))]);

  byAgent(agent: string) {
    return TOOL_FIXTURES.filter((f) => f.agent === agent);
  }

  shape(call: (typeof TOOL_FIXTURES)[number]['call']): string {
    return toolView(call).shape;
  }
}
