import { NgTemplateOutlet } from '@angular/common';
import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  ElementRef,
  afterRenderEffect,
  computed,
  effect,
  forwardRef,
  inject,
  input,
  output,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { AgentAccount, AgentTokenUsage, ChatStatus } from '../../../core/models/agent-chat.models';
import { QuestionView } from '../../../core/models/question.models';
import { ApiClientService } from '../../../core/services/api-client.service';
import type { ChatEventMatch } from '../../../core/services/chat-protocol';
import type { ChatPaging, TranscriptPager } from '../../../core/state/agent-chat.store';
import { stripTerminal } from '../../../core/state/agent-text';
import { ElicitationItem, ErrorItem, TranscriptItem, UserItem } from '../../../core/state/chat-transcript';
import { hasMarkdownTable } from '../composer/paste-utils';
import { ChatActivityPreferenceService } from '../../../core/services/chat-activity-preference.service';
import { TurnBlock, groupTurns, isFoldable, turnMarkdown } from '../../../core/state/chat-turns';
import { QuestionsStore } from '../../../core/state/questions.store';
import { copyMarkdown } from '../../../shared/copy-markdown';
import { ToastService } from '../../../shared/toast/toast.service';
import { isApplePlatform, shortcutLabel } from '../../../layout/hotkey.service';
import {
  DEFAULT_EVENT_PX,
  ScrollState,
  anchoredScrollTop,
  measureEventPx,
  scrollNeed,
  seekLandingTop,
  seekTarget,
  viewportFocus,
  viewportInSpacer,
  windowGeometry,
} from '../../../core/state/chat-window';
import type { TranscriptSource } from '../../../core/models/file-view.models';
import { TRANSCRIPT_HOST } from '../../../shared/file-viewer/transcript-source';
import { IconComponent } from '../../../shared/icon.component';
import { MarkdownViewComponent } from '../../../shared/markdown-view.component';
import { SyMotionReadyDirective } from '../../../shared/motion/motion-ready.directive';
import { TooltipDirective } from '../../../shared/tooltip.directive';
import { ChatImagesComponent } from './chat-images.component';
import { ElicitationAnswer, ElicitationCardComponent } from './elicitation-card.component';
import { ErrorCardComponent } from './error-card.component';
import { ToolCallCardComponent } from './tool-call-card.component';
import { TurnActivityComponent } from './turn-activity.component';
import { TurnTraceDrawerComponent } from './turn-trace-drawer.component';

/** Distance from the bottom (px) past which scrolling up unsticks from the feed (SYR-CMCX9). */
export const UNSTICK_THRESHOLD_PX = 28;
/** Distance from the bottom (px) that still counts as "following" the conversation. */
export const STICK_THRESHOLD_PX = 64;
/** Distance from the bottom (px) within which a settled downward scroll snaps to the bottom (SYR-CMCX9). */
export const SNAP_THRESHOLD_PX = 96;
/** Quiet time (ms) after scrolling stops before snapping to the bottom (SYR-CMCX9). */
export const SNAP_SETTLE_MS = 120;
/** Distance from the bottom (px) treated as already pinned with no snap animation needed. */
const BOTTOM_EPSILON_PX = 2;
/** A fetch slower than this shows placeholder rows where its events will go. */
export const LATE_FETCH_MS = 150;
/** Quiet time (ms) during a thumb drag before the dragged-to range is fetched. */
const SEEK_DEBOUNCE_MS = 60;
/** How long (ms) an explicit user scroll gesture keeps unsticking armed (covers trackpad/touch momentum). */
export const USER_SCROLL_INTENT_MS = 600;

const UNPAGED: ChatPaging = { before: 0, after: 0, resident: 0, loading: null };

import { formatTokens } from '../../../shared/token-format';
export { formatTokens };

export function usageLine(u: AgentTokenUsage | undefined): string {
  if (!u) return '';
  const parts = [`${formatTokens(u.input_tokens)} in`, `${formatTokens(u.output_tokens)} out`];
  if (u.cache_read_tokens) parts.push(`${formatTokens(u.cache_read_tokens)} cached`);
  if (u.cost_usd) parts.push(`$${u.cost_usd < 0.01 ? u.cost_usd.toFixed(3) : u.cost_usd.toFixed(2)}`);
  return parts.join(' · ');
}

/**
 * The conversation: user bubbles, streaming assistant text, collapsible thinking, tool
 * cards, plans, usage, error cards, and pending elicitations at the bottom. Follows new
 * output unless the user scrolled up, then offers "Jump to latest".
 *
 * With a pager (agent chats, SYR-HXACJ) only a window of the history is rendered:
 * spacers sized from measured event heights stand in for the paged-out events above and
 * below, so the scrollbar spans the whole conversation. Pages are fetched a few screens
 * before the viewport reaches them, a drag far into a spacer fetches that range directly,
 * and the item under the viewport top stays put when pages load or are evicted.
 */
