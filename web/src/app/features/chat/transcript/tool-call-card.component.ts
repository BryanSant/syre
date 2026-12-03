import { NgTemplateOutlet } from '@angular/common';
import { ChangeDetectionStrategy, Component, computed, inject, input, linkedSignal, signal } from '@angular/core';
import { AgentToolCall } from '../../../core/models/agent-chat.models';
import { stripTerminal } from '../../../core/state/agent-text';
import type { ToolItem } from '../../../core/state/chat-transcript';
import { IconComponent } from '../../../shared/icon.component';
import { MarkdownViewComponent } from '../../../shared/markdown-view.component';
import { TooltipDirective } from '../../../shared/tooltip.directive';
import { PathRootsStore } from '../../../core/state/path-roots.store';
import { PathComponent } from '../../../shared/file-path/path.component';
import { isWriteCall, viewerCall } from '../../../shared/file-viewer/file-view-model';
import { FileViewerService } from '../../../shared/file-viewer/file-viewer.service';
import { TRANSCRIPT_HOST } from '../../../shared/file-viewer/transcript-source';
import { ChatImagesComponent } from './chat-images.component';
import { AnsiSpan, DiffLine, FileDiff, ToolView, ansiSpans, clipLines, shortCommand, tidyOutput, toolView } from './tool-view';

export function toolIcon(kind: string | undefined, name = ''): string {
  switch (kind) {
    case 'read':
      return 'file';
    case 'edit':
      return 'file-edit';
    case 'execute':
      return 'shell';
    case 'search':
      return 'search';
    case 'fetch':
      return 'globe';
    case 'think':
      return 'brain';
  }
  const n = name.toLowerCase();
  if (/bash|shell|exec|run/.test(n)) return 'shell';
  if (/edit|write|patch/.test(n)) return 'file-edit';
  if (/read|view|cat/.test(n)) return 'file';
  if (/grep|glob|search|find/.test(n)) return 'search';
  if (/fetch|web|http/.test(n)) return 'globe';
  if (/^(task|agent|spawn_agent|invoke_subagent|collabagenttoolcall|subagentactivity)$/.test(n)) return 'brain';
  return 'wrench';
}

/** A diff longer than this shows its first lines until expanded. */
const DIFF_LINES_SHOWN = 160;

