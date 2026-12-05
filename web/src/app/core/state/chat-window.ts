/**
 * The hot window of a chat's event log (SYR-HXACJ): a contiguous run of events kept in
 * browser memory, with counts of the stored events above and below it that are paged
 * out. Pure functions; AgentChatStore keeps one window per open chat.
 */
import { AgentChatEvent } from '../models/agent-chat.models';

/** Events fetched per page when scrolling. */
export const CHAT_CHUNK = 100;
/** Events kept hot around the viewport. */
export const CHAT_HOT_EVENTS = 400;
/** Extra events allowed above the hot window, so a page can load before it is evicted. */
export const CHAT_PREFETCH_EVENTS = 200;
/** The most events a chat tab holds; past this the far end is paged out. */
export const CHAT_MAX_RESIDENT = CHAT_HOT_EVENTS + CHAT_PREFETCH_EVENTS;

/** A chat's resident events and the stored events paged out on either side. */
export interface ChatWindow {
  /** Contiguous stored events in seq order. */
  events: AgentChatEvent[];
  /** Stored events older than events[0]. */
  before: number;
  /** Stored events newer than the last resident one (0 = following the live tail). */
  after: number;
}

/** One page from GET /api/chats/{id}/events: its events, where it sits, and the total. */
export interface ChatEventsPage {
  events: AgentChatEvent[];
  /** Position of events[0] in the whole history. */
  offset: number;
  history: { first_seq: number; last_seq: number; total: number };
}

export function emptyWindow(): ChatWindow {
  return { events: [], before: 0, after: 0 };
}

/** Every stored event of the chat, resident or not. */
export function windowTotal(w: ChatWindow): number {
  return w.before + w.events.length + w.after;
}

export function firstSeq(w: ChatWindow): number {
  return w.events[0]?.seq ?? 0;
}

export function lastSeq(w: ChatWindow): number {
  return w.events[w.events.length - 1]?.seq ?? 0;
}

/** A window that is exactly this page (open at the tail, or a seek). */
export function windowFromPage(p: ChatEventsPage): ChatWindow {
  const events = sortedUnique(p.events);
  return {
    events,
    before: p.offset,
    after: Math.max(0, p.history.total - p.offset - events.length),
  };
}

/** Adds an older page above the window; events already resident are skipped. */
export function prependPage(w: ChatWindow, p: ChatEventsPage): ChatWindow {
  const top = firstSeq(w);
  const older = sortedUnique(p.events).filter((e) => !w.events.length || e.seq < top);
  // Nothing older came back: the window starts at the beginning.
  if (!older.length) return { ...w, before: 0 };
  return { ...w, events: [...older, ...w.events], before: p.offset };
}

/** Adds a newer page below the window and recounts what is still below it. */
export function appendPage(w: ChatWindow, p: ChatEventsPage): ChatWindow {
  const bottom = lastSeq(w);
  const newer = sortedUnique(p.events).filter((e) => e.seq > bottom);
  const events = [...w.events, ...newer];
  const end = newer.length ? p.offset + p.events.length : p.offset;
  return { ...w, events, after: Math.max(0, p.history.total - end) };
}

/** Appends one live event to a window that follows the tail. */
export function appendLive(w: ChatWindow, ev: AgentChatEvent): ChatWindow {
  if (ev.seq <= lastSeq(w)) return w;
  return { ...w, events: [...w.events, ev] };
}

/**
 * Pages out the end of the window farther from the viewport until it holds at most max
 * events. focus is the viewport's position in the window (0 = top, 1 = bottom). It trims
 * a chunk below max, so a stream of live events refolds once per chunk, not per event.
 */
export function trimWindow(
  w: ChatWindow,
  focus: number,
  max = CHAT_MAX_RESIDENT,
  chunk = CHAT_CHUNK,
  keep?: 'top' | 'bottom',
): ChatWindow {
  const n = w.events.length;
  if (n <= max) return w;
  const drop = n - Math.max(1, max - chunk);
  const at = Math.round(clamp(focus, 0, 1) * n);
  const dropTop = keep === 'bottom' ? true : keep === 'top' ? false : at >= n - at;
  if (dropTop) {
    return { events: w.events.slice(drop), before: w.before + drop, after: w.after };
  }
  return { events: w.events.slice(0, n - drop), before: w.before, after: w.after + drop };
}

/** The offset to fetch so the viewport's target event lands inside the new window. */
export function seekOffset(target: number, total: number, limit = CHAT_HOT_EVENTS): number {
  const start = Math.round(target) - Math.floor(limit / 2);
  return clamp(start, 0, Math.max(0, total - limit));
}

function sortedUnique(evs: AgentChatEvent[]): AgentChatEvent[] {
  const out = [...evs].sort((a, b) => a.seq - b.seq);
  return out.filter((e, i) => i === 0 || e.seq !== out[i - 1].seq);
}