@Component({
  selector: 'sy-chat-transcript',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ChatImagesComponent, IconComponent, MarkdownViewComponent, ToolCallCardComponent, TurnActivityComponent, TurnTraceDrawerComponent, ElicitationCardComponent, ErrorCardComponent, NgTemplateOutlet, SyMotionReadyDirective, TooltipDirective],
  // Cards and file links below find the session through this (SYR-AGZBX).
  providers: [{ provide: TRANSCRIPT_HOST, useExisting: forwardRef(() => ChatTranscriptComponent) }],
  host: {
    class: 'flex relative min-h-0 group/transcript',
    '[attr.data-resident-events]': 'paging().resident',
    '[attr.data-paged-before]': 'paging().before',
    '[attr.data-paged-after]': 'paging().after',
    '(keydown)': 'onHostKey($event)',
  },
  styles: `
    .sy-transcript-scroller {
      scrollbar-gutter: stable both-edges;
    }
    /* Each turn is one unit: a hairline and room above every turn but the first. */
    .sy-turn-next {
      border-top: 1px solid var(--sy-hairline);
      padding-top: 1.25rem;
      margin-top: 0.5rem;
    }
    .sy-find-hit {
      background: rgba(217, 160, 67, 0.16);
      border-radius: var(--sy-radius-md);
      box-shadow: inset 2px 0 0 var(--sy-amber);
    }
    .sy-transcript-skeleton {
      background-image: repeating-linear-gradient(
        to bottom,
        var(--sy-surface-1) 0 14px,
        transparent 14px 26px,
        var(--sy-surface-1) 26px 40px,
        transparent 40px 72px
      );
      background-size: 70% 72px;
      background-repeat: repeat-y;
      opacity: 0.6;
    }
  `,
  template: `
    <div class="relative flex-1 min-w-0 h-full">
    <div
      #scroller
      class="sy-chat-scale sy-chat-gutter sy-transcript-scroller h-full overflow-y-auto overflow-x-hidden pt-6 pb-0 [overflow-anchor:none] outline-none"
      role="log"
      tabindex="0"
      aria-label="Conversation"
      aria-live="polite"
      aria-relevant="additions"
      [attr.aria-busy]="status() === 'working' || paging().loading !== null"
      (scroll)="onScroll()"
      (scrollend)="onScrollEnd()"
      (keydown)="onKey($event)"
    >
      <div #channel class="sy-chat-channel min-w-0" [class.pb-12]="paging().after === 0" data-testid="transcript-channel">
        <div
          aria-hidden="true"
          data-testid="transcript-spacer-top"
          [style.height.px]="geometry().topPx"
          [class.sy-transcript-skeleton]="late()"
        ></div>
        <div #content class="space-y-4" data-transcript-content syMotionReady [syMotionEnabled]="paging().after === 0 && paging().loading === null">
          @if (compactedAt() && paging().before === 0) {
            <p
              class="flex items-start gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12 leading-relaxed text-[var(--sy-text-muted)]"
              data-testid="transcript-compacted"
              role="note"
            >
              <app-icon name="info" [size]="16" />
              <span>{{ compactedText() }}</span>
            </p>
          }
          @for (t of turns(); track t.key) {
            <section
              class="sy-turn space-y-4"
              [class.sy-turn-next]="!$first"
              data-testid="turn"
              [attr.data-turn]="t.key"
              [attr.aria-label]="turnLabel(t)"
            >
              @if (t.prompt) {
                <ng-container *ngTemplateOutlet="item; context: { $implicit: t.prompt }" />
              }
              @if (hasActivity(t)) {
                <div class="sy-ti" [attr.data-key]="'work:' + t.key">
                  <sy-turn-activity
                    [turn]="t"
                    [active]="isActiveActivity(t)"
                    [subtitle]="isActiveActivity(t) ? subtitle() : ''"
                    [isThinking]="isActiveActivity(t) && isThinking()"
                    [expanded]="isTurnExpanded(t)"
                    [deduplicatePreview]="drawerOpen()"
                    (inspect)="onInspectTurn(t)"
                  />
                </div>
                @if (!inlineExpanded(t) && foldedToolImages(t).length) {
                  <div class="sy-ti" [attr.data-key]="'work-images:' + t.key">
                    <sy-chat-images [images]="foldedToolImages(t)" />
                  </div>
                }
              }
              @for (it of t.work; track it.key) {
                @if (!hasActivity(t) || !isFoldable(it) || inlineExpanded(t)) {
                  <ng-container *ngTemplateOutlet="item; context: { $implicit: it }" />
                }
              }
              @if (t.answer) {
                <ng-container *ngTemplateOutlet="item; context: { $implicit: t.answer }" />
              }
              @for (it of t.after; track it.key) {
                <ng-container *ngTemplateOutlet="item; context: { $implicit: it }" />
              }
              @if (t.done) {
                <div
                  class="sy-ti flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]"
                  animate.enter="sy-fade-enter"
                  [attr.data-key]="t.end?.key ?? 'foot:' + t.key"
                  data-testid="turn-end"
                >
                  @if (t.end; as e) {
                    @if (questionTurnKeys().has(t.key)) {
                      @if (openProseQuestion(); as pq) {
                        <button
                          type="button"
                          class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-amber-soft)] ring-1 ring-inset ring-[var(--sy-amber-border)] px-2 py-0.5 font-medium text-[var(--sy-amber-fg)] hover:bg-[var(--sy-amber-soft-hover)] hover:text-[var(--sy-amber-fg-hover)] cursor-pointer sy-focusable"
                          data-testid="replied-question"
                          (click)="questions.open(pq.id)"
                        >
                          <app-icon name="question" [size]="14" />
                          Replied with a question
                        </button>
                      } @else {
                        <span class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-amber-soft)] ring-1 ring-inset ring-[var(--sy-amber-border)] px-2 py-0.5 font-medium text-[var(--sy-amber-fg)]" data-testid="replied-question">
                          <app-icon name="question" [size]="14" />
                          Replied with a question
                        </span>
                      }
                    }
                    @if (e.stopReason === 'cancelled') {
                      <span>Stopped</span>
                    } @else if (e.stopReason === 'max_tokens') {
                      <span>Stopped at the output limit</span>
                    } @else if (e.stopReason === 'refusal') {
                      <span>The agent declined</span>
                    } @else if (e.stopReason === 'error') {
                      <span>Ended with an error</span>
                    }
                    @if (e.usage) {
                      <span class="font-mono-ide" data-testid="usage">{{ usage(e.usage) }}</span>
                    }
                  }
                  @if (turnTime(t); as tt) {
                    <time class="tabular-nums" [attr.datetime]="t.endedAt" [title]="tt.full">{{ tt.text }}</time>
                  }
                  @if (copyable(t)) {
                    <button
                      type="button"
                      class="ml-auto inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text-secondary)] cursor-pointer sy-focusable"
                      data-testid="turn-copy"
                      [attr.aria-label]="copiedTurn() === t.key ? 'Answer copied' : 'Copy this answer as markdown'"
                      title="Copy this answer (markdown)"
                      (click)="copyTurn(t)"
                    >
                      <app-icon [name]="copiedTurn() === t.key ? 'check' : 'copy'" [size]="14" />
                      <span aria-live="polite">{{ copiedTurn() === t.key ? 'Copied' : 'Copy' }}</span>
                    </button>
                  }
                </div>
              }
            </section>
          }

          <ng-template #item let-it>
            <div
              class="sy-ti sy-row"
              animate.enter="sy-row-enter"
              animate.leave="sy-row-leave"
              [attr.data-key]="it.key"
              [class.sy-find-hit]="isActiveMatch(it)"
              [attr.data-find-hit]="isActiveMatch(it) ? 'true' : null"
            >
              @switch (it.type) {
                @case ('user') {
                  <div class="flex justify-end">
                    <div
                      class="max-w-[85%] rounded-[18px] rounded-br-[6px] bg-[#25272d] px-4 py-2.5 fs-13.5 leading-relaxed text-[#f4f4f5]"
                      [class.opacity-70]="it.pending"
                      data-testid="user-bubble"
                    >
                      @if (it.text) {
                        @if (hasTable(it.text)) {
                          <app-markdown-view [content]="it.text" data-testid="user-markdown" />
                        } @else {
                          <div class="whitespace-pre-wrap break-words">{{ it.text }}</div>
                        }
                      }
                      @if (it.images?.length) {
                        <div [class.pt-2]="!!it.text" data-testid="user-images">
                          <sy-chat-images [images]="it.images!" />
                        </div>
                      }
                      @if (nonImageFiles(it).length) {
                        <div class="flex flex-wrap gap-1.5 pt-1.5">
                          @for (f of nonImageFiles(it); track f) {
                            <span class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-card)] px-2 py-0.5 fs-11 font-mono-ide text-[var(--sy-text)]">
                              <app-icon name="paperclip" [size]="14" />
                              <span class="max-w-[200px] truncate" [syTooltip]="f" [syTooltipWrap]="true">{{ basename(f) }}</span>
                            </span>
                          }
                        </div>
                      }
                    </div>
                  </div>
                }
                @case ('assistant') {
                  <div
                    class="fs-13.5 leading-relaxed"
                    [class.pl-3]="questionAnswerKeys().has(it.key)"
                    [class.border-l-2]="questionAnswerKeys().has(it.key)"
                    [class.border-[var(--sy-amber)]]="questionAnswerKeys().has(it.key)"
                    data-testid="assistant-message"
                    [attr.data-streaming]="it.streaming"
                  >
                    @if (it.text) {
                      <app-markdown-view [content]="it.text" [streaming]="!!it.streaming" />
                    }
                    @if (it.images?.length) {
                      <div [class.mt-2]="!!it.text">
                        <sy-chat-images [images]="it.images!" />
                      </div>
                    }
                    @if (it.streaming) {
                      <span class="inline-block h-3.5 w-1.5 translate-y-0.5 rounded-sm bg-[var(--sy-green)] sy-pulse" aria-hidden="true"></span>
                    }
                  </div>
                }
                @case ('thought') {
                  <div class="fs-12">
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm -ml-2 gap-1.5 text-[var(--sy-text-muted)]"
                      [attr.aria-expanded]="openThoughts().has(it.key)"
                      (click)="toggleThought(it.key)"
                    >
                      @if (it.streaming) {
                        <span class="sy-thinking-brain" data-testid="thinking-brain">
                          <app-icon name="brain" [size]="16" />
                        </span>
                      } @else {
                        <app-icon name="brain" [size]="16" />
                      }
                      {{ it.streaming ? 'Thinking…' : 'Thought' }}
                      <span class="transition-transform" [class.rotate-90]="openThoughts().has(it.key)"><app-icon name="chevron-right" [size]="13" /></span>
                    </button>
                    @if (openThoughts().has(it.key)) {
                      <div class="mt-1 border-l-2 border-[var(--sy-hairline)] pl-3 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)] whitespace-pre-wrap break-words">{{ plain(it.text) }}</div>
                    }
                  </div>
                }
                @case ('tool') {
                  <sy-tool-call-card [call]="it.call" [children]="it.children ?? []" />
                }
                @case ('plan') {
                  <div class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] px-3.5 py-3" data-testid="plan">
                    <div class="mb-2 flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">
                      <app-icon name="list-todo" [size]="16" />
                      Plan
                    </div>
                    <ul class="space-y-1.5">
                      @for (p of it.items; track $index) {
                        <li class="flex items-start gap-2 fs-12.5">
                          <span class="mt-0.5 shrink-0">
                            @switch (p.status) {
                              @case ('completed') {
                                <span class="text-[var(--sy-green)]" role="img" aria-label="Done"><app-icon name="check-circle" [size]="16" /></span>
                              }
                              @case ('in_progress') {
                                <span class="sy-spinner text-[var(--sy-blue)] mt-0.5" style="width: 11px; height: 11px" role="img" aria-label="In progress"></span>
                              }
                              @default {
                                <span class="mt-[3px] block h-2.5 w-2.5 rounded-full border border-[var(--sy-text-muted)]" role="img" aria-label="To do"></span>
                              }
                            }
                          </span>
                          <span class="min-w-0 break-words" [class.text-[var(--sy-text-muted)]]="p.status === 'completed'" [class.line-through]="p.status === 'completed'">{{ p.text }}</span>
                        </li>
                      }
                    </ul>
                  </div>
                }
                @case ('elicitation') {
                  <sy-elicitation-card
                    [item]="it"
                    (answer)="answer.emit($event)"
                  />
                }
                @case ('error') {
                  <sy-error-card
                    [error]="it.error"
                    [agent]="agent()"
                    [accountLabel]="accountLabel()"
                    [accountId]="accountId()"
                    [alternatives]="alternatives()"
                    (retry)="retry.emit()"
                    (switchAccount)="switchAccount.emit($event)"
                    (keepWaiting)="keepWaiting.emit(it.key)"
                    (stop)="stop.emit()"
                  />
                }
                @case ('notice') {
                  <div class="flex min-w-0 items-start gap-1.5 fs-11.5 text-[var(--sy-text-muted)]" role="note" data-testid="chat-notice">
                    <app-icon name="info" [size]="16" class="mt-[2px] shrink-0" />
                    <span class="min-w-0 break-words">{{ it.text }}</span>
                  </div>
                }
              }
            </div>
          </ng-template>

          <!-- While the live tail is paged out below, its status and cards wait there. -->
          @if (paging().after === 0 && status() === 'working' && !hasStreaming() && !hasActiveTurnActivity()) {
            <div class="flex items-center gap-2 min-w-0 fs-12 text-[var(--sy-text-muted)]" animate.enter="sy-fade-enter" animate.leave="sy-fade-leave" data-testid="working-indicator">
              @if (isThinking()) {
                <span class="sy-thinking-brain" data-testid="thinking-brain">
                  <app-icon name="brain" [size]="16" />
                </span>
              } @else if (subtitle() === 'Waiting on sub-agents') {
                <span class="sy-spinner" style="width: 10px; height: 10px"></span>
              } @else {
                <span class="sy-working-wrench" data-testid="working-wrench">
                  <app-icon name="wrench" [size]="15" />
                </span>
              }
              <span class="min-w-0 truncate" [syTooltip]="subtitle() || 'Working…'" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">{{ subtitle() || 'Working…' }}</span>
            </div>
          } @else if (paging().after === 0 && status() === 'starting') {
            <div class="flex items-center gap-2 min-w-0 fs-12 text-[var(--sy-text-muted)]" animate.enter="sy-fade-enter" animate.leave="sy-fade-leave" data-testid="starting-indicator">
              <span class="sy-spinner" style="width: 10px; height: 10px"></span>
              <span class="min-w-0 truncate" [syTooltip]="'Starting ' + (accountLabel() || agent() || 'the agent') + '…'" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">Starting {{ accountLabel() || agent() || 'the agent' }}…</span>
            </div>
          }

          @if (paging().after === 0) {
            @for (el of pendingCards(); track el.key) {
              <div class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave">
                <div class="sy-row-inner">
                  <sy-elicitation-card
                    [item]="el"
                    (answer)="answer.emit($event)"
                  />
                </div>
              </div>
            }
          }
        </div>
        <div
          aria-hidden="true"
          data-testid="transcript-spacer-bottom"
          [style.height.px]="geometry().bottomPx"
          [class.sy-transcript-skeleton]="late()"
        ></div>
      </div>
    </div>

    @if (items().length || paging().before || findOpen()) {
      <div
        class="absolute top-2 right-3 z-20 flex items-center gap-1 opacity-60 transition-opacity group-hover/transcript:opacity-100 focus-within:opacity-100"
        [class.opacity-100]="findOpen()"
        role="toolbar"
        aria-label="Conversation"
      >
        @if (findOpen()) {
          <div
            class="flex items-center gap-1 rounded-md border border-[var(--sy-hairline)] bg-[var(--sy-surface-2)] px-2 py-0.5 shadow-[var(--sy-shadow-popover)]"
            data-testid="chat-find-bar"
            role="search"
            aria-label="Find in conversation"
          >
            <input
              #findInput
              type="text"
              class="w-44 bg-transparent fs-12 text-[var(--sy-text)] outline-none placeholder:text-[var(--sy-text-muted)]"
              placeholder="Find in conversation"
              data-testid="chat-find-input"
              [value]="findQuery()"
              (input)="onFindInput($any($event.target).value)"
              (keydown)="onFindKey($event)"
            />
            <span
              class="fs-11 font-mono-ide tabular-nums text-[var(--sy-text-muted)] min-w-9 text-right"
              data-testid="chat-find-count"
              aria-live="polite"
            >{{ findLabel() }}</span>
            <button
              type="button"
              class="rounded px-1.5 py-0.5 fs-10 font-medium transition-colors cursor-pointer sy-focusable"
              [class.bg-[var(--sy-amber-soft)]]="findIncludeTools()"
              [class.text-[var(--sy-amber)]]="findIncludeTools()"
              [class.text-[var(--sy-text-muted)]]="!findIncludeTools()"
              [class.hover:bg-[var(--sy-raised)]]="!findIncludeTools()"
              data-testid="chat-find-tools"
              [attr.aria-pressed]="findIncludeTools()"
              title="Include tool calls and output"
              (click)="toggleFindTools()"
            >
              Tools
            </button>
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm"
              data-testid="chat-find-prev"
              aria-label="Previous match"
              title="Previous match (Enter)"
              [disabled]="!findMatches().length"
              (click)="stepFind(-1)"
            >
              <app-icon name="chevron-down" [size]="13" class="rotate-180" />
            </button>
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm"
              data-testid="chat-find-next"
              aria-label="Next match"
              title="Next match (Shift+Enter)"
              [disabled]="!findMatches().length"
              (click)="stepFind(1)"
            >
              <app-icon name="chevron-down" [size]="13" />
            </button>
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm"
              data-testid="chat-find-close"
              aria-label="Close find"
              title="Close find"
              (click)="closeFind()"
            >
              <app-icon name="x" [size]="14" />
            </button>
          </div>
        }
        @if (!atTop()) {
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]"
            data-testid="jump-start"
            aria-label="Jump to the first message"
            title="Jump to the first message (Home)"
            (click)="jumpToStart()"
          >
            <app-icon name="arrow-up" [size]="16" />
          </button>
        }
        @if (latestActivityTurn()) {
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]"
            [class.text-[var(--sy-blue)]]="drawerOpen()"
            data-testid="trace-drawer-toggle"
            [attr.aria-pressed]="drawerOpen()"
            [attr.aria-label]="drawerOpen() ? 'Close work trace drawer' : 'Open work trace drawer'"
            [title]="drawerOpen() ? 'Close work trace drawer' : 'Open work trace drawer'"
            (click)="toggleTraceDrawer()"
          >
            <app-icon [name]="drawerOpen() ? 'sidebar-right-on' : 'sidebar-right'" [size]="16" />
          </button>
        }
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]"
          data-testid="chat-find-open"
          aria-label="Find in conversation"
          [title]="'Find in conversation (' + findShortcut + ')'"
          (click)="openFind()"
        >
          <app-icon name="search" [size]="16" />
        </button>
        @if (source()) {
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]"
            data-testid="save-session"
            [attr.aria-label]="saved() ? 'Session saved' : 'Save session'"
            [title]="saving() ? 'Saving…' : saved() ? 'Saved' : 'Save session to ~/.syre/sessions'"
            [disabled]="saving()"
            (click)="saveSession()"
          >
            <app-icon [name]="saved() ? 'check' : 'save'" [size]="16" />
          </button>
        }
      </div>
    }

    @if (!stuck()) {
      <button
        type="button"
        class="absolute bottom-3 left-1/2 -translate-x-1/2 sy-btn sy-btn-sm bg-[var(--sy-surface-3)] text-[var(--sy-text)] shadow-[var(--sy-shadow-popover)] rounded-full"
        data-testid="jump-latest"
        (click)="jumpToLatest()"
      >
        <app-icon name="arrow-down" [size]="16" />
        Jump to latest
      </button>
    }
    </div>

    @if (drawerTurn(); as dt) {
      @if (!wideForDrawer()) {
        <div
          class="absolute inset-0 z-20 bg-black/30"
          aria-hidden="true"
          data-testid="trace-drawer-backdrop"
          (click)="closeTraceDrawer()"
        ></div>
      }
      <sy-turn-trace-drawer
        [turn]="dt"
        [active]="isActiveActivity(dt)"
        [subtitle]="isActiveActivity(dt) ? subtitle() : ''"
        [isThinking]="isActiveActivity(dt) && isThinking()"
        [overlay]="!wideForDrawer()"
        (close)="closeTraceDrawer()"
      />
    }
  `,
})
export class ChatTranscriptComponent {
  readonly findShortcut = shortcutLabel('f', false, isApplePlatform());
  /** The chat or observed session this is, for paths and file viewers (SYR-AGZBX); null in the gallery. */
  readonly source = input<TranscriptSource | null>(null);
  readonly items = input<TranscriptItem[]>([]);
  readonly status = input<ChatStatus>('idle');
  readonly subtitle = input('');
  readonly thinking = input(false);
  readonly isThinking = computed(() => this.thinking() || this.subtitle() === 'Thinking…');
  readonly agent = input('');
  readonly accountLabel = input('');
  readonly accountId = input('');
  readonly alternatives = input<AgentAccount[]>([]);
  /** Retention markers of the chat (SYR-CSCWP): when detailed events were compacted and
   *  the age cutoff used. The transcript itself is kept. */
  readonly compactedAt = input<string | null | undefined>(null);
  readonly compactedBefore = input<string | null | undefined>(null);