const SAFE_URL = /^https?:\/\/[^\s"'<>]+$/i;

let nextId = 0;

/**
 * One tool call: icon by kind, title, live status, and a body that shows the call the
 * way a person reads it (tool-view.ts): a shell command with its output and exit code,
 * an edit as a diff, a read's path and range, a search's pattern, a sub-agent's prompt
 * and answer. The raw input and output stay one click away.
 */
@Component({
  selector: 'sy-tool-call-card',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ChatImagesComponent, IconComponent, MarkdownViewComponent, NgTemplateOutlet, PathComponent, TooltipDirective],
  host: { class: 'block min-w-0' },
  styles: `
    /* The shell card is a terminal: dark in both themes, so it pins the dark tokens its
       children read instead of following the theme. */
    .sy-term {
      background: #0d0e11; color: #c9cbd2;
      --sy-text: #ececed; --sy-text-secondary: #9a9ca4; --sy-text-muted: #8f9199;
      --sy-raised: rgba(255, 255, 255, 0.07); --sy-raised-strong: rgba(255, 255, 255, 0.11);
      --sy-focus-bg: rgba(255, 255, 255, 0.1);
    }
    .sy-ansi-black { color: #6b6e78; }
    .sy-ansi-red { color: #f07a7a; }
    .sy-ansi-green { color: #7fd08f; }
    .sy-ansi-yellow { color: #e6c46a; }
    .sy-ansi-blue { color: #7aa8e8; }
    .sy-ansi-magenta { color: #c99be8; }
    .sy-ansi-cyan { color: #6fcfd6; }
    .sy-ansi-white { color: #e4e4e7; }
    .sy-ansi-bright-black { color: #8a8c94; }
    .sy-ansi-bright-red { color: #ff9a9a; }
    .sy-ansi-bright-green { color: #9ce6aa; }
    .sy-ansi-bright-yellow { color: #f5d98a; }
    .sy-ansi-bright-blue { color: #9ec2f5; }
    .sy-ansi-bright-magenta { color: #dcb6f5; }
    .sy-ansi-bright-cyan { color: #92e2e8; }
    .sy-ansi-bright-white { color: #ffffff; }
    .sy-diff-add { background: rgba(63, 185, 80, 0.14); }
    .sy-diff-del { background: rgba(248, 81, 73, 0.14); }
    .sy-open-file { display: flex; align-items: center; gap: 6px; min-width: 0; border: 0; padding: 0; background: transparent; color: var(--sy-text-secondary); cursor: pointer; text-align: left; }
    .sy-open-file:hover { color: var(--sy-blue); }
    .sy-open-file:hover sy-path { text-decoration: underline; }
    .sy-open-file:focus-visible { outline: none; background-color: var(--sy-focus-bg); border-radius: 4px; }
  `,
  template: `
    <ng-template #spans let-list>@for (s of list; track $index) {<span [class]="s.cls">{{ s.text }}</span>}</ng-template>

    <div
      class="rounded-[var(--sy-radius-lg)] fs-12"
      [class]="nested() ? 'bg-[var(--sy-surface-card)] border border-[var(--sy-hairline)]' : 'bg-[var(--sy-surface-1)]'"
      [attr.data-tool-status]="call().status"
      [attr.data-tool-shape]="view().shape"
    >
      <button
        type="button"
        class="sy-hit flex w-full items-center gap-2.5 rounded-[var(--sy-radius-lg)] px-3 py-2 text-left cursor-pointer hover:bg-[var(--sy-raised)] transition-colors sy-focusable"
        [attr.aria-expanded]="expanded()"
        [attr.aria-controls]="bodyId"
        (click)="expanded.set(!expanded())"
      >
        <span class="text-[var(--sy-text-secondary)] shrink-0"><app-icon [name]="icon()" [size]="16" /></span>
        @if (header().path; as hp) {<span class="flex-1 min-w-0 flex items-baseline gap-1.5 text-[var(--sy-text)]" data-testid="tool-title"><span class="shrink-0">{{ header().text }} </span><sy-path class="flex-1 font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]" [path]="hp" [roots]="roots()" /></span>} @else {<span class="flex-1 min-w-0 truncate text-[var(--sy-text)]" data-testid="tool-title" [syTooltip]="headerFullText()" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">{{ header().text }}@if (header().strong) {<b class="font-semibold">{{ header().strong }}</b>}@if (header().code) {<code class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]">{{ header().code }}</code>}</span>}
        @if (badge(); as b) {
          <span class="shrink-0 font-mono-ide fs-10.5" [class]="b.cls" data-testid="tool-badge">{{ b.text }}</span>
        }
        @if (call().title && call().name) {
          <span class="hidden sm:inline font-mono-ide fs-10.5 text-[var(--sy-text-muted)] shrink-0">{{ call().name }}</span>
        }
        <span class="shrink-0 inline-flex items-center" [attr.aria-label]="statusLabel()" role="img">
          @switch (statusClass()) {
            @case ('running') {
              <span class="sy-spinner text-[var(--sy-blue)]" style="width: 11px; height: 11px"></span>
            }
            @case ('completed') {
              <span class="text-[var(--sy-green)]"><app-icon name="check" [size]="16" /></span>
            }
            @case ('nonzero') {
              <!-- Shell commands returning non-zero (e.g. grep with no matches) are normal; omit the green check without showing an alarm icon. -->
            }
            @case ('failed') {
              <span class="text-[var(--sy-red)]"><app-icon name="x-circle" [size]="16" /></span>
            }
            @default {
              <span class="h-2 w-2 rounded-full border border-[var(--sy-text-muted)]"></span>
            }
          }
        </span>
        <span class="text-[var(--sy-text-muted)] shrink-0 transition-transform" [class.rotate-90]="expanded()">
          <app-icon name="chevron-right" [size]="13" />
        </span>
      </button>
      @if (call().images?.length && !raw()) {
        <div class="px-3 pb-2.5" [class.pt-0.5]="!expanded()">
          <sy-chat-images [images]="call().images!" />
        </div>
      }
      @if (expanded()) {
        <div [id]="bodyId" class="px-3 pb-3 space-y-2">
          @if (!raw()) {
            @let v = view();
            @switch (v.shape) {
              @case ('shell') {
                @if (v.shape === 'shell') {
                  <div class="sy-term overflow-hidden rounded-[var(--sy-radius-md)] font-mono-ide fs-11 leading-relaxed" data-testid="tool-shell">
                    <pre class="max-h-40 overflow-auto px-2.5 pt-2 pb-1.5 whitespace-pre-wrap break-words text-[var(--sy-text)]" data-testid="tool-command"><span class="select-none text-[var(--sy-text-muted)]">$ </span>{{ v.command }}</pre>
                    @if (v.output) {
                      <pre class="max-h-80 overflow-auto border-t border-white/5 px-2.5 py-2 whitespace-pre-wrap break-words" data-testid="tool-output">@if (clipped(); as c) {<ng-container *ngTemplateOutlet="spans; context: { $implicit: spansOf(c.head) }" />
<button type="button" class="my-1 rounded bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 text-[var(--sy-text-secondary)] hover:bg-[var(--sy-raised-strong)] cursor-pointer sy-focusable" data-testid="tool-show-all" (click)="showAll.set(true)">Show {{ c.hidden }} more lines</button>
<ng-container *ngTemplateOutlet="spans; context: { $implicit: spansOf(c.tail) }" />} @else {<ng-container *ngTemplateOutlet="spans; context: { $implicit: spansOf(v.output) }" />}</pre>
                    }
                    @if (v.exitCode !== null) {
                      <div class="border-t border-white/5 px-2.5 py-1 fs-10.5" [class]="v.exitCode === 0 ? 'text-[var(--sy-text-muted)]' : 'text-[var(--sy-text-secondary)]'" data-testid="tool-exit">
                        exit {{ v.exitCode }}
                      </div>
                    }
                  </div>
                }
              }
              @case ('edit') {
                @if (v.shape === 'edit') {
                  @for (f of v.files; track $index) {
                    <div class="overflow-hidden rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)]" data-testid="tool-diff">
                      <div class="flex items-center gap-2 border-b border-[var(--sy-border-subtle)] px-2.5 py-1.5 fs-11">
                        @if (f.path) {
                          <button type="button" class="sy-open-file flex-1 font-mono-ide" data-testid="tool-open-file" [attr.aria-label]="'Open ' + f.path" (click)="openEdit(f.path)">
                            <sy-path class="flex-1" [path]="filePath(f.path)" [roots]="roots()" />
                            <app-icon name="eye" [size]="14" />
                          </button>
                        } @else {
                          <span class="min-w-0 flex-1 truncate font-mono-ide text-[var(--sy-text-secondary)]">file</span>
                        }
                        @if (f.created) {
                          <span class="text-[var(--sy-text-muted)]">new file</span>
                        }
                        <span class="font-mono-ide text-[var(--sy-green)]">+{{ f.added }}</span>
                        <span class="font-mono-ide text-[var(--sy-red)]">−{{ f.removed }}</span>
                      </div>
                      <div class="max-h-96 overflow-auto font-mono-ide fs-11 leading-[1.55]">
                        @for (l of shownLines(f); track $index) {
                          @if (l.op === '@') {
                            <div class="px-2.5 py-0.5 text-[var(--sy-text-muted)] bg-[var(--sy-field-bg)]">{{ l.text || '⋯' }}</div>
                          } @else {
                            <div
                              class="flex whitespace-pre-wrap break-words text-[var(--sy-text)]"
                              [class.sy-diff-add]="l.op === '+'"
                              [class.sy-diff-del]="l.op === '-'"
                              [attr.data-op]="l.op"
                            >
                              <span class="w-5 shrink-0 select-none text-center text-[var(--sy-text-muted)]" aria-hidden="true">{{ l.op === ' ' ? '' : l.op === '-' ? '−' : '+' }}</span>
                              <span class="min-w-0 flex-1 pr-2.5">{{ l.text || ' ' }}</span>
                            </div>
                          }
                        }
                        @if (!showAll() && f.lines.length > diffMax) {
                          <button type="button" class="m-1.5 rounded bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 text-[var(--sy-text-secondary)] hover:bg-[var(--sy-raised-strong)] cursor-pointer sy-focusable" (click)="showAll.set(true)">
                            Show {{ f.lines.length - diffMax }} more lines
                          </button>
                        }
                      </div>
                    </div>
                  }
                  @if (v.output) {
                    <pre class="max-h-40 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">{{ clean(v.output) }}</pre>
                  }
                }
              }
              @case ('read') {
                @if (v.shape === 'read') {
                  <div class="flex flex-wrap items-baseline gap-2 fs-11" data-testid="tool-read">
                    <button type="button" class="sy-open-file min-w-0 flex-1 font-mono-ide" data-testid="tool-open-file" [attr.aria-label]="'Open ' + v.path" (click)="openRead(v.path)">
                      <sy-path class="flex-1" [path]="v.path" [roots]="roots()" />
                      <app-icon name="eye" [size]="14" />
                    </button>
                    @if (v.range) {
                      <span class="text-[var(--sy-text-muted)]">{{ v.range }}</span>
                    }
                  </div>
                  @if (v.output) {
                    <pre class="max-h-72 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre">{{ clean(v.output) }}</pre>
                  }
                }
              }
              @case ('search') {
                @if (v.shape === 'search') {
                  <div class="flex flex-wrap items-baseline gap-2 fs-11" data-testid="tool-search">
                    <code class="rounded bg-[var(--sy-surface-well)] px-1.5 py-0.5 font-mono-ide text-[var(--sy-text)]">{{ v.pattern }}</code>
                    @if (v.path) {
                      <span class="min-w-0 text-[var(--sy-text-muted)]">in <sy-path class="inline font-mono-ide" [path]="v.path" [roots]="roots()" [chars]="60" /></span>
                    }
                    @if (hits() !== null) {
                      <span class="text-[var(--sy-text-muted)]">{{ hits() }} {{ hits() === 1 ? 'result' : 'results' }}</span>
                    }
                  </div>
                  @if (v.output) {
                    <pre class="max-h-72 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">{{ clean(v.output) }}</pre>
                  }
                }
              }
              @case ('fetch') {
                @if (v.shape === 'fetch') {
                  <div class="space-y-1 fs-11.5" data-testid="tool-fetch">
                    @if (v.url) {
                      @if (safeUrl(v.url)) {
                        <a [href]="v.url" target="_blank" rel="noopener noreferrer" class="break-all text-[var(--sy-blue)] underline hover:opacity-80">{{ v.url }}</a>
                      } @else {
                        <span class="break-all font-mono-ide">{{ v.url }}</span>
                      }
                    }
                    @if (v.query) {
                      <div class="text-[var(--sy-text-secondary)]">“{{ v.query }}”</div>
                    }
                  </div>
                  @if (v.output) {
                    <div class="max-h-80 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2.5"><app-markdown-view [content]="v.output" /></div>
                  }
                }
              }
              @case ('agent') {
                @if (v.shape === 'agent') {
                  <div class="space-y-2" data-testid="tool-agent">
                    @if (v.agentType) {
                      <div class="fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">{{ v.agentType }}</div>
                    }
                    @if (v.prompt) {
                      <div>
                        <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">Prompt</div>
                        <div class="max-h-56 overflow-auto rounded-[var(--sy-radius-md)] border-l-2 border-[var(--sy-hairline)] pl-3 text-[var(--sy-text-secondary)]"><app-markdown-view [content]="v.prompt" /></div>
                      </div>
                    }
                    @if (children().length) {
                      <ng-container *ngTemplateOutlet="nestedSteps" />
                    }
                    @if (v.output) {
                      <div>
                        <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">Result</div>
                        <div class="max-h-96 overflow-auto"><app-markdown-view [content]="v.output" /></div>
                      </div>
                    }
                    @if (!v.prompt && !v.output && !children().length) {
                      <div class="fs-11.5 text-[var(--sy-text-muted)]">No details reported.</div>
                    }
                  </div>
                }
              }
              @case ('websearch') {
                @if (v.shape === 'websearch') {
                  <div class="space-y-2 fs-11.5" data-testid="tool-websearch">
                    @if (v.query) {
                      <div class="text-[var(--sy-text-secondary)]">“{{ v.query }}”</div>
                    }
                    <ul class="space-y-1" data-testid="tool-sources">
                      @for (s of v.sources; track s.url) {
                        <li class="min-w-0">
                          @if (safeUrl(s.url)) {
                            <a [href]="s.url" target="_blank" rel="noopener noreferrer" class="block truncate text-[var(--sy-blue)] underline hover:opacity-80" [attr.title]="s.url">{{ s.title }}</a>
                          } @else {
                            <span class="block truncate font-mono-ide" [attr.title]="s.url">{{ s.title }}</span>
                          }
                        </li>
                      }
                    </ul>
                    @if (v.output) {
                      <div class="max-h-80 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2.5"><app-markdown-view [content]="v.output" /></div>
                    }
                  </div>
                }
              }
              @case ('markdown') {
                @if (v.shape === 'markdown') {
                  <div class="max-h-96 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2.5" data-testid="tool-markdown"><app-markdown-view [content]="v.output" /></div>
                }
              }
              @case ('skill') {
                @if (v.shape === 'skill') {
                  <div class="space-y-2" data-testid="tool-skill">
                    @if (v.args) {
                      <pre class="max-h-40 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">{{ v.args }}</pre>
                    }
                    @if (v.output) {
                      <div class="fs-11.5 text-[var(--sy-text-secondary)] break-words">{{ clean(v.output) }}</div>
                    }
                  </div>
                }
              }
              @default {
                <ng-container *ngTemplateOutlet="rawBody" />
              }
            }
            @if (v.shape !== 'agent' && children().length) {
              <ng-container *ngTemplateOutlet="nestedSteps" />
            }
          } @else {
            <ng-container *ngTemplateOutlet="rawBody" />
          }
          @if (view().shape !== 'generic') {
            <div class="flex justify-end">
              <button
                type="button"
                class="rounded px-1.5 py-0.5 fs-10.5 text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text-secondary)] cursor-pointer sy-focusable"
                data-testid="tool-raw"
                [attr.aria-pressed]="raw()"
                (click)="raw.set(!raw())"
              >
                {{ raw() ? 'Formatted' : 'Raw' }}
              </button>
            </div>
          }
        </div>
      }
    </div>

    <ng-template #nestedSteps>
      <div data-testid="tool-children">
        <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">Steps ({{ children().length }})</div>
        <div class="border-l-2 border-[var(--sy-hairline)] pl-2.5 space-y-1.5">
          @for (ch of children(); track ch.key) {
            <sy-tool-call-card [call]="ch.call" [children]="ch.children ?? []" [nested]="true" />
          }
        </div>
      </div>
    </ng-template>

    <ng-template #rawBody>
      @if (call().paths?.length) {
        <div class="flex flex-wrap gap-1">
          @for (p of call().paths; track p) {
            <sy-path class="inline rounded-full bg-[var(--sy-raised)] px-2 py-0.5 font-mono-ide fs-10.5 text-[var(--sy-text-secondary)]" [path]="p" [roots]="roots()" [chars]="56" />
          }
        </div>
      }
      @if (call().input) {
        <div>
          <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">Input</div>
          <pre class="max-h-56 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words" data-testid="tool-raw-input">{{ pretty(call().input!) }}</pre>
        </div>
      }
      @if (call().output) {
        <div>
          <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">Output</div>
          <pre class="max-h-72 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">{{ rawOutput() }}</pre>
        </div>
      }
      @if (!call().input && !call().output && !call().paths?.length && !call().images?.length) {
        <div class="fs-11.5 text-[var(--sy-text-muted)]">No details reported.</div>
      }
    </ng-template>
  `,
})
export class ToolCallCardComponent {
  private readonly host = inject(TRANSCRIPT_HOST, { optional: true });
  private readonly rootsStore = inject(PathRootsStore);
  private readonly viewer = inject(FileViewerService);
  readonly call = input.required<AgentToolCall>();
  /** Sub-agent tool calls nested under this call (parent_tool_call_id === call.id). */
  readonly children = input<ToolItem[]>([]);
  /** Rendered inside a parent tool card. */
  readonly nested = input(false);
  /** The session's repo roots, home and cwd, for showing paths (SYR-AGZBX). */
  readonly roots = computed(() => this.rootsStore.peek(this.host?.source()));
  /** Starts expanded (the dev gallery). */
  readonly open = input(false);
  readonly expanded = linkedSignal(() => this.open());
  /** Shows the raw input and output instead of the formatted view. */
  readonly raw = signal(false);
  /** Long output and diffs are shown in full. */
  readonly showAll = signal(false);
  readonly bodyId = `sy-tool-${++nextId}`;
  readonly diffMax = DIFF_LINES_SHOWN;

