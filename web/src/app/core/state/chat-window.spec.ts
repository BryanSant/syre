import { describe, expect, it } from 'vitest';
import { AgentChatEvent } from '../models/agent-chat.models';
import {
  CHAT_CHUNK,
  CHAT_MAX_RESIDENT,
  ChatEventsPage,
  ChatWindow,
  ScrollState,
  anchoredScrollTop,
  appendLive,
  appendPage,
  measureEventPx,
  prependPage,
  scrollNeed,
  seekLandingTop,
  seekOffset,
  seekTarget,
  trimWindow,
  viewportFocus,
  viewportInSpacer,
  windowFromPage,
  windowGeometry,
  windowTotal,
} from './chat-window';

const e = (seq: number): AgentChatEvent => ({ chat_id: 'c', seq, kind: 'notice', at: '' });
const range = (from: number, to: number) =>
  Array.from({ length: to - from + 1 }, (_, i) => e(from + i));
const page = (events: AgentChatEvent[], offset: number, total: number): ChatEventsPage => ({
  events,
  offset,
  history: { first_seq: 1, last_seq: total, total },
});
const seqs = (w: ChatWindow) => w.events.map((x) => x.seq);

describe('chat window', () => {
  it('builds a window from a page and counts what is paged out', () => {
    const w = windowFromPage(page(range(4601, 5000), 4600, 5000));
    expect(w.before).toBe(4600);
    expect(w.after).toBe(0);
    expect(windowTotal(w)).toBe(5000);
  });

  it('prepends older pages, skipping events already resident, and stops at the start', () => {
    let w = windowFromPage(page(range(201, 300), 200, 300));
    w = prependPage(w, page(range(101, 205), 100, 300));
    expect(seqs(w)[0]).toBe(101);
    expect(seqs(w).length).toBe(200);
    expect(w.before).toBe(100);
    w = prependPage(w, page([], 300, 300));
    expect(w.before).toBe(0);
  });

  it('appends newer pages and recounts what is left below', () => {
    let w: ChatWindow = { events: range(1, 100), before: 0, after: 400 };
    w = appendPage(w, page(range(101, 200), 100, 500));
    expect(seqs(w).at(-1)).toBe(200);
    expect(w.after).toBe(300);
    w = appendPage(w, page([], 500, 500));
    expect(w.after).toBe(0);
  });

  it('appends live events once', () => {
    let w: ChatWindow = { events: range(1, 3), before: 0, after: 0 };
    w = appendLive(w, e(4));
    expect(appendLive(w, e(4))).toBe(w);
    expect(seqs(w)).toEqual([1, 2, 3, 4]);
  });

  it('trims the end farther from the viewport, a chunk under the cap', () => {
    const big: ChatWindow = { events: range(1, CHAT_MAX_RESIDENT + 1), before: 1000, after: 50 };
    const nearBottom = trimWindow(big, 0.9);
    expect(nearBottom.events.length).toBe(CHAT_MAX_RESIDENT - CHAT_CHUNK);
    expect(nearBottom.events.at(-1)?.seq).toBe(CHAT_MAX_RESIDENT + 1);
    expect(nearBottom.before).toBe(1000 + CHAT_CHUNK + 1);
    expect(windowTotal(nearBottom)).toBe(windowTotal(big));

    const nearTop = trimWindow(big, 0.1);
    expect(nearTop.events[0].seq).toBe(1);
    expect(nearTop.after).toBe(50 + CHAT_CHUNK + 1);
    expect(windowTotal(nearTop)).toBe(windowTotal(big));

    const small: ChatWindow = { events: range(1, 10), before: 0, after: 0 };
    expect(trimWindow(small, 0)).toBe(small);

    // Explicit keep prevents evicting the end that was just fetched, regardless of focus.
    const keptTop = trimWindow(big, 1, CHAT_MAX_RESIDENT, CHAT_CHUNK, 'top');
    expect(keptTop.events[0].seq).toBe(1);
    expect(keptTop.before).toBe(1000);
    expect(keptTop.after).toBe(50 + CHAT_CHUNK + 1);

    const keptBottom = trimWindow(big, 0, CHAT_MAX_RESIDENT, CHAT_CHUNK, 'bottom');
    expect(keptBottom.events.at(-1)?.seq).toBe(CHAT_MAX_RESIDENT + 1);
    expect(keptBottom.before).toBe(1000 + CHAT_CHUNK + 1);
    expect(keptBottom.after).toBe(50);
  });

  it('centres a seek on its target, clamped to the history', () => {
    expect(seekOffset(0, 5000, 400)).toBe(0);
    expect(seekOffset(2500, 5000, 400)).toBe(2300);
    expect(seekOffset(4990, 5000, 400)).toBe(4600);
    expect(seekOffset(10, 50, 400)).toBe(0);
  });
});