  /** Pages the history in and out (agent chats); without one every item is rendered. */
  readonly pager = input<TranscriptPager | null>(null);

  readonly compactedText = computed(() => compactedNote(this.compactedAt(), this.compactedBefore()));
  readonly paging = computed(() => this.pager()?.state() ?? UNPAGED);
  /** Measured pixels per event, for sizing the spacers. */
  readonly eventPx = signal(DEFAULT_EVENT_PX);
  readonly geometry = computed(() => windowGeometry(this.paging().before, this.paging().after, this.eventPx()));
  /** A fetch is taking long enough to show placeholder rows. */
  readonly late = signal(false);
  private readonly api = inject(ApiClientService);
  private readonly toast = inject(ToastService);
  private readonly hostEl = inject(ElementRef<HTMLElement>);
  readonly activityPrefs = inject(ChatActivityPreferenceService);
  readonly questions = inject(QuestionsStore);

  /** Measured host width (px) to decide whether the Trace Drawer docks beside the chat or overlays. */
  readonly hostWidth = signal(0);
  readonly wideForDrawer = computed(() => this.hostWidth() >= 820);
  /** Explicit turn key opened in the Trace Drawer (null = closed unless pinned on wide desktop). */
  readonly drawerTurnKey = signal<string | null>(null);
  /** True when the user closed a pinned drawer in this view without clearing their preference. */
  private readonly drawerDismissed = signal(false);