  readonly view = computed<ToolView>(() => toolView(this.call()));
  readonly icon = computed(() => toolIcon(this.call().kind, this.call().name));

  /** A shell call reads by what it is for (its description); everything else by its title. */
  /**
   * The collapsed card's line. A shell call reads by what it is for (its description),
   * or, when the agent gave none, "Shell command: " and the program it runs; the full
   * command and output are shown only when expanded. A skill names its skill.
   */
  readonly header = computed<{ text: string; strong?: string; code?: string; path?: string }>(() => {
    const v = this.view();
    const c = this.call();
    if (v.shape === 'shell') {
      if (v.description) return { text: v.description };
      const short = shortCommand(v.command);
      return short ? { text: 'Shell command: ', code: short } : { text: 'Shell command' };
    }
    if (v.shape === 'skill') return { text: 'Using skill: ', strong: v.skill };
    if (v.shape === 'agent' && v.description) return { text: `Agent: ${v.description}` };
    const titled = (c.title || '').match(/^(\w[\w ]*):\s+(.+)$/);
    if (v.shape === 'read' && v.path) return { text: titled?.[1] ?? 'Read', path: v.path };
    if (v.shape === 'edit' && v.files.length === 1 && v.files[0].path) return { text: titled?.[1] ?? 'Edit', path: this.filePath(v.files[0].path) };
    return { text: c.title || c.name || 'tool' };
  });