function clamp(v: number, lo: number, hi: number): number {
  return Math.min(hi, Math.max(lo, v));
}

// --- scroll geometry -----------------------------------------------------------------

/** Pixel height of an event when nothing is measured yet. */
export const DEFAULT_EVENT_PX = 48;

/** The spacers that stand in for paged-out events, and the loaded content between them. */
export interface WindowGeometry {
  topPx: number;
  bottomPx: number;
}

export function windowGeometry(before: number, after: number, eventPx: number): WindowGeometry {
  return { topPx: Math.round(before * eventPx), bottomPx: Math.round(after * eventPx) };
}

/**
 * A new per-event height estimate from the loaded content, smoothed so one tall chunk
 * does not swing the spacers. Returns prev when there is too little to measure.
 */
export function measureEventPx(prev: number, contentPx: number, residentEvents: number): number {
  if (residentEvents < 20 || contentPx <= 0) return prev;
  const v = clamp(contentPx / residentEvents, 8, 600);
  return Math.abs(v - prev) / prev < 0.05 ? prev : prev * 0.5 + v * 0.5;
}

/** What the viewport needs from the store, given where it is. */
export type ScrollNeed = 'none' | 'older' | 'newer' | 'seek';

export interface ScrollState {
  scrollTop: number;
  clientHeight: number;
  /** Top of the loaded content (the top spacer's height). */
  contentTop: number;
  contentHeight: number;
  before: number;
  after: number;
  /** Scroll speed in px/ms, negative while moving up. */
  velocity: number;
}

/** Screens of loaded content kept ahead of the viewport before a page is fetched. */
export const PREFETCH_SCREENS = 2;
/** How far ahead (ms of travel at the current speed) a fetch must start to arrive in time. */
export const PREFETCH_LEAD_MS = 600;

/**
 * Decides whether to fetch: a page above or below when the viewport is within a few
 * screens (more when scrolling fast toward it) of the loaded edge, or a seek when the
 * viewport is wholly inside a spacer (a thumb drag or jump far past the loaded range).
 */
export function scrollNeed(s: ScrollState): ScrollNeed {
  const top = s.scrollTop;
  const bottom = s.scrollTop + s.clientHeight;
  const contentBottom = s.contentTop + s.contentHeight;
  if ((s.before > 0 && bottom < s.contentTop) || (s.after > 0 && top > contentBottom))
    return 'seek';
  const ahead = (dir: number) =>
    s.clientHeight * PREFETCH_SCREENS + Math.max(0, dir * s.velocity) * PREFETCH_LEAD_MS;
  const needOlder = s.before > 0 && top - s.contentTop < ahead(-1);
  const needNewer = s.after > 0 && contentBottom - bottom < ahead(1);
  if (needOlder && needNewer) {
    if (s.velocity < 0) return 'older';
    if (s.velocity > 0) return 'newer';
    return 'none';
  }
  if (needOlder) return 'older';
  if (needNewer) return 'newer';
  return 'none';
}

/** The event index (in the whole history) at the viewport's middle, while it is in a spacer. */
export function seekTarget(s: ScrollState, eventPx: number, resident: number): number {
  const mid = s.scrollTop + s.clientHeight / 2;
  if (mid < s.contentTop) return Math.max(0, Math.floor(mid / eventPx));
  const below = mid - s.contentTop - s.contentHeight;
  return s.before + resident + Math.max(0, Math.floor(below / eventPx));
}

/**
 * Where a seek lands once its window has loaded: the scrollTop that puts the sought event
 * at the viewport's middle. The spacer above the window is sized from an estimated event
 * height, which the loaded content corrects, so the scrollTop of the drag can end up
 * short of the loaded content or past it: a blank screen with nothing left to fetch.
 */
export function seekLandingTop(s: ScrollState, target: number, resident: number): number {
  const at = resident > 0 ? clamp((target - s.before) / resident, 0, 1) : 0;
  return Math.max(0, Math.round(s.contentTop + at * s.contentHeight - s.clientHeight / 2));
}

/** Whether the viewport shows none of the loaded content. */
export function viewportInSpacer(s: ScrollState): boolean {
  return s.scrollTop + s.clientHeight <= s.contentTop || s.scrollTop >= s.contentTop + s.contentHeight;
}

/** The viewport's position within the loaded content, 0 (top) to 1 (bottom). */
export function viewportFocus(s: ScrollState): number {
  if (s.contentHeight <= 0) return 1;
  return clamp((s.scrollTop + s.clientHeight / 2 - s.contentTop) / s.contentHeight, 0, 1);
}

/**
 * The scrollTop that puts an anchor element back where it was: the element was at
 * offsetBefore from the viewport top and is now at offsetNow.
 */
export function anchoredScrollTop(
  scrollTop: number,
  offsetBefore: number,
  offsetNow: number,
): number {
  return Math.max(0, scrollTop + (offsetNow - offsetBefore));
}