  readonly atTop = signal(true);
  readonly saved = signal(false);
  readonly saving = signal(false);

  // Whole-conversation find bar (SYR-FHWRV).
  readonly findOpen = signal(false);
  readonly findQuery = signal('');
  readonly findLabel = signal('');
  readonly findIncludeTools = signal(false);
  readonly findMatches = signal<Array<ChatEventMatch & { key?: string }>>([]);
  readonly activeMatch = signal<{ seq: number; key?: string } | null>(null);
  private readonly findNavTick = signal(0);
  private findSearched = '';
  private findSearchedTools = false;
  private findTotal = 0;
  private findIndex = -1;
  private findReqGen = 0;
  private findNavGen = 0;
  private pendingMatch: { seq: number; key?: string } | null = null;

  readonly answer = output<ElicitationAnswer>();
  readonly retry = output<void>();
  readonly switchAccount = output<AgentAccount>();
  readonly keepWaiting = output<string>();
  readonly stop = output<void>();

  readonly stuck = signal(true);
  readonly openThoughts = signal<Set<string>>(new Set());

  private readonly scrollerRef = viewChild<ElementRef<HTMLElement>>('scroller');
  private readonly channelRef = viewChild<ElementRef<HTMLElement>>('channel');
  private readonly contentRef = viewChild<ElementRef<HTMLElement>>('content');
  private readonly findInputRef = viewChild<ElementRef<HTMLInputElement>>('findInput');
  private readonly scrollBottomTick = signal(0);
  private scroller(): HTMLElement | null {
    return this.scrollerRef()?.nativeElement ?? null;
  }

  /** The item at the viewport top and its offset from it, kept while the window moves. */
  private anchor: { key: string; offset: number } | null = null;
  /** Where to scroll once a jump's page has rendered. */
  private pendingScroll: 'top' | 'bottom' | null = null;
  private lastTop = 0;
  private lastTime = 0;
  /** Scroll speed in px/ms (negative = up). */
  private velocity = 0;
  /** The next scroll event comes from our own scrollTop write, not the user. */
  private programmatic = false;
  /** The scrollTop our last programmatic write landed on, so a real user scroll is never swallowed. */
  private programmaticTop: number | null = null;
  /** True while a smooth snap-to-bottom animation is in flight (SYR-CMCX9). */
  private snapping = false;
  /** Timestamp (performance.now()) until which an upward user scroll gesture may unstick. */
  private userScrollUntil = 0;
  /** True while a touch finger is resting on the scroller (holds position steady while reading). */
  private touchActive = false;
  /** True when the active touch hold was started via TouchEvents (so pointercancel doesn't end it). */
  private touchFromTouchEvent = false;
  /** True when the active touch gesture dragged in the upward-scroll direction (finger moving down). */
  private touchScrolledUp = false;
  /** Last touch/pointer Y coordinate for detecting upward-scroll touch drags. */
  private lastTouchY: number | null = null;
  /** True while a desktop pointer is dragging the native scrollbar or middle-click autoscrolling. */
  private scrollbarDragActive = false;
  private seekTimer: ReturnType<typeof setTimeout> | null = null;
  /** The event a scrollbar seek went to, until its window has loaded and is in view. */
  private seekLanding: number | null = null;
  private snapTimer: ReturnType<typeof setTimeout> | null = null;
  private snapEndTimer: ReturnType<typeof setTimeout> | null = null;
  private followUpRaf: number | null = null;

  /** Pending elicitations render at the bottom; everything else in order. */
  readonly pendingCards = computed(() =>
    this.items().filter((i): i is ElicitationItem => i.type === 'elicitation' && (i.state === 'pending' || i.state === 'answering')),
  );
  /** Items that render in the flow (pending elicitations and dismissed errors don't). */
  readonly flowItems = computed(() =>
    this.items().filter((i) => {
      if (i.type === 'elicitation') return !(i.state === 'pending' || i.state === 'answering');
      if (i.type === 'error') return !i.dismissed;
      return true;
    }),
  );
  /** The flow as turns: prompt, work, answer, and a footer once done (SYR-DCY8M). */
  readonly turns = computed(() => groupTurns(this.flowItems()));
  /** Turns whose work is expanded inline (narrow viewports or Find-in-conversation matches). */
  readonly inlineExpand = signal<Map<string, boolean>>(new Map());
  readonly copiedTurn = signal<string | null>(null);
  readonly isFoldable = isFoldable;

  /** Latest turn in the transcript that has recorded work activity (tools, thoughts, or plans). */
  readonly latestActivityTurn = computed<TurnBlock | null>(() => {
    const list = this.turns();
    for (let i = list.length - 1; i >= 0; i--) {
      if (this.hasActivity(list[i])) return list[i];
    }
    return null;
  });

  /** The turn currently shown in the Trace Inspector Drawer (explicit selection, or pinned auto-follow on wide desktop). */
  readonly drawerTurn = computed<TurnBlock | null>(() => {
    const list = this.turns();
    const explicit = this.drawerTurnKey();
    if (explicit) {
      return list.find((t) => t.key === explicit && this.hasActivity(t)) ?? this.latestActivityTurn();
    }
    if (this.wideForDrawer() && this.activityPrefs.tracePinned() && !this.drawerDismissed()) {
      return this.latestActivityTurn();
    }
    return null;
  });

  readonly drawerOpen = computed(() => this.drawerTurn() !== null);

  /** True when the latest running turn already renders an active TurnActivityComponent (avoids redundant footer spinner). */
  readonly hasActiveTurnActivity = computed(() => {
    const last = this.turns().at(-1);
    return !!last && this.hasActivity(last) && this.isActiveActivity(last);
  });
  /** Open hub-detected prose question for this chat, if any (SYR-EN0RH). */
  readonly openProseQuestion = computed<QuestionView | null>(() => {
    const src = this.source();
    if (!src || src.scope !== 'chats') return null;
    return this.questions.pending().find((q) => q.chat_id === src.id && q.source === 'prose') ?? null;
  });
  /**
   * Turns highlighted in amber as "Replied with a question" (SYR-EN0RH).
   * For hub-backed chats, driven strictly by the hub's open prose question so the
   * transcript never contradicts an empty Decisions rail and clears once answered or
   * dismissed. Offline/gallery previews (source === null) fall back to the latest turn.
   */
  readonly questionTurnKeys = computed<Set<string>>(() => {
    const src = this.source();
    const list = this.turns();
    if (src?.scope === 'chats') {
      const q = this.openProseQuestion();
      if (!q) return new Set();
      if (q.turn_id) {
        const match = list.find((t) => t.done && (t.end?.turnId === q.turn_id || t.answer?.turnId === q.turn_id));
        if (match) return new Set([match.key]);
      }
      for (let i = list.length - 1; i >= 0; i--) {
        if (list[i].done) return new Set([list[i].key]);
      }
      return new Set();
    }
    if (!src) {
      for (let i = list.length - 1; i >= 0; i--) {
        if (list[i].done) return list[i].end?.repliedWithQuestion ? new Set([list[i].key]) : new Set();
      }
    }
    return new Set();
  });
  readonly questionAnswerKeys = computed<Set<string>>(() => {
    const keys = this.questionTurnKeys();
    if (keys.size === 0) return new Set();
    const out = new Set<string>();
    for (const t of this.turns()) {
      if (keys.has(t.key) && t.answer) out.add(t.answer.key);
    }
    return out;
  });
  /**
   * True while the latest (active) turn is actively streaming assistant prose (live cursor)
   * or a thought block (animated brain "Thinking…"), so the footer working indicator never
   * stacks redundantly below them. Scoped to the latest turn so a newly submitted prompt
   * always shows the working indicator immediately.
   */
  readonly hasStreaming = computed(() => {
    const last = this.turns().at(-1);
    if (!last || last.done) return false;
    const items = [...last.work, ...(last.answer ? [last.answer] : []), ...last.after];
    return items.some((i) => (i.type === 'assistant' || i.type === 'thought') && i.streaming);
  });