  readonly headerFullText = computed(() => {
    const h = this.header();
    return `${h.text}${h.strong ?? ''}${h.code ?? ''}`;
  });

  /** +added −removed for an edit; a non-zero exit for a shell call. */
  readonly badge = computed<{ text: string; cls: string } | null>(() => {
    const v = this.view();
    if (v.shape === 'edit') {
      const add = v.files.reduce((n, f) => n + f.added, 0);
      const del = v.files.reduce((n, f) => n + f.removed, 0);
      return { text: `+${add} −${del}`, cls: 'text-[var(--sy-text-muted)]' };
    }
    const ec = v.shape === 'shell' ? v.exitCode : (this.call().exit_code ?? null);
    if (ec !== null && ec !== 0) return { text: `exit ${ec}`, cls: 'text-[var(--sy-text-muted)]' };
    const n = this.children().length;
    if (n > 0) return { text: `${n} ${n === 1 ? 'step' : 'steps'}`, cls: 'text-[var(--sy-text-muted)]' };
    const imgs = this.call().images?.length ?? 0;
    if (imgs > 0) return { text: `${imgs} ${imgs === 1 ? 'image' : 'images'}`, cls: 'text-[var(--sy-text-muted)]' };
    return null;
  });

  readonly clipped = computed(() => {
    const v = this.view();
    return v.shape === 'shell' && !this.showAll() ? clipLines(v.output) : null;
  });

