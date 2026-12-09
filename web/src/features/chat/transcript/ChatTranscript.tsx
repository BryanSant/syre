import { useInRouter, useParams, useSearchParams } from '@solidjs/router';
import {
  For,
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  onSettled,
  untrack,
} from 'solid-js';
import { useApp } from '../../../core/app-context';
import { displayId } from '../../../shared/DisplayId';
import { safeHttpUrl } from '../../../shared/safe-url';
import { TurnChanges } from '../../snapshot/TurnChanges';
import { MachineSwitchDivider } from '../switch/MachineSwitchDivider';
import type {
  AgentAccount,
  AgentTokenUsage,
  ChatStatus,
} from '../../../core/models/agent-chat.models';
import type { TranscriptSource } from '../../../core/models/file-view.models';
import type { QuestionView } from '../../../core/models/question.models';
import type { ChatEventMatch } from '../../../core/services/chat-protocol';
import type { ChatPaging, TranscriptPager } from '../../../core/state/agent-chat.store';
import { stripTerminal } from '../../../core/state/agent-text';
import type {
  ElicitationItem,
  TranscriptItem,
  UserItem,
} from '../../../core/state/chat-transcript';
import { type TurnBlock, groupTurns, isFoldable, turnDuration, turnMarkdown } from '../../../core/state/chat-turns';
import {
  formatDayDivider,
  formatLocalTime,
  formatSpanTooltip,
  localDayKey,
} from '../../../shared/activity-time';
import {
  DEFAULT_EVENT_PX,
  type ScrollState,
  anchoredScrollTop,
  measureEventPx,
  scrollNeed,
  seekLandingTop,
  seekTarget,
  viewportFocus,
  viewportInSpacer,
  windowGeometry,
} from '../../../core/state/chat-window';
import { isApplePlatform, shortcutLabel } from '../../../layout/hotkey.service';
import { copyMarkdown } from '../../../shared/copy-markdown';
import { TranscriptHostContext } from '../../../shared/file-viewer/transcript-source';
import { DisclosureButton } from '../../../shared/disclosure/Disclosure';
import { Icon } from '../../../shared/Icon';
import { Contained } from '../../../shared/Contained';
import { Collapse } from '../../../shared/motion/Collapse';
import { createFlip } from '../../../shared/motion/motion';
import { MarkdownView } from '../../../shared/MarkdownView';
import { formatTokens } from '../../../shared/token-format';
import { Tooltip } from '../../../shared/Tooltip';
import { hasMarkdownTable } from '../composer/paste-utils';
import { ChatImages } from './ChatImages';
import { ActivityStamp } from './ActivityStamp';
import { type ElicitationAnswer, ElicitationCard } from './ElicitationCard';
import { ErrorCard } from './ErrorCard';
import { ToolCallCard } from './ToolCallCard';
import { TurnActivity } from './TurnActivity';
import { TurnTraceDrawer } from './TurnTraceDrawer';
import './ChatTranscript.css';

export { formatTokens };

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

export function usageLine(u: AgentTokenUsage | undefined): string {
  if (!u) return '';
  const parts = [`${formatTokens(u.input_tokens)} in`, `${formatTokens(u.output_tokens)} out`];
  if (u.cache_read_tokens) parts.push(`${formatTokens(u.cache_read_tokens)} cached`);
  if (u.cost_usd) parts.push(`$${u.cost_usd < 0.01 ? u.cost_usd.toFixed(3) : u.cost_usd.toFixed(2)}`);
  return parts.join(' · ');
}

/** The note shown above a transcript whose detailed events were compacted. */
export function compactedNote(
  at: string | null | undefined,
  before: string | null | undefined,
): string {
  if (!at) return '';
  const day = (iso: string) =>
    new Date(iso).toLocaleDateString(undefined, {
      year: 'numeric',
      month: 'short',
      day: 'numeric',
    });
  const scope = before ? `from before ${day(before)} ` : '';
  return `Detailed events (tool calls, reasoning, plans) ${scope}were compacted on ${day(at)} to save space. The conversation itself is kept.`;
}

function basenameOf(p: string): string {
  const base = p.split(/[\\/]/).pop() || p;
  const parts = base.split('-');
  if (parts.length >= 3 && /^\d{9,}$/.test(parts[0])) return parts.slice(2).join('-');
  return base;
}

function nonImageFilesOf(item: UserItem): string[] {
  if (!item.files.length) return [];
  if (!item.images?.length) return item.files;
  const imgPaths = new Set(item.images.map((img) => img.path).filter((p): p is string => !!p));
  return item.files.filter((f) => !imgPaths.has(f));
}

function sameStrings(a: readonly string[], b: readonly string[]): boolean {
  return a.length === b.length && a.every((s, i) => s === b[i]);
}

function turnTimeOf(t: TurnBlock, withSeconds = false): { text: string; full: string } | null {
  const ref = t.endedAt || t.startedAt;
  const text = formatLocalTime(ref, withSeconds);
  if (!text) return null;
  return {
    text,
    full: formatSpanTooltip({
      startedAt: t.startedAt,
      endedAt: t.endedAt,
      durationMs: t.durationMs,
      waitDurationMs: t.waitDurationMs,
    }),
  };
}

function dayDividerLabelFor(turnsList: readonly TurnBlock[], idx: number): string {
  const cur = turnsList[idx];
  const curAt = cur?.startedAt || cur?.endedAt;
  const curDay = localDayKey(curAt);
  if (!curDay || idx === 0) return '';
  const prev = turnsList[idx - 1];
  const prevDay = localDayKey(prev?.startedAt || prev?.endedAt);
  if (!prevDay || prevDay === curDay) return '';
  return formatDayDivider(curAt);
}

function turnLabelOf(t: TurnBlock): string {
  const p = t.prompt?.text.trim();
  return p ? `Turn: ${p.length > 60 ? `${p.slice(0, 60)}…` : p}` : 'Turn';
}

function copyableTurn(t: TurnBlock): boolean {
  return [...t.work, ...(t.answer ? [t.answer] : []), ...t.after].some(
    (i) => i.type === 'assistant' && i.text.trim(),
  );
}

function foldedToolImagesOf(t: TurnBlock) {
  return t.work.flatMap((i) => (i.type === 'tool' && i.call.images?.length ? i.call.images : []));
}

function hasActivityInTurn(t: TurnBlock): boolean {
  return t.toolCount > 0 || t.work.some((i) => i.type === 'thought' || i.type === 'plan');
}

export interface ChatTranscriptHandle {
  jumpToLatest: () => Promise<void>;
  jumpToStart: () => Promise<void>;
  openFind: () => void;
  stuck: () => boolean;
  findOpen: () => boolean;
}

export interface ChatTranscriptProps {
  /** The chat or observed session this is, for paths and file viewers (SYR-AGZBX). */
  source?: TranscriptSource | null;
  items?: readonly TranscriptItem[];
  status?: ChatStatus;
  subtitle?: string;
  thinking?: boolean;
  speaking?: boolean;
  agent?: string;
  accountLabel?: string;
  accountId?: string;
  alternatives?: readonly AgentAccount[];
  compactedAt?: string | null;
  compactedBefore?: string | null;
  /** Pages history in and out (agent chats); without one every item is rendered. */
  pager?: TranscriptPager | null;
  onAnswer?: (answer: ElicitationAnswer) => void;
  onRetry?: () => void;
  onSwitchAccount?: (account: AgentAccount) => void;
  onKeepWaiting?: (errorKey: string) => void;
  onStop?: () => void;
  /** Exposes imperative controls (jumpToLatest, stuck, findOpen) to host views. */
  handleRef?: (handle: ChatTranscriptHandle) => void;
  class?: string;
}

/**
 * The conversation: user bubbles, streaming assistant text, collapsible thinking, tool
 * cards, plans, usage, error cards, and pending elicitations at the bottom. Supports
 * windowed paging with spacers/seek/anchor, sticky auto-follow, find-in-transcript,
 * turn folding, copy markdown, and docked/overlay Trace Inspector Drawer.
 */