  /** Key of the latest optimistic (pending) user prompt, used to snap to bottom on submit. */
  private readonly latestPendingPromptKey = computed(() => {
    const list = this.items();
    for (let i = list.length - 1; i >= 0; i--) {
      const it = list[i];
      if (it.type === 'user' && it.pending) return it.key;
    }
    return null;
  });

  constructor() {
    // After each render: follow new content while the user is at the bottom, otherwise
    // keep the anchored item in place; re-measure, and fetch what the viewport nears.
    afterRenderEffect(() => {
      this.items();
      this.status();
      this.paging();
      this.geometry();
      this.findNavTick();
      this.scrollBottomTick();
      this.inlineExpand();
      this.drawerTurnKey();
      this.activityPrefs.mode();
      this.activityPrefs.tracePinned();
      this.openThoughts();
      untracked(() => this.afterUpdate());
    });
    // Track transcript container width so the Trace Drawer docks on wide screens and overlays on narrow ones.
    effect((onCleanup) => {
      const host = this.hostEl.nativeElement;
      const syncWidth = () => this.hostWidth.set(host.clientWidth);
      syncWidth();
      const ro = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(syncWidth) : null;
      ro?.observe(host);
      onCleanup(() => ro?.disconnect());
    });
    // Keep pinned to the bottom across post-render size changes: streaming rAF reveal,
    // row enter animations, image loads, and composer/container resizes (SYR-BBYVC).
    effect((onCleanup) => {
      const scroller = this.scrollerRef()?.nativeElement;
      const channel = this.channelRef()?.nativeElement;
      const content = this.contentRef()?.nativeElement;
      if (!scroller || !content) return;
      const onLayout = () => this.keepPinnedToBottom();
      const ro = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(onLayout) : null;
      if (ro) {
        ro.observe(content);
        if (channel) ro.observe(channel);
        ro.observe(scroller);
      }
      content.addEventListener('load', onLayout, true);
      content.addEventListener('animationend', onLayout);

      const onWheel = (ev: WheelEvent) => {
        if (ev.deltaY < 0) this.armUserScrollIntent();
      };
      const onPointerDown = (ev: PointerEvent) => {
        if (ev.pointerType === 'touch') {
          if (!this.touchFromTouchEvent) this.beginTouchHold(ev.clientY, false);
          return;
        }
        if (ev.target === scroller || ev.button === 1) {
          this.scrollbarDragActive = true;
          this.armUserScrollIntent();
        }
      };
      const onPointerMove = (ev: PointerEvent) => {
        if (ev.pointerType === 'touch' && this.touchActive && !this.touchFromTouchEvent) {
          this.updateTouchMove(ev.clientY);
        }
      };
      const onMouseDown = (ev: MouseEvent) => {
        if (this.touchActive) return;
        if (ev.target === scroller || ev.button === 1) {
          this.scrollbarDragActive = true;
          this.armUserScrollIntent();
        }
      };
      const onTouchStart = (ev: TouchEvent) => {
        this.beginTouchHold(ev.touches[0]?.clientY ?? null, true);
      };
      const onTouchMove = (ev: TouchEvent) => {
        const y = ev.touches[0]?.clientY ?? null;
        if (y !== null) this.updateTouchMove(y);
      };
      const onPointerUp = (ev: PointerEvent) => {
        if (ev.pointerType === 'touch') {
          if (!this.touchFromTouchEvent) this.endTouchHold();
          return;
        }
        this.endScrollbarDrag();
      };
      const onPointerCancel = (ev: PointerEvent) => {
        // On mobile, pointercancel fires when native touch scrolling takes over (finger is still
        // down), so never end a touch hold on pointercancel; wait for touchend/touchcancel.
        if (ev.pointerType === 'touch') return;
        this.endScrollbarDrag();
      };
      const onMouseUp = () => this.endScrollbarDrag();
      const onTouchEnd = () => this.endTouchHold();
      const onWindowBlur = () => {
        this.endScrollbarDrag();
        this.endTouchHold();
      };

      scroller.addEventListener('wheel', onWheel, { passive: true });
      scroller.addEventListener('pointerdown', onPointerDown, { passive: true });
      scroller.addEventListener('pointermove', onPointerMove, { passive: true });
      scroller.addEventListener('mousedown', onMouseDown, { passive: true });
      scroller.addEventListener('touchstart', onTouchStart, { passive: true });
      scroller.addEventListener('touchmove', onTouchMove, { passive: true });
      window.addEventListener('pointerup', onPointerUp, { passive: true });
      window.addEventListener('pointercancel', onPointerCancel, { passive: true });
      window.addEventListener('mouseup', onMouseUp, { passive: true });
      window.addEventListener('touchend', onTouchEnd, { passive: true });
      window.addEventListener('touchcancel', onTouchEnd, { passive: true });
      window.addEventListener('blur', onWindowBlur);

      onCleanup(() => {
        ro?.disconnect();
        content.removeEventListener('load', onLayout, true);
        content.removeEventListener('animationend', onLayout);
        scroller.removeEventListener('wheel', onWheel);
        scroller.removeEventListener('pointerdown', onPointerDown);
        scroller.removeEventListener('pointermove', onPointerMove);
        scroller.removeEventListener('mousedown', onMouseDown);
        scroller.removeEventListener('touchstart', onTouchStart);
        scroller.removeEventListener('touchmove', onTouchMove);
        window.removeEventListener('pointerup', onPointerUp);
        window.removeEventListener('pointercancel', onPointerCancel);
        window.removeEventListener('mouseup', onMouseUp);
        window.removeEventListener('touchend', onTouchEnd);
        window.removeEventListener('touchcancel', onTouchEnd);
        window.removeEventListener('blur', onWindowBlur);
      });
    });
    // Reset find and follow state when switching to a different conversation (SYR-BBYVC).
    let seenPendingKey: string | null = null;
    effect(() => {
      this.source()?.id;
      this.pager();
      untracked(() => {
        this.resetFindState();
        this.inlineExpand.set(new Map());
        this.drawerTurnKey.set(null);
        this.drawerDismissed.set(false);
        this.cancelSnap();
        this.clearSnapping();
        this.clearSeekTimer();
        this.cancelFollowUpBottomScroll();
        this.pendingScroll = null;
        this.anchor = null;
        this.userScrollUntil = 0;
        this.touchActive = false;
        this.touchFromTouchEvent = false;
        this.touchScrolledUp = false;
        this.lastTouchY = null;
        this.scrollbarDragActive = false;
        seenPendingKey = this.latestPendingPromptKey();
        this.stuck.set(true);
      });
    });
    // Whenever a newly submitted optimistic prompt appears, snap to the very bottom and re-engage following.
    effect(() => {
      const key = this.latestPendingPromptKey();
      if (!key || key === seenPendingKey) {
        if (!key) seenPendingKey = null;
        return;
      }
      seenPendingKey = key;
      untracked(() => void this.jumpToLatest());
    });
    // Placeholders only for a fetch that is late.
    let lateTimer: ReturnType<typeof setTimeout> | null = null;
    effect(() => {
      const loading = this.paging().loading;
      untracked(() => {
        if (lateTimer) clearTimeout(lateTimer);
        lateTimer = null;
        if (!loading) this.late.set(false);
        else lateTimer = setTimeout(() => this.late.set(true), LATE_FETCH_MS);
      });
    });
    inject(DestroyRef).onDestroy(() => {
      if (lateTimer) clearTimeout(lateTimer);
      this.clearSeekTimer();
      this.cancelSnap();
      this.clearSnapping();
      this.cancelFollowUpBottomScroll();
    });
  }