  readonly hits = computed<number | null>(() => {
    const v = this.view();
    if (v.shape !== 'search' || !v.output.trim()) return null;
    const m = v.output.match(/^Found (\d+) (?:files?|matches|results?)/i);
    if (m) return Number(m[1]);
    return null;
  });

  readonly statusClass = computed(() => {
    const s = this.call().status;
    if (s === 'running' || s === 'pending') return 'running';
    if (s === 'completed') return 'completed';
    if (s === 'failed') return this.view().shape === 'shell' ? 'nonzero' : 'failed';
    return 'other';
  });
  readonly statusLabel = computed(() => {
    switch (this.statusClass()) {
      case 'running':
        return this.call().status === 'pending' ? 'Pending' : 'Running';
      case 'completed':
        return 'Completed';
      case 'nonzero':
        return 'Exited non-zero';
      case 'failed':
        return 'Failed';
      default:
        return 'Stopped';
    }
  });

  /** The output under Input/Output: as sent when Raw is on, else without its CLI envelope. */
  readonly rawOutput = computed(() => {
    const out = this.call().output ?? '';
    return stripTerminal(this.raw() ? out : tidyOutput(out));
  });

  /** A diff's path without a move's "old → " prefix. */
  filePath(p: string): string {
    return p.split(' → ').pop() || p;
  }