export function ChatTranscript(props: ChatTranscriptProps) {
  const app = useApp();
  const findShortcut = shortcutLabel('f', false, isApplePlatform());

  let hostEl: HTMLDivElement | undefined;
  let scrollerEl: HTMLDivElement | undefined;
  let channelEl: HTMLDivElement | undefined;
  let contentEl: HTMLDivElement | undefined;
  let findInputEl: HTMLInputElement | undefined;

  const items = () => props.items ?? [];
  const status = (): ChatStatus => props.status ?? 'idle';
  const subtitle = () => props.subtitle ?? '';
  const isThinking = createMemo(() => !!props.thinking || subtitle() === 'Thinking…');
  const isSpeaking = createMemo(
    () =>
      !!props.speaking ||
      subtitle() === 'Writing reply…' ||
      subtitle().startsWith('Outputting'),
  );

  const compactedText = createMemo(() => compactedNote(props.compactedAt, props.compactedBefore));
  const paging = createMemo<ChatPaging>(() => props.pager?.state() ?? UNPAGED);
  const [eventPx, setEventPx] = createSignal(DEFAULT_EVENT_PX);
  const geometry = createMemo(() =>
    windowGeometry(paging().before, paging().after, eventPx()),
  );
  const [late, setLate] = createSignal(false);

  const [hostWidth, setHostWidth] = createSignal(0);
  const wideForDrawer = createMemo(() => hostWidth() >= 820);
  const [drawerTurnKey, setDrawerTurnKey] = createSignal<string | null>(null);
  const [drawerDismissed, setDrawerDismissed] = createSignal(false);

  const [atTop, setAtTop] = createSignal(true);
  const [saved, setSaved] = createSignal(false);
  const [saving, setSaving] = createSignal(false);

  // Whole-conversation find bar (SYR-FHWRV).
  const [findOpen, setFindOpen] = createSignal(false);
  const [findQuery, setFindQuery] = createSignal('');
  const [findLabel, setFindLabel] = createSignal('');
  const [findIncludeTools, setFindIncludeTools] = createSignal(false);
  const [findMatches, setFindMatches] = createSignal<Array<ChatEventMatch & { key?: string }>>([]);
  const [activeMatch, setActiveMatch] = createSignal<{ seq: number; key?: string } | null>(null);
  const [findNavTick, setFindNavTick] = createSignal(0);
  let findSearched = '';
  let findSearchedTools = false;
  let findTotal = 0;
  let findIndex = -1;
  let findReqGen = 0;
  let findNavGen = 0;
  let currentFindMatches: Array<ChatEventMatch & { key?: string }> = [];
  let pendingMatch: { seq: number; key?: string } | null = null;

  const [stuck, setStuck] = createSignal(true);
  const [openThoughts, setOpenThoughts] = createSignal<ReadonlySet<string>>(new Set());
  const [inlineExpand, setInlineExpand] = createSignal<ReadonlyMap<string, boolean>>(new Map());
  const [copiedTurn, setCopiedTurn] = createSignal<string | null>(null);
  const [scrollBottomTick, setScrollBottomTick] = createSignal(0);

  let anchor: { key: string; offset: number } | null = null;
  let pendingScroll: 'top' | 'bottom' | null = null;
  let lastTop = 0;
  let lastTime = 0;
  let velocity = 0;
  let programmatic = false;
  let programmaticTop: number | null = null;
  let snapping = false;
  let userScrollUntil = 0;
  let touchActive = false;
  let touchFromTouchEvent = false;
  let touchScrolledUp = false;
  let lastTouchY: number | null = null;
  let scrollbarDragActive = false;
  let seekTimer: ReturnType<typeof setTimeout> | null = null;
  let seekLanding: number | null = null;
  let snapTimer: ReturnType<typeof setTimeout> | null = null;
  let snapEndTimer: ReturnType<typeof setTimeout> | null = null;
  let followUpRaf: number | null = null;
  let lateTimer: ReturnType<typeof setTimeout> | null = null;
  let copiedTimer: ReturnType<typeof setTimeout> | null = null;
  let savedTimer: ReturnType<typeof setTimeout> | null = null;
  let seenPendingKey: string | null = null;

  const roots = createMemo(() => app.pathRoots.peek(props.source));

  // The paths the conversation's tools touched, for resolving bare file names in its
  // markdown. Rebuilt on every transcript update (each token delta), so it compares by
  // contents: the markdown and its file pills see a new list only when a path is added.
  const knownPaths = createMemo<string[]>(() => {
    const seen = new Set<string>();
    const out: string[] = [];
    const collect = (list: readonly TranscriptItem[]) => {
      for (const it of list) {
        if (it.type === 'tool') {
          for (const p of it.call.paths ?? []) {
            if (p && !seen.has(p)) {
              seen.add(p);
              out.push(p);
            }
          }
          if (it.children?.length) collect(it.children);
        }
      }
    };
    collect(items());
    return out;
  }, { equals: sameStrings });

  const pendingCards = createMemo(() =>
    items().filter(
      (i): i is ElicitationItem =>
        i.type === 'elicitation' && (i.state === 'pending' || i.state === 'answering'),
    ),
  );

  const flowItems = createMemo(() =>
    items().filter((i) => {
      if (i.type === 'elicitation') return !(i.state === 'pending' || i.state === 'answering');
      if (i.type === 'error') return !i.dismissed;
      return true;
    }),
  );

  const turns = createMemo(() => groupTurns(flowItems()));

  // Rows fade in as they arrive and out as they go, and the rows around them glide; only
  // when the set of rows changes, never on a token, and not while history pages in or the
  // window of loaded rows slides.
  createFlip({
    host: () => contentEl,
    selector: '.sy-ti[data-key], [data-flip-id]',
    keyOf: (el) => el.dataset['key'] ?? el.dataset['flipId'],
    keys: () => [...items().map((it) => it.key), ...pendingCards().map((c) => `pending:${c.key}`)],
    enabled: () => paging().after === 0 && paging().loading === null,
    reset: () => paging().before,
  });

  const latestActivityTurn = createMemo<TurnBlock | null>(() => {
    const list = turns();
    for (let i = list.length - 1; i >= 0; i--) {
      if (hasActivityInTurn(list[i])) return list[i];
    }
    return null;
  });

  const drawerTurn = createMemo<TurnBlock | null>(() => {
    const list = turns();
    const explicit = drawerTurnKey();
    if (explicit) {
      return (
        list.find((t) => t.key === explicit && hasActivityInTurn(t)) ?? latestActivityTurn()
      );
    }
    if (wideForDrawer() && app.chatActivityPref.tracePinned() && !drawerDismissed()) {
      return latestActivityTurn();
    }
    return null;
  });

  const drawerOpen = createMemo(() => drawerTurn() !== null);

  const isActiveActivity = (t: TurnBlock): boolean => {
    if (t.done || t.answerStarted) return false;
    const last = turns().at(-1);
    if (!last || last.key !== t.key) return false;
    if (status() === 'working') return true;
    return t.work.some(
      (i) =>
        (i.type === 'tool' && (i.call.status === 'running' || i.call.status === 'pending')) ||
        (i.type === 'thought' && i.streaming),
    );
  };

  const hasActiveTurnActivity = createMemo(() => {
    const last = turns().at(-1);
    return !!last && hasActivityInTurn(last) && isActiveActivity(last);
  });

  const openProseQuestion = createMemo<QuestionView | null>(() => {
    const src = props.source;
    if (!src || src.scope !== 'chats') return null;
    return (
      app.questions.pending().find((q) => q.chat_id === src.id && q.source === 'prose') ?? null
    );
  });

  const questionTurnKeys = createMemo<ReadonlySet<string>>(() => {
    const src = props.source;
    const list = turns();
    if (src?.scope === 'chats') {
      const q = openProseQuestion();
      if (!q) return new Set();
      if (q.turn_id) {
        const match = list.find(
          (t) => t.done && (t.end?.turnId === q.turn_id || t.answer?.turnId === q.turn_id),
        );
        if (match) return new Set([match.key]);
      }
      for (let i = list.length - 1; i >= 0; i--) {
        if (list[i].done) return new Set([list[i].key]);
      }
      return new Set();
    }
    if (!src) {
      for (let i = list.length - 1; i >= 0; i--) {
        if (list[i].done) {
          return list[i].end?.repliedWithQuestion ? new Set([list[i].key]) : new Set();
        }
      }
    }
    return new Set();
  });

  const questionAnswerKeys = createMemo<ReadonlySet<string>>(() => {
    const keys = questionTurnKeys();
    if (keys.size === 0) return new Set();
    const out = new Set<string>();
    for (const t of turns()) {
      if (keys.has(t.key) && t.answer) out.add(t.answer.key);
    }
    return out;
  });

  const hasStreaming = createMemo(() => {
    const last = turns().at(-1);
    if (!last || last.done) return false;
    const all = [...last.work, ...(last.answer ? [last.answer] : []), ...last.after];
    return all.some((i) => (i.type === 'assistant' || i.type === 'thought') && i.streaming);
  });

  const latestPendingPromptKey = createMemo(() => {
    const list = items();
    for (let i = list.length - 1; i >= 0; i--) {
      const it = list[i];
      if (it.type === 'user' && it.pending) return it.key;
    }
    return null;
  });

  const inlineExpanded = (t: TurnBlock): boolean => inlineExpand().get(t.key) === true;
  const isTurnExpanded = (t: TurnBlock): boolean =>
    inlineExpanded(t) || drawerTurn()?.key === t.key;

  const isActiveMatch = (it: TranscriptItem): boolean => {
    const m = activeMatch();
    if (!m) return false;
    if (m.seq > 0 && 'seqs' in it && it.seqs?.includes(m.seq)) return true;
    return !!m.key && it.key === m.key;
  };

  // --- scroll & anchor helpers ---
  const itemEls = (): HTMLElement[] =>
    contentEl ? Array.from(contentEl.querySelectorAll<HTMLElement>('.sy-ti[data-key]')) : [];

  const setScrollTop = (top: number) => {
    const el = scrollerEl;
    if (!el || el.scrollTop === top) return;
    const before = el.scrollTop;
    el.scrollTop = top;
    lastTop = el.scrollTop;
    if (el.scrollTop !== before) {
      programmatic = true;
      programmaticTop = el.scrollTop;
    }
  };

  const scrollToBottom = () => {
    const el = scrollerEl;
    if (el) setScrollTop(el.scrollHeight);
  };

  const armUserScrollIntent = () => {
    userScrollUntil = performance.now() + USER_SCROLL_INTENT_MS;
  };

  const hasUserScrollIntent = (): boolean =>
    touchScrolledUp || scrollbarDragActive || performance.now() <= userScrollUntil;

  const isUserHolding = (): boolean => touchActive || scrollbarDragActive;

  const cancelSnap = () => {
    if (snapTimer) {
      clearTimeout(snapTimer);
      snapTimer = null;
    }
  };

  const clearSnapping = () => {
    snapping = false;
    if (snapEndTimer) {
      clearTimeout(snapEndTimer);
      snapEndTimer = null;
    }
  };

  const clearSeekTimer = () => {
    seekLanding = null;
    if (seekTimer) {
      clearTimeout(seekTimer);
      seekTimer = null;
    }
  };

  const cancelFollowUpBottomScroll = () => {
    if (followUpRaf !== null && typeof cancelAnimationFrame !== 'undefined') {
      cancelAnimationFrame(followUpRaf);
    }
    followUpRaf = null;
  };

  const keepPinnedToBottom = () => {
    if (
      untrack(() => stuck()) &&
      untrack(() => paging().after) === 0 &&
      !pendingScroll &&
      !pendingMatch &&
      !isUserHolding()
    ) {
      scrollToBottom();
    }
  };

  const scheduleFollowUpBottomScroll = () => {
    cancelFollowUpBottomScroll();
    if (typeof requestAnimationFrame === 'undefined') return;
    followUpRaf = requestAnimationFrame(() => {
      followUpRaf = null;
      keepPinnedToBottom();
    });
  };

  const performSnapIfNearBottom = () => {
    const el = scrollerEl;
    if (!el || untrack(() => paging().after) > 0 || pendingScroll || pendingMatch) return;
    const distance = el.scrollHeight - el.scrollTop - el.clientHeight;
    if (distance > SNAP_THRESHOLD_PX) return;
    setStuck(true);
    if (distance <= BOTTOM_EPSILON_PX) {
      scrollToBottom();
      return;
    }
    const reduced =
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    if (!reduced && typeof el.scrollTo === 'function') {
      clearSnapping();
      snapping = true;
      snapEndTimer = setTimeout(() => {
        clearSnapping();
        if (untrack(() => stuck()) && untrack(() => paging().after) === 0) scrollToBottom();
      }, 500);
      el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' });
    } else {
      scrollToBottom();
    }
  };

  const scheduleSnap = () => {
    cancelSnap();
    snapTimer = setTimeout(() => {
      snapTimer = null;
      performSnapIfNearBottom();
    }, SNAP_SETTLE_MS);
  };

  const captureAnchor = () => {
    const el = scrollerEl;
    const els = itemEls();
    if (!el || !els.length) {
      anchor = null;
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
    if (r.bottom <= top || r.top > top + el.clientHeight) {
      anchor = null;
      return;
    }
    anchor = { key: els[lo].dataset['key'] ?? '', offset: r.top - top };
  };

  const restoreAnchor = () => {
    const el = scrollerEl;
    const a = anchor;
    if (!el || !a) return;
    const target = itemEls().find((e) => e.dataset['key'] === a.key);
    if (!target) return;
    const offset = target.getBoundingClientRect().top - el.getBoundingClientRect().top;
    if (Math.abs(offset - a.offset) >= 0.5) {
      setScrollTop(anchoredScrollTop(el.scrollTop, a.offset, offset));
    }
  };

  const scrollState = (): ScrollState | null => {
    const el = scrollerEl;
    const content = contentEl;
    if (!el || !content) return null;
    const pg = untrack(() => paging());
    const contentTop =
      content.getBoundingClientRect().top - el.getBoundingClientRect().top + el.scrollTop;
    return {
      scrollTop: el.scrollTop,
      clientHeight: el.clientHeight,
      contentTop,
      contentHeight: content.offsetHeight,
      before: pg.before,
      after: pg.after,
      velocity,
    };
  };

  const checkNeed = () => {
    const pager = props.pager;
    const s = scrollState();
    if (!pager || !s) return;
    const pinnedTail = untrack(() => stuck()) && s.after === 0;
    pager.setFocus(pinnedTail ? 1 : viewportFocus(s));
    if (pinnedTail) return;
    const need = scrollNeed(s);
    if (need === 'seek') {
      if (seekTimer) clearTimeout(seekTimer);
      seekTimer = setTimeout(() => {
        seekTimer = null;
        const now = scrollState();
        if (!now || scrollNeed(now) !== 'seek') return;
        anchor = null;
        const target = seekTarget(now, untrack(() => eventPx()), untrack(() => paging().resident));
        seekLanding = target;
        void pager.seek(target);
      }, SEEK_DEBOUNCE_MS);
    } else if (need === 'older') {
      void pager.loadOlder();
    } else if (need === 'newer') {
      void pager.loadNewer();
    }
  };

  const findItemForMatch = (m: { seq: number; key?: string }): TranscriptItem | undefined => {
    const list = untrack(() => items());
    if (m.seq > 0) {
      const bySeq = list.find((i) => 'seqs' in i && i.seqs?.includes(m.seq));
      if (bySeq) return bySeq;
    }
    return m.key ? list.find((i) => i.key === m.key) : undefined;
  };

  const afterUpdate = () => {
    const el = scrollerEl;
    if (!el) return;
    const pg = untrack(() => paging());
    if (pendingMatch && !pg.loading) {
      const item = findItemForMatch(pendingMatch);
      if (item) {
        const turn = untrack(() => turns()).find((t) => t.work.includes(item));
        if (
          turn &&
          hasActivityInTurn(turn) &&
          isFoldable(item) &&
          !untrack(() => inlineExpanded(turn))
        ) {
          setInlineExpand((map) => new Map(map).set(turn.key, true));
          return;
        }
        const target = itemEls().find((e) => e.dataset['key'] === item.key);
        if (target) {
          const er = target.getBoundingClientRect();
          const sr = el.getBoundingClientRect();
          const top =
            el.scrollTop + (er.top - sr.top) - Math.max(0, (el.clientHeight - er.height) / 2);
          setScrollTop(Math.max(0, top));
          pendingMatch = null;
        }
      } else {
        // The page holding the hit is loaded and no item shows it: stop looking, so
        // paging and follow are not held by a hit that cannot land.
        pendingMatch = null;
      }
    } else if (pendingScroll === 'top' && pg.before === 0 && !pg.loading) {
      pendingScroll = null;
      setScrollTop(0);
    } else if (pendingScroll === 'bottom' && pg.after === 0 && !pg.loading) {
      pendingScroll = null;
      setStuck(true);
      scrollToBottom();
      scheduleFollowUpBottomScroll();
    } else if (untrack(() => stuck()) && pg.after === 0) {
      if (!isUserHolding()) scrollToBottom();
    } else if (seekLanding !== null && !pg.loading) {
      const target = seekLanding;
      seekLanding = null;
      const s = scrollState();
      if (s && viewportInSpacer(s)) setScrollTop(seekLandingTop(s, target, pg.resident));
    } else {
      restoreAnchor();
    }
    if (contentEl && props.pager) {
      const curPx = untrack(() => eventPx());
      const px = measureEventPx(curPx, contentEl.offsetHeight, pg.resident);
      if (px !== curPx) setEventPx(px);
    }
    setAtTop(pg.before === 0 && el.scrollTop <= 4);
    captureAnchor();
    if (!pendingScroll && !pendingMatch) checkNeed();
  };

  const resetFindState = () => {
    findReqGen++;
    findNavGen++;
    findSearched = '';
    findSearchedTools = false;
    findTotal = 0;
    findIndex = -1;
    currentFindMatches = [];
    pendingMatch = null;
    setFindMatches([]);
    setActiveMatch(null);
    setFindLabel('');
  };

  const jumpToLatest = async () => {
    cancelSnap();
    clearSnapping();
    clearSeekTimer();
    cancelFollowUpBottomScroll();
    pendingMatch = null;
    anchor = null;
    setStuck(true);
    const pager = props.pager;
    if (pager && untrack(() => paging().after) > 0) {
      pendingScroll = 'bottom';
      setScrollBottomTick((n) => n + 1);
      await pager.jumpToEnd();
      if (untrack(() => paging().after) > 0) {
        if (pendingScroll === 'bottom') pendingScroll = null;
        return;
      }
    } else {
      pendingScroll = null;
    }
    setScrollBottomTick((n) => n + 1);
    scrollToBottom();
    scheduleFollowUpBottomScroll();
  };

  const jumpToStart = async () => {
    cancelSnap();
    clearSnapping();
    clearSeekTimer();
    cancelFollowUpBottomScroll();
    setStuck(false);
    anchor = null;
    const pager = props.pager;
    if (pager && untrack(() => paging().before) > 0) {
      pendingScroll = 'top';
      await pager.seek(0);
      if (untrack(() => paging().before) > 0 && pendingScroll === 'top') pendingScroll = null;
    } else {
      pendingScroll = null;
    }
    setScrollTop(0);
    setAtTop(untrack(() => paging().before) === 0);
  };

  const openFind = () => {
    setFindOpen(true);
    setTimeout(() => {
      findInputEl?.focus();
      findInputEl?.select();
    });
  };

  const closeFind = () => {
    setFindOpen(false);
    resetFindState();
    scrollerEl?.focus({ preventScroll: true });
  };

  // Expose imperative handle
  onSettled(() => {
    props.handleRef?.({
      jumpToLatest,
      jumpToStart,
      openFind,
      stuck: () => untrack(() => stuck()),
      findOpen: () => untrack(() => findOpen()),
    });
    return () => {
      if (lateTimer) clearTimeout(lateTimer);
      if (copiedTimer) clearTimeout(copiedTimer);
      if (savedTimer) clearTimeout(savedTimer);
      clearSeekTimer();
      cancelSnap();
      clearSnapping();
      cancelFollowUpBottomScroll();
    };
  });

  // Post-render scroll follow / anchor restoration / measure / prefetch
  createEffect(
    () => ({
      items: items(),
      lastTextLen: items().reduce(
        (acc, it) => acc + (it.type === 'assistant' || it.type === 'thought' ? it.text.length : 0),
        0,
      ),
      status: status(),
      paging: paging(),
      geometry: geometry(),
      findNav: findNavTick(),
      scrollBottom: scrollBottomTick(),
      inlineExpand: inlineExpand(),
      drawerTurnKey: drawerTurnKey(),
      mode: app.chatActivityPref.mode(),
      pinned: app.chatActivityPref.tracePinned(),
      openThoughts: openThoughts(),
    }),
    () => {
      // The transcript can be torn down before the microtask runs (the chat it shows was
      // switched or cleared); its props are stale then, so the update is skipped.
      let live = true;
      queueMicrotask(() => {
        if (live) afterUpdate();
      });
      return () => {
        live = false;
      };
    },
  );

  // Measure host width for Trace Drawer docking vs overlay
  onSettled(() => {
    const host = hostEl;
    if (!host) return;
    const syncWidth = () => setHostWidth(host.clientWidth);
    syncWidth();
    const ro = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(syncWidth) : null;
    ro?.observe(host);
    return () => ro?.disconnect();
  });

  // ResizeObserver & user scroll intent listeners on scroller/content
  onSettled(() => {
    const scroller = scrollerEl;
    const channel = channelEl;
    const content = contentEl;
    if (!scroller || !content) return;

    const onLayout = () => keepPinnedToBottom();
    const ro = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(onLayout) : null;
    if (ro) {
      ro.observe(content);
      if (channel) ro.observe(channel);
      ro.observe(scroller);
    }
    content.addEventListener('load', onLayout, true);
    content.addEventListener('animationend', onLayout);

    const beginTouchHold = (clientY: number | null, fromTouchEvent: boolean) => {
      touchActive = true;
      touchFromTouchEvent = fromTouchEvent;
      touchScrolledUp = false;
      lastTouchY = clientY;
      cancelSnap();
      clearSnapping();
      cancelFollowUpBottomScroll();
    };

    const updateTouchMove = (clientY: number) => {
      if (lastTouchY !== null && clientY - lastTouchY > 2) {
        touchScrolledUp = true;
        armUserScrollIntent();
      }
      lastTouchY = clientY;
    };

    const endTouchHold = () => {
      if (!touchActive) return;
      const scrolledUp = touchScrolledUp;
      touchActive = false;
      touchFromTouchEvent = false;
      touchScrolledUp = false;
      lastTouchY = null;
      if (scrolledUp) {
        armUserScrollIntent();
      } else if (untrack(() => stuck())) {
        keepPinnedToBottom();
      }
    };

    const endScrollbarDrag = () => {
      scrollbarDragActive = false;
    };

    const onWheel = (ev: WheelEvent) => {
      if (ev.deltaY < 0) armUserScrollIntent();
    };
    const onPointerDown = (ev: PointerEvent) => {
      if (ev.pointerType === 'touch') {
        if (!touchFromTouchEvent) beginTouchHold(ev.clientY, false);
        return;
      }
      if (ev.target === scroller || ev.button === 1) {
        scrollbarDragActive = true;
        armUserScrollIntent();
      }
    };
    const onPointerMove = (ev: PointerEvent) => {
      if (ev.pointerType === 'touch' && touchActive && !touchFromTouchEvent) {
        updateTouchMove(ev.clientY);
      }
    };
    const onMouseDown = (ev: MouseEvent) => {
      if (touchActive) return;
      if (ev.target === scroller || ev.button === 1) {
        scrollbarDragActive = true;
        armUserScrollIntent();
      }
    };
    const onTouchStart = (ev: TouchEvent) => {
      beginTouchHold(ev.touches[0]?.clientY ?? null, true);
    };
    const onTouchMove = (ev: TouchEvent) => {
      const y = ev.touches[0]?.clientY ?? null;
      if (y !== null) updateTouchMove(y);
    };
    const onPointerUp = (ev: PointerEvent) => {
      if (ev.pointerType === 'touch') {
        if (!touchFromTouchEvent) endTouchHold();
        return;
      }
      endScrollbarDrag();
    };
    const onPointerCancel = (ev: PointerEvent) => {
      if (ev.pointerType === 'touch') return;
      endScrollbarDrag();
    };
    const onMouseUp = () => endScrollbarDrag();
    const onTouchEnd = () => endTouchHold();
    const onWindowBlur = () => {
      endScrollbarDrag();
      endTouchHold();
    };
    const onScrollEnd = () => {
      if (scroller) lastTop = scroller.scrollTop;
      userScrollUntil = 0;
      if (snapping) {
        clearSnapping();
        if (untrack(() => stuck()) && untrack(() => paging().after) === 0 && !isUserHolding()) {
          scrollToBottom();
        }
        return;
      }
      if (snapTimer) {
        cancelSnap();
        performSnapIfNearBottom();
      }
    };

    scroller.addEventListener('wheel', onWheel, { passive: true });
    scroller.addEventListener('pointerdown', onPointerDown, { passive: true });
    scroller.addEventListener('pointermove', onPointerMove, { passive: true });
    scroller.addEventListener('mousedown', onMouseDown, { passive: true });
    scroller.addEventListener('touchstart', onTouchStart, { passive: true });
    scroller.addEventListener('touchmove', onTouchMove, { passive: true });
    scroller.addEventListener('scrollend', onScrollEnd, { passive: true });
    window.addEventListener('pointerup', onPointerUp, { passive: true });
    window.addEventListener('pointercancel', onPointerCancel, { passive: true });
    window.addEventListener('mouseup', onMouseUp, { passive: true });
    window.addEventListener('touchend', onTouchEnd, { passive: true });
    window.addEventListener('touchcancel', onTouchEnd, { passive: true });
    window.addEventListener('blur', onWindowBlur);

    return () => {
      ro?.disconnect();
      content.removeEventListener('load', onLayout, true);
      content.removeEventListener('animationend', onLayout);
      scroller.removeEventListener('wheel', onWheel);
      scroller.removeEventListener('pointerdown', onPointerDown);
      scroller.removeEventListener('pointermove', onPointerMove);
      scroller.removeEventListener('mousedown', onMouseDown);
      scroller.removeEventListener('touchstart', onTouchStart);
      scroller.removeEventListener('touchmove', onTouchMove);
      scroller.removeEventListener('scrollend', onScrollEnd);
      window.removeEventListener('pointerup', onPointerUp);
      window.removeEventListener('pointercancel', onPointerCancel);
      window.removeEventListener('mouseup', onMouseUp);
      window.removeEventListener('touchend', onTouchEnd);
      window.removeEventListener('touchcancel', onTouchEnd);
      window.removeEventListener('blur', onWindowBlur);
    };
  });

  // Reset find & follow state on conversation switch (only when source key or pager identity actually changes)
  let prevConversationKey: string | undefined;
  let prevPager: TranscriptPager | null | undefined;
  createEffect(
    () => ({
      sourceKey: `${props.source?.scope ?? ''}:${props.source?.id ?? ''}`,
      pager: props.pager ?? null,
    }),
    ({ sourceKey, pager }) => {
      if (sourceKey === prevConversationKey && pager === prevPager) return;
      prevConversationKey = sourceKey;
      prevPager = pager;
      resetFindState();
      setInlineExpand(new Map());
      setDrawerTurnKey(null);
      setDrawerDismissed(false);
      cancelSnap();
      clearSnapping();
      clearSeekTimer();
      cancelFollowUpBottomScroll();
      pendingScroll = null;
      anchor = null;
      userScrollUntil = 0;
      touchActive = false;
      touchFromTouchEvent = false;
      touchScrolledUp = false;
      lastTouchY = null;
      scrollbarDragActive = false;
      seenPendingKey = untrack(() => latestPendingPromptKey());
      setStuck(true);
    },
  );

  // Snap to bottom when a newly submitted optimistic prompt appears
  createEffect(
    () => latestPendingPromptKey(),
    (key) => {
      if (!key || key === seenPendingKey) {
        if (!key) seenPendingKey = null;
        return;
      }
      seenPendingKey = key;
      void jumpToLatest();
    },
  );

  // Show skeleton spacers only for fetches slower than LATE_FETCH_MS
  createEffect(
    () => paging().loading,
    (loading) => {
      if (lateTimer) {
        clearTimeout(lateTimer);
        lateTimer = null;
      }
      if (!loading) setLate(false);
      else lateTimer = setTimeout(() => setLate(true), LATE_FETCH_MS);
    },
  );

  const onScroll = () => {
    const el = scrollerEl;
    if (!el) return;
    const now = performance.now();
    const dt = now - lastTime;
    const delta = el.scrollTop - lastTop;
    const wasProgrammatic =
      programmatic && programmaticTop !== null && Math.abs(el.scrollTop - programmaticTop) <= 1;
    if (wasProgrammatic || dt > 400) velocity = 0;
    else if (dt > 0) velocity = velocity * 0.6 + (delta / dt) * 0.4;
    programmatic = false;
    programmaticTop = null;
    lastTop = el.scrollTop;
    lastTime = now;
    if (!wasProgrammatic && !pendingScroll && !pendingMatch) {
      const distance = el.scrollHeight - el.scrollTop - el.clientHeight;
      const atLiveTail = untrack(() => paging().after) === 0;
      const userIntent = hasUserScrollIntent();
      if (!atLiveTail) {
        cancelSnap();
        clearSnapping();
        cancelFollowUpBottomScroll();
        setStuck(false);
      } else if (snapping) {
        if (delta < -1 && userIntent) {
          clearSnapping();
          armUserScrollIntent();
          if (distance > UNSTICK_THRESHOLD_PX) {
            cancelFollowUpBottomScroll();
            setStuck(false);
          }
        } else if (distance <= BOTTOM_EPSILON_PX) {
          clearSnapping();
          setStuck(true);
        }
      } else if (delta < 0) {
        if (userIntent) {
          armUserScrollIntent();
          cancelSnap();
          if (distance > UNSTICK_THRESHOLD_PX) {
            cancelFollowUpBottomScroll();
            setStuck(false);
          }
        } else if (untrack(() => stuck()) && !isUserHolding() && distance > BOTTOM_EPSILON_PX) {
          scheduleFollowUpBottomScroll();
        }
      } else if (delta > 0) {
        if (distance <= BOTTOM_EPSILON_PX) {
          cancelSnap();
          setStuck(true);
        } else if (distance <= SNAP_THRESHOLD_PX) {
          if (!untrack(() => stuck())) scheduleSnap();
          else if (!isUserHolding()) scheduleFollowUpBottomScroll();
        } else if (untrack(() => stuck()) && !isUserHolding()) {
          cancelSnap();
          scheduleFollowUpBottomScroll();
        } else {
          cancelSnap();
        }
      } else if (untrack(() => stuck()) && !isUserHolding() && distance > BOTTOM_EPSILON_PX) {
        scheduleFollowUpBottomScroll();
      }
    }
    setAtTop(untrack(() => paging().before) === 0 && el.scrollTop <= 4);
    captureAnchor();
    if (!pendingMatch) checkNeed();
  };

  const onHostKeyDown = (ev: KeyboardEvent) => {
    if ((ev.key === 'f' || ev.key === 'F') && (ev.metaKey || ev.ctrlKey) && !ev.altKey) {
      ev.preventDefault();
      openFind();
    }
  };

  const onScrollerKeyDown = (ev: KeyboardEvent) => {
    const tag = (ev.target as HTMLElement | null)?.tagName;
    if (tag !== 'INPUT' && tag !== 'TEXTAREA') {
      if (ev.key === 'PageUp' || ev.key === 'ArrowUp' || (ev.key === ' ' && ev.shiftKey)) {
        armUserScrollIntent();
      }
    }
    if (ev.target !== scrollerEl) return;
    if (ev.key === 'Home') {
      ev.preventDefault();
      void jumpToStart();
    } else if (ev.key === 'End') {
      ev.preventDefault();
      void jumpToLatest();
    }
  };

  const localSearch = (
    query: string,
    includeTools: boolean,
  ): { matches: Array<ChatEventMatch & { key?: string }>; total: number } => {
    const q = query.toLowerCase();
    const matches: Array<ChatEventMatch & { key?: string }> = [];
    items().forEach((it, offset) => {
      const seq = 'seqs' in it && it.seqs?.length ? it.seqs[0] : 0;
      if (it.type === 'user' && it.text.toLowerCase().includes(q)) {
        matches.push({ seq, offset, kind: 'user_message', turn_id: it.turnId, key: it.key });
      } else if (it.type === 'assistant' && it.text.toLowerCase().includes(q)) {
        matches.push({ seq, offset, kind: 'message', turn_id: it.turnId, key: it.key });
      } else if (
        includeTools &&
        it.type === 'tool' &&
        [it.call.title, it.call.name, it.call.input, it.call.output].some((v) =>
          v?.toLowerCase().includes(q),
        )
      ) {
        matches.push({ seq, offset, kind: 'tool_call', turn_id: it.turnId, key: it.key });
      }
    });
    return { matches, total: matches.length };
  };

  const showMatch = async (m: ChatEventMatch & { key?: string }) => {
    const nav = ++findNavGen;
    cancelSnap();
    clearSnapping();
    cancelFollowUpBottomScroll();
    setStuck(false);
    anchor = null;
    pendingMatch = { seq: m.seq, key: m.key };
    setActiveMatch({ seq: m.seq, key: m.key });
    const pager = props.pager;
    if (pager && !findItemForMatch(m)) {
      await pager.seek(m.offset);
      if (nav !== findNavGen) return;
    }
    setFindNavTick((n) => n + 1);
  };

  // Turn snapshots (D1): the badges under each turn and a fork's origin.
  const chatIdOf = createMemo(() => (props.source?.scope === 'chats' ? props.source.id : ''));
  const chatSession = createMemo(() => {
    const id = chatIdOf();
    return id ? app.orchestrator.sessions().find((s) => s.id === id) : undefined;
  });
  const turnBusy = createMemo(() => status() === 'working' || status() === 'starting' || status() === 'awaiting_decision');
  createEffect(
    () => chatIdOf(),
    (id) => {
      if (id) app.changes.ensure(id);
    },
  );
  const forkOrigin = createMemo(() => {
    const f = app.changes.snapshotsOf(chatIdOf())?.fork;
    if (!f) return null;
    const from = app.orchestrator.sessions().find((s) => s.id === f.from_chat_id);
    return { ...f, sid: from?.sid ?? '', title: from?.title ?? '' };
  });

  // A turn named in the address (/<chat sid>?turn=<turn id>, Agent Blame's links): older
  // history pages in until the turn is there, then it comes into view, marked a moment.
  const inRouter = useInRouter();
  const [searchParams] = inRouter ? useSearchParams<{ turn?: string }>() : [null];
  const routeParams = inRouter ? useParams<{ sid?: string }>() : null;
  const focusTurn = createMemo(() => {
    const t = searchParams?.turn;
    return typeof t === 'string' ? t : '';
  });
  const routeIsThisChat = createMemo(() => {
    const sid = routeParams?.sid?.toLowerCase();
    const id = chatIdOf();
    return !!sid && !!id && (sid === id.toLowerCase() || sid === chatSession()?.sid.toLowerCase());
  });
  const [focusedTurnKey, setFocusedTurnKey] = createSignal<string | null>(null);
  let focusedFor = '';
  let focusPages = 0;
  const revealTurn = (key: string) => {
    cancelSnap();
    clearSnapping();
    cancelFollowUpBottomScroll();
    setStuck(false);
    anchor = null;
    setFocusedTurnKey(key);
    const go = () => {
      const el = contentEl?.querySelector<HTMLElement>(`[data-turn="${CSS.escape(key)}"]`);
      el?.scrollIntoView({ block: 'start' });
    };
    if (typeof requestAnimationFrame === 'function') requestAnimationFrame(go);
    else go();
    setTimeout(() => setFocusedTurnKey(null), 2400);
  };
  createEffect(
    () => ({ want: focusTurn(), list: turns(), pg: paging(), mine: routeIsThisChat() }),
    ({ want, list, pg, mine }) => {
      if (!want || focusedFor === want) return;
      const t = list.find((x) => x.turnId === want);
      if (t) {
        focusedFor = want;
        focusPages = 0;
        revealTurn(t.key);
        return;
      }
      if (mine && props.pager && pg.before > 0 && pg.loading === null && focusPages < 40) {
        focusPages++;
        void props.pager.loadOlder();
      }
    },
  );

  const stepFind = (delta: -1 | 1) => {
    const list = currentFindMatches;
    if (!list.length) return;
    const n = list.length;
    findIndex = findIndex < 0 ? (delta < 0 ? n - 1 : 0) : (findIndex + delta + n) % n;
    setFindLabel(`${n - findIndex}/${findTotal}`);
    void showMatch(list[findIndex]);
  };

  const runFind = async (reverse: boolean, includeToolsOverride?: boolean) => {
    const q = findQuery().trim();
    if (!q) {
      resetFindState();
      return;
    }
    const includeTools = includeToolsOverride ?? findIncludeTools();
    if (q !== findSearched || includeTools !== findSearchedTools) {
      const req = ++findReqGen;
      findSearched = q;
      findSearchedTools = includeTools;
      setFindLabel('…');
      const pager = props.pager;
      try {
        const res = pager ? await pager.search(q, includeTools) : localSearch(q, includeTools);
        if (req !== findReqGen || !findOpen()) return;
        currentFindMatches = res.matches;
        setFindMatches(res.matches);
        findTotal = res.total;
        findIndex = -1;
        if (!res.matches.length) {
          setFindLabel('0/0');
          setActiveMatch(null);
          pendingMatch = null;
          return;
        }
      } catch {
        if (req !== findReqGen) return;
        findSearched = '';
        setFindLabel('');
        return;
      }
    }
    stepFind(reverse ? 1 : -1);
  };

  const onFindInput = (value: string) => {
    setFindQuery(value);
    if (!value.trim()) resetFindState();
  };

  const toggleFindTools = () => {
    const next = !findIncludeTools();
    setFindIncludeTools(next);
    if (findSearched) {
      findSearched = '';
      if (findQuery().trim()) void runFind(false, next);
    }
  };

  const onFindKeyDown = (ev: KeyboardEvent) => {
    if (ev.key === 'Escape') {
      ev.preventDefault();
      closeFind();
      return;
    }
    if (ev.key !== 'Enter') return;
    ev.preventDefault();
    void runFind(ev.shiftKey);
  };

  const saveSession = async () => {
    const src = props.source;
    if (!src || saving()) return;
    setSaving(true);
    try {
      const res =
        src.scope === 'chats' ? await app.api.saveChat(src.id) : await app.api.saveTask(src.id);
      setSaved(true);
      if (savedTimer) clearTimeout(savedTimer);
      savedTimer = setTimeout(() => {
        savedTimer = null;
        setSaved(false);
      }, 1500);
      app.toast.showSessionSaved(res);
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Could not save session';
      app.toast.showError('Could not save session', msg);
    } finally {
      setSaving(false);
    }
  };

  const onInspectTurn = (t: TurnBlock) => {
    if (wideForDrawer()) {
      if (drawerTurn()?.key === t.key && !app.chatActivityPref.tracePinned()) {
        closeTraceDrawer();
      } else {
        setDrawerDismissed(false);
        setDrawerTurnKey(t.key);
      }
      return;
    }
    const next = !inlineExpanded(t);
    setInlineExpand((m) => new Map(m).set(t.key, next));
  };

  const toggleTraceDrawer = () => {
    if (drawerOpen()) {
      closeTraceDrawer();
      return;
    }
    const latest = latestActivityTurn();
    if (!latest) return;
    setDrawerDismissed(false);
    setDrawerTurnKey(latest.key);
  };

  const closeTraceDrawer = () => {
    setDrawerTurnKey(null);
    if (app.chatActivityPref.tracePinned()) {
      app.chatActivityPref.setTracePinned(false);
    }
    setDrawerDismissed(true);
  };

  const copyTurn = async (t: TurnBlock) => {
    const md = turnMarkdown(t);
    if (!md) return;
    try {
      await copyMarkdown(md);
    } catch {
      return;
    }
    setCopiedTurn(t.key);
    if (copiedTimer) clearTimeout(copiedTimer);
    copiedTimer = setTimeout(() => {
      copiedTimer = null;
      setCopiedTurn((cur) => (cur === t.key ? null : cur));
    }, 1500);
  };

  const toggleThought = (key: string) => {
    setOpenThoughts((s) => {
      const next = new Set(s);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  const openFileFromMarkdown = (path: string, line?: number) => {
    app.fileViewer.open({
      source: props.source ?? null,
      path,
      mode: 'file',
      line,
    });
  };

  const renderItem = (getItem: () => TranscriptItem) => (
    <div
      class={['sy-ti', { 'sy-find-hit': isActiveMatch(getItem()) }]}
      data-key={getItem().key}
      data-find-hit={isActiveMatch(getItem()) ? 'true' : undefined}
    >
      <Contained name="This message" inline>
        <Switch>
          <Match
            when={
              getItem().type === 'user'
                ? (getItem() as Extract<TranscriptItem, { type: 'user' }>)
                : undefined
            }
          >
            {(u) => (
              <div class="flex flex-col items-end gap-1">
                <div
                  class={[
                    'max-w-[85%] rounded-[18px] rounded-br-[6px] bg-[#25272d] px-4 py-2.5 fs-13.5 leading-relaxed text-[#f4f4f5]',
                    { 'opacity-70': !!u().pending },
                  ]}
                  data-testid="user-bubble"
                >
                  <Show when={u().text}>
                    <Show
                      when={hasMarkdownTable(u().text)}
                      fallback={<div class="whitespace-pre-wrap break-words">{u().text}</div>}
                    >
                      <div data-testid="user-markdown">
                        <MarkdownView
                          content={u().text}
                          roots={roots()}
                          knownPaths={knownPaths()}
                          onOpenFile={openFileFromMarkdown}
                        />
                      </div>
                    </Show>
                  </Show>
                  <Show when={u().images?.length}>
                    <div class={{ 'pt-2': !!u().text }} data-testid="user-images">
                      <ChatImages images={u().images ?? []} />
                    </div>
                  </Show>
                  <Show when={nonImageFilesOf(u()).length > 0}>
                    <div class="flex flex-wrap gap-1.5 pt-1.5">
                      <For each={nonImageFilesOf(u())}>
                        {(f) => (
                          <span class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-card)] px-2 py-0.5 fs-11 font-mono-ide text-[var(--sy-text)]">
                            <Icon name="paperclip" size={14} />
                            <Tooltip text={f} wrap>
                              <span class="max-w-[200px] truncate">{basenameOf(f)}</span>
                            </Tooltip>
                          </span>
                        )}
                      </For>
                    </div>
                  </Show>
                </div>
                <Show when={app.chatActivityPref.showTimestamps()}>
                  <ActivityStamp at={u().at} showTime={true} class="pr-1" />
                </Show>
              </div>
            )}
          </Match>

          <Match
            when={
              getItem().type === 'assistant'
                ? (getItem() as Extract<TranscriptItem, { type: 'assistant' }>)
                : undefined
            }
          >
            {(a) => (
              <div
                class={[
                  'fs-13.5 leading-relaxed',
                  {
                    'pl-3 border-l-2 border-[var(--sy-amber)]': questionAnswerKeys().has(a().key),
                  },
                ]}
                data-testid="assistant-message"
                data-streaming={a().streaming ? 'true' : 'false'}
              >
                <Show when={a().text}>
                  <MarkdownView
                    content={a().text}
                    streaming={!!a().streaming}
                    roots={roots()}
                    knownPaths={knownPaths()}
                    onOpenFile={openFileFromMarkdown}
                  />
                </Show>
                <Show when={a().images?.length}>
                  <div class={{ 'mt-2': !!a().text }}>
                    <ChatImages images={a().images ?? []} />
                  </div>
                </Show>
                <Show when={a().streaming}>
                  <span
                    class="inline-block h-3.5 w-1.5 translate-y-0.5 rounded-sm bg-[var(--sy-green)] sy-pulse"
                    aria-hidden="true"
                  />
                </Show>
                <Show when={app.chatActivityPref.showTimestamps() && !a().streaming}>
                  <div class="mt-1">
                    <ActivityStamp at={a().at} endedAt={a().endedAt} showTime={true} showDuration={true} />
                  </div>
                </Show>
              </div>
            )}
          </Match>

          <Match
            when={
              getItem().type === 'thought'
                ? (getItem() as Extract<TranscriptItem, { type: 'thought' }>)
                : undefined
            }
          >
            {(th) => (
              <div class="fs-12">
                <DisclosureButton
                  class="sy-btn sy-btn-sm -ml-2 gap-1.5 text-[var(--sy-text-muted)]"
                  expanded={openThoughts().has(th().key)}
                  onClick={() => toggleThought(th().key)}
                >
                  <Show
                    when={th().streaming}
                    fallback={<Icon name="brain" size={16} />}
                  >
                    <span class="sy-thinking-brain" data-testid="thinking-brain">
                      <Icon name="brain" size={16} />
                    </span>
                  </Show>
                  {th().streaming ? 'Thinking…' : 'Thought'}
                  <ActivityStamp
                    at={th().at}
                    endedAt={th().endedAt}
                    showTime={app.chatActivityPref.showTimestamps()}
                    showDuration={true}
                    class="ml-1"
                  />
                </DisclosureButton>
                <Collapse when={openThoughts().has(th().key)}>
                  <div class="mt-1 border-l-2 border-[var(--sy-hairline)] pl-3 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)] whitespace-pre-wrap break-words">
                    {stripTerminal(th().text)}
                  </div>
                </Collapse>
              </div>
            )}
          </Match>

          <Match
            when={
              getItem().type === 'tool'
                ? (getItem() as Extract<TranscriptItem, { type: 'tool' }>)
                : undefined
            }
          >
            {(t) => (
              <ToolCallCard
                call={t().call}
                startedAt={t().at}
                endedAt={t().endedAt}
                durationMs={t().durationMs}
                children={t().children ?? []}
              />
            )}
          </Match>

          <Match
            when={
              getItem().type === 'plan'
                ? (getItem() as Extract<TranscriptItem, { type: 'plan' }>)
                : undefined
            }
          >
            {(pl) => (
              <div
                class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] px-3.5 py-3"
                data-testid="plan"
              >
                <div class="mb-2 flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">
                  <Icon name="list-todo" size={16} />
                  <span>Plan</span>
                  <Show when={app.chatActivityPref.showTimestamps()}>
                    <ActivityStamp at={pl().at} showTime={true} class="ml-auto normal-case font-normal tracking-normal" />
                  </Show>
                </div>
                <ul class="space-y-1.5">
                  <For each={pl().items} keyed={false}>
                    {(p) => (
                      <li class="flex items-start gap-2 fs-12.5">
                        <span class="mt-0.5 shrink-0">
                          <Switch
                            fallback={
                              <span
                                class="mt-[3px] block h-2.5 w-2.5 rounded-full border border-[var(--sy-text-muted)]"
                                role="img"
                                aria-label="To do"
                              />
                            }
                          >
                            <Match when={p().status === 'completed'}>
                              <span class="text-[var(--sy-green)]" role="img" aria-label="Done">
                                <Icon name="check-circle" size={16} />
                              </span>
                            </Match>
                            <Match when={p().status === 'in_progress'}>
                              <span
                                class="sy-spinner text-[var(--sy-blue)] mt-0.5"
                                style={{ width: '11px', height: '11px' }}
                                role="img"
                                aria-label="In progress"
                              />
                            </Match>
                          </Switch>
                        </span>
                        <span
                          class={[
                            'min-w-0 break-words',
                            {
                              'text-[var(--sy-text-muted)] line-through':
                                p().status === 'completed',
                            },
                          ]}
                        >
                          {p().text}
                        </span>
                      </li>
                    )}
                  </For>
                </ul>
              </div>
            )}
          </Match>

          <Match
            when={
              getItem().type === 'elicitation'
                ? (getItem() as Extract<TranscriptItem, { type: 'elicitation' }>)
                : undefined
            }
          >
            {(el) => (
              <div class="space-y-1">
                <ElicitationCard item={el()} onAnswer={(ans) => props.onAnswer?.(ans)} />
                <Show when={app.chatActivityPref.showTimestamps() || el().endedAt || el().durationMs !== undefined}>
                  <div class="pl-1">
                    <ActivityStamp
                      at={el().at}
                      endedAt={el().endedAt}
                      durationMs={el().durationMs}
                      showTime={app.chatActivityPref.showTimestamps()}
                      showDuration={true}
                    />
                  </div>
                </Show>
              </div>
            )}
          </Match>

          <Match
            when={
              getItem().type === 'error'
                ? (getItem() as Extract<TranscriptItem, { type: 'error' }>)
                : undefined
            }
          >
            {(err) => (
              <ErrorCard
                error={err().error}
                agent={props.agent}
                accountLabel={props.accountLabel}
                accountId={props.accountId}
                alternatives={props.alternatives}
                onRetry={() => props.onRetry?.()}
                onSwitchAccount={(a) => props.onSwitchAccount?.(a)}
                onKeepWaiting={() => props.onKeepWaiting?.(err().key)}
                onStop={() => props.onStop?.()}
              />
            )}
          </Match>

          <Match
            when={
              getItem().type === 'notice'
                ? (getItem() as Extract<TranscriptItem, { type: 'notice' }>)
                : undefined
            }
          >
            {(n) => (
              <Show
                when={n().switched}
                fallback={
                  <div
                    class="flex min-w-0 items-start gap-1.5 fs-11.5 text-[var(--sy-text-muted)]"
                    role="note"
                    data-testid="chat-notice"
                  >
                    <Icon name="info" size={16} class="mt-[2px] shrink-0" />
                    <span class="min-w-0 flex-1 break-words">{n().text}</span>
                    <Show when={app.chatActivityPref.showTimestamps()}>
                      <ActivityStamp at={n().at} showTime={true} class="mt-[2px]" />
                    </Show>
                  </div>
                }
              >
                {(sw) => <MachineSwitchDivider detail={sw()} text={n().text} />}
              </Show>
            )}
          </Match>
        </Switch>
      </Contained>
    </div>
  );

  return (
    <TranscriptHostContext value={{ source: () => props.source ?? null }}>
      <div
        ref={(el) => {
          hostEl = el;
        }}
        class={['flex relative min-h-0 group/transcript', props.class]}
        data-testid="chat-transcript"
        data-resident-events={paging().resident}
        data-paged-before={paging().before}
        data-paged-after={paging().after}
        onKeyDown={onHostKeyDown}
      >
        <div class="relative flex-1 min-w-0 h-full">
          <div
            ref={(el) => {
              scrollerEl = el;
            }}
            class="sy-chat-scale sy-chat-gutter sy-transcript-scroller h-full overflow-y-auto overflow-x-hidden pt-6 pb-0 [overflow-anchor:none] outline-none"
            role="log"
            tabindex={0}
            aria-label="Conversation"
            aria-live="polite"
            aria-relevant="additions"
            aria-busy={status() === 'working' || paging().loading !== null ? 'true' : 'false'}
            onScroll={onScroll}
            onKeyDown={onScrollerKeyDown}
          >
            <div
              ref={(el) => {
                channelEl = el;
              }}
              class={['sy-chat-channel min-w-0', { 'pb-12': paging().after === 0 }]}
              data-testid="transcript-channel"
            >
              <div
                aria-hidden="true"
                data-testid="transcript-spacer-top"
                style={{ height: `${geometry().topPx}px` }}
                class={{ 'sy-transcript-skeleton': late() }}
              />

              <div
                ref={(el) => {
                  contentEl = el;
                }}
                class="space-y-4"
                data-transcript-content=""
              >
                <Show when={forkOrigin() && paging().before === 0 ? forkOrigin() : null}>
                  {(f) => (
                    <p
                      class="flex items-start gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12 leading-relaxed text-[var(--sy-text-muted)]"
                      data-testid="transcript-forked-from"
                      role="note"
                    >
                      <Icon name="git-branch" size={16} />
                      <span>
                        Forked from{' '}
                        <Show when={f().sid} fallback={'another chat'}>
                          <a class="underline" href={safeHttpUrl(`/work/${f().sid}`)}>
                            {f().title || displayId(f().sid)}
                          </a>
                        </Show>{' '}
                        at the end of turn {f().from_seq}
                        {f().native ? '; its agent session came along.' : '; the conversation up to it was replayed.'}
                      </span>
                    </p>
                  )}
                </Show>

                <Show when={props.compactedAt && paging().before === 0}>
                  <p
                    class="flex items-start gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12 leading-relaxed text-[var(--sy-text-muted)]"
                    data-testid="transcript-compacted"
                    role="note"
                  >
                    <Icon name="info" size={16} />
                    <span>{compactedText()}</span>
                  </p>
                </Show>

                <For each={turns()} keyed={(t) => t.key}>
                  {(t, idx) => (
                    <section
                      class={['sy-turn space-y-4', { 'sy-turn-next': idx() > 0, 'sy-turn-focus': focusedTurnKey() === t().key }]}
                      data-testid="turn"
                      data-turn={t().key}
                      data-turn-id={t().turnId || undefined}
                      aria-label={turnLabelOf(t())}
                    >
                      <Show when={dayDividerLabelFor(turns(), idx())}>
                        {(dayLabel) => (
                          <div
                            class="flex items-center gap-3 py-1 fs-11 font-medium text-[var(--sy-text-muted)]"
                            role="separator"
                            data-testid="day-divider"
                          >
                            <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
                            <span>{dayLabel()}</span>
                            <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
                          </div>
                        )}
                      </Show>
                      <Show when={t().prompt}>
                        {(pr) => renderItem(() => pr())}
                      </Show>

                      <Show when={hasActivityInTurn(t())}>
                        <div class="sy-ti" data-key={`work:${t().key}`}>
                          <TurnActivity
                            turn={t()}
                            active={isActiveActivity(t())}
                            subtitle={isActiveActivity(t()) ? subtitle() : ''}
                            isThinking={isActiveActivity(t()) && isThinking()}
                            expanded={isTurnExpanded(t())}
                            deduplicatePreview={drawerOpen()}
                            onInspect={() => onInspectTurn(t())}
                            onExpandPreview={closeTraceDrawer}
                          />
                        </div>
                        <Show when={!inlineExpanded(t()) && foldedToolImagesOf(t()).length > 0}>
                          <div class="sy-ti" data-key={`work-images:${t().key}`}>
                            <ChatImages images={foldedToolImagesOf(t())} />
                          </div>
                        </Show>
                      </Show>

                      <For each={t().work} keyed={(it) => it.key}>
                        {(it) => (
                          <Show
                            when={
                              !hasActivityInTurn(t()) ||
                              !isFoldable(it()) ||
                              inlineExpanded(t())
                            }
                          >
                            {renderItem(() => it())}
                          </Show>
                        )}
                      </For>

                      <Show when={t().answer}>
                        {(ans) => renderItem(() => ans())}
                      </Show>

                      <For each={t().after} keyed={(it) => it.key}>
                        {(it) => renderItem(() => it())}
                      </For>

                      <Show when={t().done}>
                        <div
                          class="sy-ti flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]"
                          data-key={t().end?.key ?? `foot:${t().key}`}
                          data-testid="turn-end"
                        >
                          <Show when={t().end}>
                            {(e) => (
                              <>
                                <Show when={questionTurnKeys().has(t().key)}>
                                  <Show
                                    when={openProseQuestion()}
                                    fallback={
                                      <span
                                        class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-amber-soft)] ring-1 ring-inset ring-[var(--sy-amber-border)] px-2 py-0.5 font-medium text-[var(--sy-amber-fg)]"
                                        data-testid="replied-question"
                                      >
                                        <Icon name="question" size={14} />
                                        Replied with a question
                                      </span>
                                    }
                                  >
                                    {(pq) => (
                                      <button
                                        type="button"
                                        class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-amber-soft)] ring-1 ring-inset ring-[var(--sy-amber-border)] px-2 py-0.5 font-medium text-[var(--sy-amber-fg)] hover:bg-[var(--sy-amber-soft-hover)] hover:text-[var(--sy-amber-fg-hover)] cursor-pointer sy-focusable"
                                        data-testid="replied-question"
                                        onClick={() => app.questions.open(pq().id)}
                                      >
                                        <Icon name="question" size={14} />
                                        Replied with a question
                                      </button>
                                    )}
                                  </Show>
                                </Show>

                                <Switch>
                                  <Match when={e().stopReason === 'cancelled'}>
                                    <span>Stopped</span>
                                  </Match>
                                  <Match when={e().stopReason === 'max_tokens'}>
                                    <span>Stopped at the output limit</span>
                                  </Match>
                                  <Match when={e().stopReason === 'refusal'}>
                                    <span>The agent declined</span>
                                  </Match>
                                  <Match when={e().stopReason === 'error'}>
                                    <span>Ended with an error</span>
                                  </Match>
                                  <Match when={e().stopReason === 'inferred_idle'}>
                                    <span>Stopped without saying so</span>
                                  </Match>
                                </Switch>

                                <Show when={e().usage}>
                                  {(u) => (
                                    <span class="font-mono-ide" data-testid="usage">
                                      {usageLine(u())}
                                    </span>
                                  )}
                                </Show>
                              </>
                            )}
                          </Show>

                          <Show when={chatIdOf() && t().turnId}>
                            <Contained name="This turn's changes" inline>
                              <TurnChanges
                                chatId={chatIdOf()}
                                turnId={t().turnId}
                                busy={turnBusy()}
                                machineId={chatSession()?.worker_id}
                              />
                            </Contained>
                          </Show>

                          <Show when={!hasActivityInTurn(t()) && turnDuration(t())}>
                            <span class="font-mono-ide tabular-nums" data-testid="turn-duration">
                              {turnDuration(t())}
                            </span>
                          </Show>

                          <Show when={turnTimeOf(t(), app.chatActivityPref.showTimestamps())}>
                            {(tt) => (
                              <Tooltip text={tt().full} wrap>
                                <time
                                  class="font-mono-ide tabular-nums"
                                  datetime={t().endedAt || t().startedAt}
                                  title={tt().full}
                                >
                                  {tt().text}
                                </time>
                              </Tooltip>
                            )}
                          </Show>

                          <Show when={copyableTurn(t())}>
                            <button
                              type="button"
                              class="ml-auto inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text-secondary)] cursor-pointer sy-focusable"
                              data-testid="turn-copy"
                              aria-label={
                                copiedTurn() === t().key
                                  ? 'Answer copied'
                                  : 'Copy this answer as markdown'
                              }
                              title="Copy this answer (markdown)"
                              onClick={() => void copyTurn(t())}
                            >
                              <Icon
                                name={copiedTurn() === t().key ? 'check' : 'copy'}
                                size={14}
                              />
                              <span aria-live="polite">
                                {copiedTurn() === t().key ? 'Copied' : 'Copy'}
                              </span>
                            </button>
                          </Show>
                        </div>
                      </Show>
                    </section>
                  )}
                </For>

                <Switch>
                  <Match
                    when={
                      paging().after === 0 &&
                      status() === 'working' &&
                      !hasStreaming() &&
                      !hasActiveTurnActivity()
                    }
                  >
                    <div
                      class="flex items-center gap-2 min-w-0 fs-12 text-[var(--sy-text-muted)]"
                      data-testid="working-indicator"
                    >
                      <Switch
                        fallback={
                          <span class="sy-working-wrench" data-testid="working-wrench">
                            <Icon name="wrench" size={15} />
                          </span>
                        }
                      >
                        <Match when={isThinking()}>
                          <span class="sy-thinking-brain" data-testid="thinking-brain">
                            <Icon name="brain" size={16} />
                          </span>
                        </Match>
                        <Match when={isSpeaking()}>
                          <span class="sy-writing-pen" data-testid="writing-pen">
                            <Icon name="edit" size={15} />
                          </span>
                        </Match>
                        <Match when={subtitle() === 'Waiting on sub-agents'}>
                          <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
                        </Match>
                      </Switch>
                      <Tooltip text={subtitle() || 'Working…'} wrap whenTruncated triggerClass="min-w-0">
                        <span class="min-w-0 truncate">{subtitle() || 'Working…'}</span>
                      </Tooltip>
                    </div>
                  </Match>
                  <Match when={paging().after === 0 && status() === 'starting'}>
                    <div
                      class="flex items-center gap-2 min-w-0 fs-12 text-[var(--sy-text-muted)]"
                      data-testid="starting-indicator"
                    >
                      <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
                      <Tooltip
                        text={`Starting ${props.accountLabel || props.agent || 'the agent'}…`}
                        wrap
                        whenTruncated
                        triggerClass="min-w-0"
                      >
                        <span class="min-w-0 truncate">
                          Starting {props.accountLabel || props.agent || 'the agent'}…
                        </span>
                      </Tooltip>
                    </div>
                  </Match>
                </Switch>

                <Show when={paging().after === 0}>
                  <For each={pendingCards()} keyed={(el) => el.key}>
                    {(el) => (
                      <div data-flip-id={`pending:${el().key}`}>
                        <ElicitationCard
                          item={el()}
                          onAnswer={(ans) => props.onAnswer?.(ans)}
                        />
                      </div>
                    )}
                  </For>
                </Show>
              </div>

              <div
                aria-hidden="true"
                data-testid="transcript-spacer-bottom"
                style={{ height: `${geometry().bottomPx}px` }}
                class={{ 'sy-transcript-skeleton': late() }}
              />
            </div>
          </div>

          <Show when={items().length > 0 || paging().before > 0 || findOpen()}>
            <div
              class={[
                'absolute top-2 right-3 z-20 flex items-center gap-1 opacity-60 transition-opacity group-hover/transcript:opacity-100 focus-within:opacity-100',
                { 'opacity-100': findOpen() },
              ]}
              role="toolbar"
              aria-label="Conversation"
            >
              <Show when={findOpen()}>
                <div
                  class="flex items-center gap-1 rounded-md border border-[var(--sy-hairline)] bg-[var(--sy-surface-2)] px-2 py-0.5 shadow-[var(--sy-shadow-popover)]"
                  data-testid="chat-find-bar"
                  role="search"
                  aria-label="Find in conversation"
                >
                  <input
                    ref={(el) => {
                      findInputEl = el;
                    }}
                    type="text"
                    class="w-44 bg-transparent fs-12 text-[var(--sy-text)] outline-none placeholder:text-[var(--sy-text-muted)]"
                    placeholder="Find in conversation"
                    data-testid="chat-find-input"
                    aria-label="Find in conversation"
                    value={findQuery()}
                    onInput={(ev) => onFindInput(ev.currentTarget.value)}
                    onKeyDown={onFindKeyDown}
                  />
                  <span
                    class="fs-11 font-mono-ide tabular-nums text-[var(--sy-text-muted)] min-w-9 text-right"
                    data-testid="chat-find-count"
                    aria-live="polite"
                  >
                    {findLabel()}
                  </span>
                  <button
                    type="button"
                    class={[
                      'rounded px-1.5 py-0.5 fs-10 font-medium transition-colors cursor-pointer sy-focusable',
                      findIncludeTools()
                        ? 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]'
                        : 'text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)]',
                    ]}
                    data-testid="chat-find-tools"
                    aria-pressed={findIncludeTools() ? 'true' : 'false'}
                    title="Include tool calls and output"
                    onClick={toggleFindTools}
                  >
                    Tools
                  </button>
                  <button
                    type="button"
                    class="sy-icon-btn sy-icon-btn-sm"
                    data-testid="chat-find-prev"
                    aria-label="Previous match"
                    title="Previous match (Enter)"
                    disabled={findMatches().length === 0}
                    onClick={() => stepFind(-1)}
                  >
                    <Icon name="chevron-down" size={13} class="rotate-180" />
                  </button>
                  <button
                    type="button"
                    class="sy-icon-btn sy-icon-btn-sm"
                    data-testid="chat-find-next"
                    aria-label="Next match"
                    title="Next match (Shift+Enter)"
                    disabled={findMatches().length === 0}
                    onClick={() => stepFind(1)}
                  >
                    <Icon name="chevron-down" size={13} />
                  </button>
                  <button
                    type="button"
                    class="sy-icon-btn sy-icon-btn-sm"
                    data-testid="chat-find-close"
                    aria-label="Close find"
                    title="Close find"
                    onClick={closeFind}
                  >
                    <Icon name="x" size={14} />
                  </button>
                </div>
              </Show>

              <Show when={!atTop()}>
                <button
                  type="button"
                  class="sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]"
                  data-testid="jump-start"
                  aria-label="Jump to the first message"
                  title="Jump to the first message (Home)"
                  onClick={() => void jumpToStart()}
                >
                  <Icon name="arrow-up" size={16} />
                </button>
              </Show>

              <Show when={latestActivityTurn()}>
                <button
                  type="button"
                  class={[
                    'sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]',
                    { 'text-[var(--sy-blue)]': drawerOpen() },
                  ]}
                  data-testid="trace-drawer-toggle"
                  aria-pressed={drawerOpen() ? 'true' : 'false'}
                  aria-label={drawerOpen() ? 'Close work trace drawer' : 'Open work trace drawer'}
                  title={drawerOpen() ? 'Close work trace drawer' : 'Open work trace drawer'}
                  onClick={toggleTraceDrawer}
                >
                  <Icon name={drawerOpen() ? 'sidebar-right-on' : 'sidebar-right'} size={16} />
                </button>
              </Show>

              <button
                type="button"
                class="sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]"
                data-testid="chat-find-open"
                aria-label="Find in conversation"
                title={`Find in conversation (${findShortcut})`}
                onClick={openFind}
              >
                <Icon name="search" size={16} />
              </button>

              <Show when={props.source}>
                <button
                  type="button"
                  class="sy-icon-btn sy-icon-btn-sm bg-[var(--sy-surface-2)]"
                  data-testid="save-session"
                  aria-label={saved() ? 'Session saved' : 'Save session'}
                  title={
                    saving()
                      ? 'Saving…'
                      : saved()
                        ? 'Saved'
                        : 'Save session to ~/.syre/sessions'
                  }
                  disabled={saving()}
                  onClick={() => void saveSession()}
                >
                  <Icon name={saved() ? 'check' : 'save'} size={16} />
                </button>
              </Show>
            </div>
          </Show>

          <Show when={!stuck()}>
            <button
              type="button"
              class="absolute bottom-3 left-1/2 -translate-x-1/2 sy-btn sy-btn-sm bg-[var(--sy-surface-3)] text-[var(--sy-text)] shadow-[var(--sy-shadow-popover)] rounded-full"
              data-testid="jump-latest"
              onClick={() => void jumpToLatest()}
            >
              <Icon name="arrow-down" size={16} />
              Jump to latest
            </button>
          </Show>
        </div>

        <Show when={drawerTurn()}>
          {(dt) => (
            <>
              <Show when={!wideForDrawer()}>
                <div
                  class="absolute inset-0 z-20 bg-black/30"
                  aria-hidden="true"
                  data-testid="trace-drawer-backdrop"
                  onClick={closeTraceDrawer}
                />
              </Show>
              <TurnTraceDrawer
                turn={dt()}
                active={isActiveActivity(dt())}
                subtitle={isActiveActivity(dt()) ? subtitle() : ''}
                isThinking={isActiveActivity(dt()) && isThinking()}
                overlay={!wideForDrawer()}
                onClose={closeTraceDrawer}
              />
            </>
          )}
        </Show>
      </div>
    </TranscriptHostContext>
  );
}

export default ChatTranscript;