  onScroll(): void {
    const el = this.scroller();
    if (!el) return;
    const now = performance.now();
    const dt = now - this.lastTime;
    const delta = el.scrollTop - this.lastTop;
    const wasProgrammatic = this.programmatic && this.programmaticTop !== null && Math.abs(el.scrollTop - this.programmaticTop) <= 1;
    if (wasProgrammatic || dt > 400) this.velocity = 0;
    else if (dt > 0) this.velocity = this.velocity * 0.6 + (delta / dt) * 0.4;
    this.programmatic = false;
    this.programmaticTop = null;
    this.lastTop = el.scrollTop;
    this.lastTime = now;
    if (!wasProgrammatic && !this.pendingScroll && !this.pendingMatch) {
      const distance = el.scrollHeight - el.scrollTop - el.clientHeight;
      const atLiveTail = this.paging().after === 0;
      const userIntent = this.hasUserScrollIntent();
      if (!atLiveTail) {
        this.cancelSnap();
        this.clearSnapping();
        this.cancelFollowUpBottomScroll();
        this.stuck.set(false);
      } else if (this.snapping) {
        if (delta < -1 && userIntent) {
          // User interrupted the smooth snap by scrolling upward.
          this.clearSnapping();
          this.armUserScrollIntent();
          if (distance > UNSTICK_THRESHOLD_PX) {
            this.cancelFollowUpBottomScroll();
            this.stuck.set(false);
          }
        } else if (distance <= BOTTOM_EPSILON_PX) {
          this.clearSnapping();
          this.stuck.set(true);
        }
      } else if (delta < 0) {
        if (userIntent) {
          // Explicit upward user scroll (wheel, scrollbar, touch drag, or keyboard): never snap
          // back; extend the intent window for momentum scrolling and unstick past hysteresis.
          this.armUserScrollIntent();
          this.cancelSnap();
          if (distance > UNSTICK_THRESHOLD_PX) {
            this.cancelFollowUpBottomScroll();
            this.stuck.set(false);
          }
        } else if (this.stuck() && !this.isUserHolding() && distance > BOTTOM_EPSILON_PX) {
          // Non-user upward scroll (e.g. layout shrink clamping scrollTop): stay pinned.
          this.scheduleFollowUpBottomScroll();
        }
      } else if (delta > 0) {
        // Scrolling downward: stick immediately at the bottom, or schedule a gentle snap
        // once the scroll settles inside the snap zone. Never unstick on a downward scroll.
        if (distance <= BOTTOM_EPSILON_PX) {
          this.cancelSnap();
          this.stuck.set(true);
        } else if (distance <= SNAP_THRESHOLD_PX) {
          if (!this.stuck()) this.scheduleSnap();
          else if (!this.isUserHolding()) this.scheduleFollowUpBottomScroll();
        } else if (this.stuck() && !this.isUserHolding()) {
          this.cancelSnap();
          this.scheduleFollowUpBottomScroll();
        } else {
          this.cancelSnap();
        }
      } else if (this.stuck() && !this.isUserHolding() && distance > BOTTOM_EPSILON_PX) {
        // delta === 0 while pinned and content grew: stay biased to the bottom.
        this.scheduleFollowUpBottomScroll();
      }
    }
    this.atTop.set(this.paging().before === 0 && el.scrollTop <= 4);
    this.captureAnchor();
    if (!this.pendingMatch) this.checkNeed();
  }

  onScrollEnd(): void {
    const el = this.scroller();
    if (el) this.lastTop = el.scrollTop;
    this.userScrollUntil = 0;
    if (this.snapping) {
      this.clearSnapping();
      if (this.stuck() && this.paging().after === 0 && !this.isUserHolding()) this.scrollToBottom();
      return;
    }
    if (this.snapTimer) {
      this.cancelSnap();
      this.performSnapIfNearBottom();
    }
  }

  onHostKey(ev: KeyboardEvent): void {
    if ((ev.key === 'f' || ev.key === 'F') && (ev.metaKey || ev.ctrlKey) && !ev.altKey) {
      ev.preventDefault();
      this.openFind();
    }
  }

  onKey(ev: KeyboardEvent): void {
    const tag = (ev.target as HTMLElement | null)?.tagName;
    if (tag !== 'INPUT' && tag !== 'TEXTAREA') {
      if (ev.key === 'PageUp' || ev.key === 'ArrowUp' || (ev.key === ' ' && ev.shiftKey)) {
        this.armUserScrollIntent();
      }
    }
    if (ev.target !== this.scroller()) return;
    if (ev.key === 'Home') {
      ev.preventDefault();
      void this.jumpToStart();
    } else if (ev.key === 'End') {
      ev.preventDefault();
      void this.jumpToLatest();
    }
  }

  openFind(): void {
    this.findOpen.set(true);
    setTimeout(() => {
      const el = this.findInputRef()?.nativeElement;
      el?.focus();
      el?.select();
    });
  }

  closeFind(): void {
    this.findOpen.set(false);
    this.resetFindState();
    this.scroller()?.focus({ preventScroll: true });
  }

  onFindInput(value: string): void {
    this.findQuery.set(value);
    if (!value.trim()) {
      this.resetFindState();
    }
  }

  toggleFindTools(): void {
    this.findIncludeTools.update((v) => !v);
    if (this.findSearched) {
      this.findSearched = '';
      if (this.findQuery().trim()) void this.runFind(false);
    }
  }

  /** Enter steps to the next older match (newest first), Shift+Enter to the next newer. */
  onFindKey(ev: KeyboardEvent): void {
    if (ev.key === 'Escape') {
      ev.preventDefault();
      this.closeFind();
      return;
    }
    if (ev.key !== 'Enter') return;
    ev.preventDefault();
    void this.runFind(ev.shiftKey);
  }

  /** Steps by -1 (older / Enter) or +1 (newer / Shift+Enter) across the current matches. */
  stepFind(delta: -1 | 1): void {
    const list = this.findMatches();
    if (!list.length) return;
    const n = list.length;
    this.findIndex = this.findIndex < 0 ? (delta < 0 ? n - 1 : 0) : (this.findIndex + delta + n) % n;
    this.findLabel.set(`${n - this.findIndex}/${this.findTotal}`);
    void this.showMatch(list[this.findIndex]);
  }

  isActiveMatch(it: TranscriptItem): boolean {
    const m = this.activeMatch();
    if (!m) return false;
    if (m.seq > 0 && 'seqs' in it && it.seqs?.includes(m.seq)) return true;
    return !!m.key && it.key === m.key;
  }

  private async runFind(reverse: boolean): Promise<void> {
    const q = this.findQuery().trim();
    if (!q) {
      this.resetFindState();
      return;
    }
    const includeTools = this.findIncludeTools();
    if (q !== this.findSearched || includeTools !== this.findSearchedTools) {
      const req = ++this.findReqGen;
      this.findSearched = q;
      this.findSearchedTools = includeTools;
      this.findLabel.set('…');
      const pager = this.pager();
      try {
        const res = pager ? await pager.search(q, includeTools) : this.localSearch(q, includeTools);
        if (req !== this.findReqGen || !this.findOpen()) return;
        this.findMatches.set(res.matches);
        this.findTotal = res.total;
        this.findIndex = -1;
        if (!res.matches.length) {
          this.findLabel.set('0/0');
          this.activeMatch.set(null);
          this.pendingMatch = null;
          return;
        }
      } catch {
        if (req !== this.findReqGen) return;
        this.findSearched = '';
        this.findLabel.set('');
        return;
      }
    }
    this.stepFind(reverse ? 1 : -1);
  }

  /** Local fallback when the transcript has no pager (observed sessions, gallery). */
  private localSearch(query: string, includeTools: boolean): { matches: Array<ChatEventMatch & { key?: string }>; total: number } {
    const q = query.toLowerCase();
    const matches: Array<ChatEventMatch & { key?: string }> = [];
    this.items().forEach((it, offset) => {
      const seq = 'seqs' in it && it.seqs?.length ? it.seqs[0] : 0;
      if (it.type === 'user' && it.text.toLowerCase().includes(q)) {
        matches.push({ seq, offset, kind: 'user_message', turn_id: it.turnId, key: it.key });
      } else if (it.type === 'assistant' && it.text.toLowerCase().includes(q)) {
        matches.push({ seq, offset, kind: 'message', turn_id: it.turnId, key: it.key });
      } else if (
        includeTools &&
        it.type === 'tool' &&
        [it.call.title, it.call.name, it.call.input, it.call.output].some((v) => v?.toLowerCase().includes(q))
      ) {
        matches.push({ seq, offset, kind: 'tool_call', turn_id: it.turnId, key: it.key });
      }
    });
    return { matches, total: matches.length };
  }

  private async showMatch(m: ChatEventMatch & { key?: string }): Promise<void> {
    const nav = ++this.findNavGen;
    this.cancelSnap();
    this.clearSnapping();
    this.cancelFollowUpBottomScroll();
    this.stuck.set(false);
    this.anchor = null;
    this.pendingMatch = { seq: m.seq, key: m.key };
    this.activeMatch.set({ seq: m.seq, key: m.key });
    const pager = this.pager();
    if (pager && !this.findItemForMatch(m)) {
      await pager.seek(m.offset);
      if (nav !== this.findNavGen) return;
    }
    this.findNavTick.update((n) => n + 1);
  }

  private findItemForMatch(m: { seq: number; key?: string }): TranscriptItem | undefined {
    if (m.seq > 0) {
      const bySeq = this.items().find((i) => 'seqs' in i && i.seqs?.includes(m.seq));
      if (bySeq) return bySeq;
    }
    return m.key ? this.items().find((i) => i.key === m.key) : undefined;
  }