  /** Opens an edit's file: a Write as the file it wrote, other edits as their change (SYR-YKPXR). */
  openEdit(p: string): void {
    const call = this.call();
    this.viewer.open({ source: this.host?.source() ?? null, path: this.filePath(p), mode: isWriteCall(call) ? 'file' : 'diff', call: viewerCall(call) });
  }

  openRead(p: string): void {
    const call = this.call();
    const offset = Number(/"offset"\s*:\s*(\d+)/.exec(call.input ?? '')?.[1] ?? 0);
    this.viewer.open({ source: this.host?.source() ?? null, path: p, mode: 'file', call: viewerCall(call), line: offset > 1 ? offset : undefined });
  }

  spansOf(text: string): AnsiSpan[] {
    return ansiSpans(text);
  }

  shownLines(f: FileDiff): DiffLine[] {
    return this.showAll() || f.lines.length <= DIFF_LINES_SHOWN ? f.lines : f.lines.slice(0, DIFF_LINES_SHOWN);
  }

  safeUrl(u: string): boolean {
    return SAFE_URL.test(u);
  }

  clean(s: string): string {
    return stripTerminal(s);
  }

  pretty(raw: string): string {
    try {
      return JSON.stringify(JSON.parse(raw), null, 2);
    } catch {
      return raw;
    }
  }
}