describe('scroll geometry', () => {
  const base: ScrollState = {
    scrollTop: 0,
    clientHeight: 800,
    contentTop: 0,
    contentHeight: 16000,
    before: 0,
    after: 0,
    velocity: 0,
  };

  it('sizes the spacers from the paged-out counts', () => {
    expect(windowGeometry(4600, 10, 40)).toEqual({ topPx: 184000, bottomPx: 400 });
  });

  it('smooths the per-event estimate and ignores small samples and noise', () => {
    expect(measureEventPx(48, 400, 10)).toBe(48);
    expect(measureEventPx(48, 400 * 49, 400)).toBe(48);
    expect(measureEventPx(48, 400 * 30, 400)).toBe(39);
  });

  it('prefetches older history within a couple of screens of the loaded top', () => {
    const at = (scrollTop: number, velocity = 0) =>
      scrollNeed({
        ...base,
        before: 1000,
        contentTop: 48000,
        scrollTop: 48000 + scrollTop,
        velocity,
      });
    expect(at(8000)).toBe('none');
    expect(at(1500)).toBe('older');
    // Flinging up fast: fetch sooner.
    expect(at(5000, -6)).toBe('older');
  });

  it('prefetches newer history near the loaded bottom when the tail is paged out', () => {
    expect(scrollNeed({ ...base, after: 500, scrollTop: 16000 - 800 - 1000 })).toBe('newer');
    expect(scrollNeed({ ...base, after: 0, scrollTop: 16000 - 800 })).toBe('none');
  });

  it('does not ping-pong when compact folded content is shorter than both prefetch margins', () => {
    const compact: ScrollState = {
      scrollTop: 4000,
      clientHeight: 800,
      contentTop: 4000,
      contentHeight: 600,
      before: 1000,
      after: 1000,
      velocity: 0,
    };
    expect(scrollNeed(compact)).toBe('none');
    expect(scrollNeed({ ...compact, velocity: -2 })).toBe('older');
    expect(scrollNeed({ ...compact, velocity: 2 })).toBe('newer');
  });

  it('seeks when the viewport is wholly inside a spacer, at the event under it', () => {
    const dragged = { ...base, before: 4600, contentTop: 4600 * 40, scrollTop: 1000 * 40 };
    expect(scrollNeed(dragged)).toBe('seek');
    expect(seekTarget(dragged, 40, 400)).toBe(1010);
    const below = {
      ...base,
      after: 1000,
      contentTop: 0,
      contentHeight: 16000,
      scrollTop: 16000 + 400 * 40,
    };
    expect(scrollNeed(below)).toBe('seek');
    expect(seekTarget(below, 40, 400)).toBe(400 + 410);
  });

  it('lands a seek on the sought event once its window has loaded', () => {
    // A drag to event 2500 of 5000: the window [2300, 2700) loaded, but its spacer was
    // sized from a smaller estimate than the content measured, so the drag's scrollTop
    // is past the loaded content (a blank screen).
    const loaded = {
      ...base,
      before: 2300,
      after: 2300,
      contentTop: 2300 * 30,
      contentHeight: 400 * 70,
      clientHeight: 600,
      scrollTop: 2300 * 30 + 400 * 70 + 200,
    };
    expect(viewportInSpacer(loaded)).toBe(true);
    const top = seekLandingTop(loaded, 2500, 400);
    expect(top).toBe(2300 * 30 + 200 * 70 - 300);
    expect(viewportInSpacer({ ...loaded, scrollTop: top })).toBe(false);
    // A target past the window lands on its last screen, never in the spacer below.
    expect(viewportInSpacer({ ...loaded, scrollTop: seekLandingTop(loaded, 9000, 400) })).toBe(false);
  });

  it('reports the viewport position within the loaded content', () => {
    expect(viewportFocus({ ...base, scrollTop: 7600 })).toBeCloseTo(0.5);
    expect(viewportFocus({ ...base, contentTop: 5000, scrollTop: 0 })).toBe(0);
  });

  it('keeps the anchor item where it was when content above it changes', () => {
    // 4000px loaded above the anchor: it moved down by 4000, so scroll down by as much.
    expect(anchoredScrollTop(1000, 12, 4012)).toBe(5000);
    // A page evicted above: it moved up.
    expect(anchoredScrollTop(9000, 12, -3988)).toBe(5000);
    expect(anchoredScrollTop(10, 0, -500)).toBe(0);
  });
});