  private resetFindState(): void {
    this.findReqGen++;
    this.findNavGen++;
    this.findSearched = '';
    this.findSearchedTools = false;
    this.findTotal = 0;
    this.findIndex = -1;
    this.pendingMatch = null;
    this.findMatches.set([]);
    this.activeMatch.set(null);
    this.findLabel.set('');
  }

  async jumpToLatest(): Promise<void> {
    this.cancelSnap();
    this.clearSnapping();
    this.clearSeekTimer();
    this.cancelFollowUpBottomScroll();
    this.pendingMatch = null;
    this.anchor = null;
    this.stuck.set(true);
    const pager = this.pager();
    if (pager && this.paging().after > 0) {
      this.pendingScroll = 'bottom';
      this.scrollBottomTick.update((n) => n + 1);
      await pager.jumpToEnd();
      if (this.paging().after > 0) {
        if (this.pendingScroll === 'bottom') this.pendingScroll = null;
        return;
      }
    } else {
      this.pendingScroll = null;
    }
    this.scrollBottomTick.update((n) => n + 1);
    this.scrollToBottom();
    this.scheduleFollowUpBottomScroll();
  }

  /** Scrolls to the first message, paging it in when it is not loaded. */
  async jumpToStart(): Promise<void> {
    this.cancelSnap();
    this.clearSnapping();
    this.clearSeekTimer();
    this.cancelFollowUpBottomScroll();
    this.stuck.set(false);
    this.anchor = null;
    const pager = this.pager();
    if (pager && this.paging().before > 0) {
      this.pendingScroll = 'top';
      await pager.seek(0);
      // Loaded: the window renders after this, and afterUpdate scrolls it to the top then
      // (scrolling the old window now would be undone by the new one). Not loaded: give up.
      if (this.paging().before > 0 && this.pendingScroll === 'top') this.pendingScroll = null;
    } else {
      this.pendingScroll = null;
    }
    this.setScrollTop(0);
    this.atTop.set(this.paging().before === 0);
  }

  /** Saves the whole session to ~/.syre/sessions on the hub without loading events into the browser. */
  async saveSession(): Promise<void> {
    const src = this.source();
    if (!src || this.saving()) return;
    this.saving.set(true);
    try {
      const res =
        src.scope === 'chats' ? await this.api.saveChat(src.id) : await this.api.saveTask(src.id);
      this.saved.set(true);
      setTimeout(() => this.saved.set(false), 1500);
      this.toast.showSessionSaved(res);
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Could not save session';
      this.toast.showError('Could not save session', msg);
    } finally {
      this.saving.set(false);
    }
  }

  private afterUpdate(): void {
    const el = this.scroller();
    if (!el) return;
    const pg = this.paging();
    if (this.pendingMatch && !pg.loading) {
      const item = this.findItemForMatch(this.pendingMatch);
      if (item) {
        const turn = this.turns().find((t) => t.work.includes(item));
        if (turn && this.hasActivity(turn) && this.isFoldable(item) && !this.inlineExpanded(turn)) {
          this.inlineExpand.update((map) => new Map(map).set(turn.key, true));
          return;
        }
        const target = this.itemEls().find((e) => e.dataset['key'] === item.key);
        if (target) {
          const er = target.getBoundingClientRect();
          const sr = el.getBoundingClientRect();
          const top = el.scrollTop + (er.top - sr.top) - Math.max(0, (el.clientHeight - er.height) / 2);
          this.setScrollTop(Math.max(0, top));
          this.pendingMatch = null;
        }
      }
    } else if (this.pendingScroll === 'top' && pg.before === 0 && !pg.loading) {
      this.pendingScroll = null;
      this.setScrollTop(0);
    } else if (this.pendingScroll === 'bottom' && pg.after === 0 && !pg.loading) {
      this.pendingScroll = null;
      this.stuck.set(true);
      this.scrollToBottom();
      this.scheduleFollowUpBottomScroll();
    } else if (this.stuck() && pg.after === 0) {
      if (!this.isUserHolding()) this.scrollToBottom();
    } else if (this.seekLanding !== null && !pg.loading) {
      const target = this.seekLanding;
      this.seekLanding = null;
      const s = this.scrollState();
      if (s && viewportInSpacer(s)) this.setScrollTop(seekLandingTop(s, target, pg.resident));
    } else {
      this.restoreAnchor();
    }
    const content = this.contentRef()?.nativeElement;
    if (content && this.pager()) {
      const px = measureEventPx(this.eventPx(), content.offsetHeight, pg.resident);
      if (px !== this.eventPx()) this.eventPx.set(px);
    }
    this.atTop.set(pg.before === 0 && el.scrollTop <= 4);
    this.captureAnchor();
    if (!this.pendingScroll && !this.pendingMatch) this.checkNeed();
  }

  private scrollState(): ScrollState | null {
    const el = this.scroller();
    const content = this.contentRef()?.nativeElement;
    if (!el || !content) return null;
    const pg = this.paging();
    const contentTop = content.getBoundingClientRect().top - el.getBoundingClientRect().top + el.scrollTop;
    return {
      scrollTop: el.scrollTop,
      clientHeight: el.clientHeight,
      contentTop,
      contentHeight: content.offsetHeight,
      before: pg.before,
      after: pg.after,
      velocity: this.velocity,
    };
  }

  /** Fetches the page the viewport is nearing, or the range it was dragged to. */
  private checkNeed(): void {
    const pager = this.pager();
    const s = this.scrollState();
    if (!pager || !s) return;
    const pinnedTail = this.stuck() && s.after === 0;
    pager.setFocus(pinnedTail ? 1 : viewportFocus(s));
    // Never auto-fetch older history while pinned to the live tail: folded turns can render
    // shorter than the prefetch margin even with a full hot window, which would fight trimWindow.
    if (pinnedTail) return;
    const need = scrollNeed(s);
    if (need === 'seek') {
      if (this.seekTimer) clearTimeout(this.seekTimer);
      this.seekTimer = setTimeout(() => {
        this.seekTimer = null;
        const now = this.scrollState();
        if (!now || scrollNeed(now) !== 'seek') return;
        this.anchor = null;
        const target = seekTarget(now, this.eventPx(), this.paging().resident);
        this.seekLanding = target;
        void pager.seek(target);
      }, SEEK_DEBOUNCE_MS);
    } else if (need === 'older') {
      void pager.loadOlder();
    } else if (need === 'newer') {
      void pager.loadNewer();
    }
  }

  /** The items rendered in the flow, in order (wrappers carrying data-key, inside their turns). */
  private itemEls(): HTMLElement[] {
    const content = this.contentRef()?.nativeElement;
    return content ? Array.from(content.querySelectorAll<HTMLElement>('.sy-ti[data-key]')) : [];
  }

  /** Remembers the first item whose bottom is below the viewport top (binary search). */
  private captureAnchor(): void {
    const el = this.scroller();
    const els = this.itemEls();
    if (!el || !els.length) {
      this.anchor = null;
      return;
    }
    const top = el.getBoundingClientRect().top;
    let lo = 0;
    let hi = els.length - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (els[mid].getBoundingClientRect().bottom <= top) lo = mid + 1;
      else hi = mid;
    }
    const r = els[lo].getBoundingClientRect();
    // The viewport is in a spacer, not on an item: nothing to hold in place.
    if (r.bottom <= top || r.top > top + el.clientHeight) {
      this.anchor = null;
      return;
    }
    this.anchor = { key: els[lo].dataset['key'] ?? '', offset: r.top - top };
  }

  /** Moves the scroll position so the anchored item is where it was before the window moved. */
  private restoreAnchor(): void {
    const el = this.scroller();
    const a = this.anchor;
    if (!el || !a) return;
    const target = this.itemEls().find((e) => e.dataset['key'] === a.key);
    if (!target) return;
    const offset = target.getBoundingClientRect().top - el.getBoundingClientRect().top;
    if (Math.abs(offset - a.offset) >= 0.5) this.setScrollTop(anchoredScrollTop(el.scrollTop, a.offset, offset));
  }

  private scheduleSnap(): void {
    this.cancelSnap();
    this.snapTimer = setTimeout(() => {
      this.snapTimer = null;
      this.performSnapIfNearBottom();
    }, SNAP_SETTLE_MS);
  }

  private cancelSnap(): void {
    if (this.snapTimer) {
      clearTimeout(this.snapTimer);
      this.snapTimer = null;
    }
  }

  private clearSnapping(): void {
    this.snapping = false;
    if (this.snapEndTimer) {
      clearTimeout(this.snapEndTimer);
      this.snapEndTimer = null;
    }
  }

  private performSnapIfNearBottom(): void {
    const el = this.scroller();
    if (!el || this.paging().after > 0 || this.pendingScroll || this.pendingMatch) return;
    const distance = el.scrollHeight - el.scrollTop - el.clientHeight;
    if (distance > SNAP_THRESHOLD_PX) return;
    this.stuck.set(true);
    if (distance <= BOTTOM_EPSILON_PX) {
      this.scrollToBottom();
      return;
    }
    const reduced =
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    if (!reduced && typeof el.scrollTo === 'function') {
      this.clearSnapping();
      this.snapping = true;
      this.snapEndTimer = setTimeout(() => {
        this.clearSnapping();
        if (this.stuck() && this.paging().after === 0) this.scrollToBottom();
      }, 500);
      el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' });
    } else {
      this.scrollToBottom();
    }
  }

  private setScrollTop(top: number): void {
    const el = this.scroller();
    if (!el || el.scrollTop === top) return;
    const before = el.scrollTop;
    el.scrollTop = top;
    this.lastTop = el.scrollTop;
    if (el.scrollTop !== before) {
      this.programmatic = true;
      this.programmaticTop = el.scrollTop;
    }
  }

  private clearSeekTimer(): void {
    // A jump or a find places the viewport itself.
    this.seekLanding = null;
    if (this.seekTimer) {
      clearTimeout(this.seekTimer);
      this.seekTimer = null;
    }
  }

  private armUserScrollIntent(): void {
    this.userScrollUntil = performance.now() + USER_SCROLL_INTENT_MS;
  }

  private hasUserScrollIntent(): boolean {
    return this.touchScrolledUp || this.scrollbarDragActive || performance.now() <= this.userScrollUntil;
  }

  private isUserHolding(): boolean {
    return this.touchActive || this.scrollbarDragActive;
  }

  private beginTouchHold(clientY: number | null, fromTouchEvent: boolean): void {
    this.touchActive = true;
    this.touchFromTouchEvent = fromTouchEvent;
    this.touchScrolledUp = false;
    this.lastTouchY = clientY;
    this.cancelSnap();
    this.clearSnapping();
    this.cancelFollowUpBottomScroll();
  }

  private updateTouchMove(clientY: number): void {
    if (this.lastTouchY !== null && clientY - this.lastTouchY > 2) {
      this.touchScrolledUp = true;
      this.armUserScrollIntent();
    }
    this.lastTouchY = clientY;
  }

  private endTouchHold(): void {
    if (!this.touchActive) return;
    const scrolledUp = this.touchScrolledUp;
    this.touchActive = false;
    this.touchFromTouchEvent = false;
    this.touchScrolledUp = false;
    this.lastTouchY = null;
    if (scrolledUp) {
      // Keep intent armed briefly so mobile momentum scroll after touchend can unstick.
      this.armUserScrollIntent();
    } else if (this.stuck()) {
      this.keepPinnedToBottom();
    }
  }

  private endScrollbarDrag(): void {
    if (!this.scrollbarDragActive) return;
    this.scrollbarDragActive = false;
  }

  private keepPinnedToBottom(): void {
    if (this.stuck() && this.paging().after === 0 && !this.pendingScroll && !this.pendingMatch && !this.isUserHolding()) {
      this.scrollToBottom();
    }
  }

  private scheduleFollowUpBottomScroll(): void {
    this.cancelFollowUpBottomScroll();
    if (typeof requestAnimationFrame === 'undefined') return;
    this.followUpRaf = requestAnimationFrame(() => {
      this.followUpRaf = null;
      this.keepPinnedToBottom();
    });
  }

  private cancelFollowUpBottomScroll(): void {
    if (this.followUpRaf !== null && typeof cancelAnimationFrame !== 'undefined') {
      cancelAnimationFrame(this.followUpRaf);
    }
    this.followUpRaf = null;
  }

  private scrollToBottom(): void {
    const el = this.scroller();
    if (el) this.setScrollTop(el.scrollHeight);
  }

  /** True when a turn has agent work (tools, thoughts, or plans) managed by TurnActivityComponent. */
  hasActivity(t: TurnBlock): boolean {
    return t.toolCount > 0 || t.work.some((i) => i.type === 'thought' || i.type === 'plan');
  }

  /** True while this is the latest active turn before final answer tokens have started streaming. */
  isActiveActivity(t: TurnBlock): boolean {
    if (t.done || t.answerStarted) return false;
    const last = this.turns().at(-1);
    if (!last || last.key !== t.key) return false;
    if (this.status() === 'working') return true;
    return t.work.some(
      (i) =>
        (i.type === 'tool' && (i.call.status === 'running' || i.call.status === 'pending')) ||
        (i.type === 'thought' && i.streaming),
    );
  }

  /** True when this turn's work items are expanded inline in the chat stream. */
  inlineExpanded(t: TurnBlock): boolean {
    return this.inlineExpand().get(t.key) === true;
  }

  /** True when this turn's full trace is currently open (either inline or in the Trace Drawer). */
  isTurnExpanded(t: TurnBlock): boolean {
    return this.inlineExpanded(t) || this.drawerTurn()?.key === t.key;
  }

  /** Images produced by folded tool calls stay surfaced inline so screenshots/diagrams aren't hidden. */
  foldedToolImages(t: TurnBlock) {
    return t.work.flatMap((i) => (i.type === 'tool' && i.call.images?.length ? i.call.images : []));
  }

  /** Clicking a turn's activity bar opens the docked Trace Drawer on wide screens, or expands inline on narrow viewports. */
  onInspectTurn(t: TurnBlock): void {
    if (this.wideForDrawer()) {
      if (this.drawerTurn()?.key === t.key && !this.activityPrefs.tracePinned()) {
        this.closeTraceDrawer();
      } else {
        this.drawerDismissed.set(false);
        this.drawerTurnKey.set(t.key);
      }
      return;
    }
    const next = !this.inlineExpanded(t);
    this.inlineExpand.update((m) => new Map(m).set(t.key, next));
  }

  toggleTraceDrawer(): void {
    if (this.drawerOpen()) {
      this.closeTraceDrawer();
      return;
    }
    const latest = this.latestActivityTurn();
    if (!latest) return;
    this.drawerDismissed.set(false);
    this.drawerTurnKey.set(latest.key);
  }

  closeTraceDrawer(): void {
    this.drawerTurnKey.set(null);
    if (this.activityPrefs.tracePinned()) {
      this.activityPrefs.setTracePinned(false);
    }
    this.drawerDismissed.set(true);
  }

  copyable(t: TurnBlock): boolean {
    return [...t.work, ...(t.answer ? [t.answer] : []), ...t.after].some((i) => i.type === 'assistant' && i.text.trim());
  }

  /** Copies the turn's answer: its assistant messages as markdown, tool calls left out (SYR-KZWMF). */
  async copyTurn(t: TurnBlock): Promise<void> {
    const md = turnMarkdown(t);
    if (!md) return;
    try {
      await copyMarkdown(md);
    } catch {
      return; // clipboard refused (no focus or permission): no confirmation
    }
    this.copiedTurn.set(t.key);
    setTimeout(() => {
      if (this.copiedTurn() === t.key) this.copiedTurn.set(null);
    }, 1500);
  }

  turnTime(t: TurnBlock): { text: string; full: string } | null {
    const d = new Date(t.endedAt);
    if (Number.isNaN(d.getTime())) return null;
    return {
      text: d.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' }),
      full: d.toLocaleString(),
    };
  }

  turnLabel(t: TurnBlock): string {
    const p = t.prompt?.text.trim();
    return p ? `Turn: ${p.length > 60 ? p.slice(0, 60) + '…' : p}` : 'Turn';
  }

  plain(text: string): string {
    return stripTerminal(text);
  }

  toggleThought(key: string): void {
    this.openThoughts.update((s) => {
      const next = new Set(s);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }

  usage(u: AgentTokenUsage): string {
    return usageLine(u);
  }

  hasTable(text: string): boolean {
    return hasMarkdownTable(text);
  }

  nonImageFiles(item: UserItem): string[] {
    if (!item.files.length) return [];
    if (!item.images?.length) return item.files;
    const imgPaths = new Set(item.images.map((img) => img.path).filter((p): p is string => !!p));
    return item.files.filter((f) => !imgPaths.has(f));
  }

  basename(p: string): string {
    const base = p.split(/[\\/]/).pop() || p;
    const parts = base.split('-');
    if (parts.length >= 3 && /^\d{9,}$/.test(parts[0])) return parts.slice(2).join('-');
    return base;
  }

  isError(i: TranscriptItem): i is ErrorItem {
    return i.type === 'error';
  }
}

/** The note shown above a transcript whose detailed events were compacted. */
export function compactedNote(at: string | null | undefined, before: string | null | undefined): string {
  if (!at) return '';
  const day = (iso: string) => new Date(iso).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });
  const scope = before ? `from before ${day(before)} ` : '';
  return `Detailed events (tool calls, reasoning, plans) ${scope}were compacted on ${day(at)} to save space. The conversation itself is kept.`;
}
