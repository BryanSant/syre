import { createEffect, createMemo, onSettled } from 'solid-js';

/**
 * Syre's motion system. One set of durations and easings (the `--sy-dur-*` and `--sy-ease-*`
 * tokens in styles.css, mirrored here), one way to make a leaving node unreachable
 * (`disarm`), and four primitives. Which to use:
 *
 * - A vertical list whose rows come and go (queue lines, decisions, jobs, shells):
 *   `<PresenceList>` (PresenceList.tsx). Rows grow in and shrink out in place, so the rows
 *   around them close the gap instead of jumping. Space its rows with its `gap` prop, not
 *   `space-y-*` or `gap` on the list, so each row's share of the spacing leaves with it.
 * - One region that opens and shuts (a row's children, a section, a banner): `<Collapse>`
 *   (Collapse.tsx), a PresenceList of one row.
 * - Rows that change order: `createFlip` glides them to their new place. Over a
 *   PresenceList, give it `enter: false, leave: false` and the rows a `flipId`, so it only
 *   glides. In a grid or a horizontal strip (tiles, tabs, chips), where a row can't shrink in
 *   place, let it fade rows in (`ENTER_POP` for cards and tabs) and out as well.
 * - A surface that was just removed (a menu, a dialog): `fadeOutDetached` from its cleanup.
 *
 * Only transform and opacity animate, and height where a row grows or shrinks (as a grid
 * track, so nothing is measured). Nothing animates on first paint, on an update that only
 * changes content, under reduced motion, or where the browser (or jsdom) has no
 * `Element.animate`. A leaving node is inert, hidden from assistive technology and stripped
 * of test ids, and goes after `exitFallbackMs` even if its transition never ends.
 */

/** The --sy-dur-* tokens, in ms. motion.spec checks that styles.css agrees. */
export const DURATION_MS = {
  /** Hovers, presses, small state changes. */
  fast: 160,
  /** Things arriving: rows, regions, dialogs. */
  base: 280,
  /** Rows gliding to their new place, drawers. */
  slow: 300,
  /** Tooltips and menus flying in. */
  pop: 260,
  /** Anything leaving. */
  exit: 240,
} as const;

export type MotionDuration = keyof typeof DURATION_MS;

/**
 * The same tokens under prefers-reduced-motion (styles.css sets them in its media query):
 * nothing moves; tooltips and menus keep a short fade, which is not motion.
 */
export const REDUCED_DURATION_MS: Readonly<Record<MotionDuration, number>> = {
  fast: 0,
  base: 0,
  slow: 0,
  pop: 100,
  exit: 80,
};

/** The --sy-ease-out token: arrivals and moves. */
export const EASE_OUT = 'cubic-bezier(0.22, 1, 0.36, 1)';
/** The --sy-ease-in-out token: departures. */
export const EASE_IN_OUT = 'cubic-bezier(0.4, 0, 0.2, 1)';

/** How long a timer waits past an exit's duration before it removes the node itself. */
const EXIT_SLACK_MS = 60;

/** A token's duration now: its reduced value when the user prefers reduced motion. */
export function motionMs(d: MotionDuration): number {
  return prefersReducedMotion() ? REDUCED_DURATION_MS[d] : DURATION_MS[d];
}

/**
 * When a leaving node is removed if its `transitionend` (or its animation's finish) never
 * comes: a hidden tab, a node whose transition had nothing to change.
 */
export function exitFallbackMs(): number {
  return motionMs('exit') + EXIT_SLACK_MS;
}

/** A list row arriving: drops in from just above its place. */
export const ENTER_ROW: Keyframe[] = [
  { opacity: 0, transform: 'translateY(-4px)' },
  { opacity: 1, transform: 'none' },
];
/** A card or tab arriving: grows in from slightly smaller. */
export const ENTER_POP: Keyframe[] = [
  { opacity: 0, transform: 'scale(0.96)' },
  { opacity: 1, transform: 'none' },
];
/** Anything leaving: fades and shrinks a little. */
export const LEAVE_FADE: Keyframe[] = [
  { opacity: 1, transform: 'none' },
  { opacity: 0, transform: 'scale(0.98)' },
];

/** More rows than this arriving (or leaving) at once is a new list, not a change: no fades. */
const BULK = 12;

export function prefersReducedMotion(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches
  );
}

/** True when the browser can animate and the user has not asked for reduced motion. */
export function animationsEnabled(): boolean {
  return (
    typeof HTMLElement !== 'undefined' &&
    typeof HTMLElement.prototype.animate === 'function' &&
    !prefersReducedMotion()
  );
}

/**
 * Runs `fn` once what is on the page now has been painted (two frames), so a CSS transition
 * from it can start. Returns a cancel.
 */
export function afterPaint(fn: () => void): () => void {
  if (typeof requestAnimationFrame !== 'function') {
    const t = setTimeout(fn, 0);
    return () => clearTimeout(t);
  }
  let second = 0;
  const first = requestAnimationFrame(() => {
    second = requestAnimationFrame(fn);
  });
  return () => {
    cancelAnimationFrame(first);
    if (second) cancelAnimationFrame(second);
  };
}

/**
 * False until the owner's first paint is on screen: what a list shows on load (or fills in
 * within the same frame) appears at once, and only later changes animate. Call it in a
 * component body.
 */
export function createArmed(): () => boolean {
  let armed = false;
  onSettled(() =>
    afterPaint(() => {
      armed = true;
    }),
  );
  return () => armed;
}

/** Removes `el` when `anim` finishes or is cancelled, or after the exit fallback if neither comes. */
function removeAfter(el: HTMLElement, anim: Animation): void {
  const done = () => {
    clearTimeout(fallback);
    el.remove();
  };
  const fallback = setTimeout(done, exitFallbackMs());
  anim.onfinish = anim.oncancel = done;
}

interface RowBox {
  el: HTMLElement;
  /** The key of the row this one sits in (a project's section, say), if any. */
  parent: string | undefined;
  /** Position in the host's content box, so the host's scrolling is not movement. */
  left: number;
  top: number;
  /** Position against the row it sits in (or as `left`/`top`): what a move is measured by. */
  relLeft: number;
  relTop: number;
  width: number;
  height: number;
}

export interface FlipOptions {
  /** The element the rows live in; positions are measured against its content box. */
  host: () => HTMLElement | undefined;
  /**
   * The rows' keys in display order. The group measures and animates only when this
   * changes (an arrival, a departure or a reorder), never on a row's content changing.
   */
  keys: () => readonly string[];
  /** Selects the rows inside the host. Default `[data-flip-id]`. */
  selector?: string;
  /** Reads a row's key. Default its `data-flip-id`. */
  keyOf?: (el: HTMLElement) => string | undefined;
  /** While false, nothing animates (history paging, a hidden view). Default true. */
  enabled?: () => boolean;
  /** An update in which this value changes doesn't animate (regrouping, switching view). */
  reset?: () => unknown;
  /** How arriving rows fade in, or false for no fade. Default `ENTER_ROW`. */
  enter?: Keyframe[] | false;
  /**
   * Whether a row that left fades out where it was (drawn as an overlay in the host,
   * while the rows around it glide together). Default true. Not for table rows.
   */
  leave?: boolean;
}

const UNSET = Symbol('unset');

/**
 * FLIP (First, Last, Invert, Play) for a keyed list. The first positions are read in the
 * effect's compute phase, which runs before the update's DOM changes land; the last ones in
 * its apply phase, after them. So a row that grew since the last reorder (a streaming
 * message) never animates from a stale place, and a content-only update costs nothing: the
 * key signature is unchanged and neither phase runs.
 *
 * Rows that exist on first paint don't animate; nor do rows in an update with more than a
 * dozen arrivals or departures.
 */
export function createFlip(opts: FlipOptions): void {
  const selector = opts.selector ?? '[data-flip-id]';
  const keyOf = opts.keyOf ?? ((el: HTMLElement) => el.dataset['flipId']);
  const enterFrames = opts.enter === undefined ? ENTER_ROW : opts.enter;
  const leave = opts.leave ?? true;
  const running = new WeakMap<HTMLElement, Animation>();
  const signature = createMemo(() => opts.keys().join('\u0001'));
  // Rows on first paint (and a list filled in the same frame) appear at once.
  const armed = createArmed();
  let lastReset: unknown = UNSET;

  // Rows can sit in rows (a project's lines in its section): each moves against the one it
  // sits in, so a section that moves carries its lines without them moving twice.
  const measure = (host: HTMLElement): Map<string, RowBox> => {
    const hr = host.getBoundingClientRect();
    const sl = host.scrollLeft;
    const st = host.scrollTop;
    const boxes = new Map<string, RowBox>();
    const byEl = new Map<HTMLElement, RowBox>();
    for (const el of host.querySelectorAll<HTMLElement>(selector)) {
      const key = keyOf(el);
      if (!key || boxes.has(key) || el.dataset['leaving'] !== undefined) continue;
      const r = el.getBoundingClientRect();
      if (r.width === 0 && r.height === 0) continue;
      const left = r.left - hr.left + sl;
      const top = r.top - hr.top + st;
      const outer = el.parentElement?.closest<HTMLElement>(selector);
      // querySelectorAll is in document order, so a row's outer row is measured first.
      const parent = outer && host.contains(outer) ? byEl.get(outer) : undefined;
      const box: RowBox = {
        el,
        parent: parent ? keyOf(parent.el) : undefined,
        left,
        top,
        relLeft: parent ? left - parent.left : left,
        relTop: parent ? top - parent.top : top,
        width: r.width,
        height: r.height,
      };
      boxes.set(key, box);
      byEl.set(el, box);
    }
    return boxes;
  };

  createEffect(
    () => {
      signature();
      const reset = opts.reset?.();
      const enabled = opts.enabled?.() ?? true;
      const host = opts.host();
      // First: where the rows are now, before this update's DOM changes land.
      const first = armed() && enabled && host?.isConnected && animationsEnabled() ? measure(host) : null;
      return { reset, first };
    },
    ({ reset, first }) => {
      const changed = lastReset !== UNSET && reset !== lastReset;
      lastReset = reset;
      const host = opts.host();
      if (!first || changed || !host?.isConnected) return;

      for (const el of host.querySelectorAll<HTMLElement>(selector)) {
        running.get(el)?.cancel();
        running.delete(el);
      }
      const last = measure(host);
      const play = (el: HTMLElement, frames: Keyframe[], ms: number) => {
        const anim = el.animate(frames, { duration: ms, easing: EASE_OUT });
        running.set(el, anim);
        anim.onfinish = () => {
          if (running.get(el) === anim) running.delete(el);
        };
      };

      const entered: HTMLElement[] = [];
      for (const [key, to] of last) {
        const from = first.get(key);
        if (!from) {
          // A row arriving inside a row that arrives too fades in with it.
          if (to.parent === undefined || first.has(to.parent)) entered.push(to.el);
          continue;
        }
        // A row that changed sections moves by where it is on the page.
        const nested = from.parent === to.parent;
        const dx = nested ? from.relLeft - to.relLeft : from.left - to.left;
        const dy = nested ? from.relTop - to.relTop : from.top - to.top;
        if (Math.abs(dx) > 1 || Math.abs(dy) > 1) {
          play(
            to.el,
            [{ transform: `translate3d(${dx}px, ${dy}px, 0)` }, { transform: 'translate3d(0, 0, 0)' }],
            DURATION_MS.slow,
          );
        }
      }
      if (enterFrames && entered.length <= BULK) {
        for (const el of entered) play(el, enterFrames, DURATION_MS.base);
      }

      if (!leave) return;
      // A row that left inside a row that left goes with it.
      const gone = [...first].filter(
        ([key, box]) =>
          !last.has(key) &&
          !box.el.isConnected &&
          (box.parent === undefined || last.has(box.parent)),
      );
      if (gone.length === 0 || gone.length > BULK) return;
      const hr = host.getBoundingClientRect();
      for (const [, box] of gone) {
        ghost(host, box, hr.left - host.scrollLeft, hr.top - host.scrollTop);
      }
    },
  );
}

/** Keeps a left row on screen, out of flow and inert, where it was, while it fades. */
function ghost(host: HTMLElement, box: RowBox, originLeft: number, originTop: number): void {
  const el = box.el;
  disarm(el);
  Object.assign(el.style, {
    position: 'absolute',
    left: '0px',
    top: '0px',
    margin: '0px',
    boxSizing: 'border-box',
    width: `${box.width}px`,
    height: `${box.height}px`,
    pointerEvents: 'none',
    zIndex: '0',
  });
  // First child: list utilities (space-y, divide-y) style by :last-child, which stays put.
  host.prepend(el);
  const at = el.getBoundingClientRect();
  el.style.translate = `${originLeft + box.left - at.left}px ${originTop + box.top - at.top}px`;
  removeAfter(el, el.animate(LEAVE_FADE, { duration: DURATION_MS.exit, easing: EASE_IN_OUT, fill: 'forwards' }));
}

const DISARMED_ATTRS = new WeakMap<HTMLElement, Array<[HTMLElement, string, string]>>();
const DISARM_MARKS = ['id', 'data-testid', 'data-key', 'data-flip-id'] as const;

/** Makes a node that is only being shown on its way out unreachable: no focus, no test ids. */
export function disarm(el: HTMLElement): void {
  // styles.css stops the CSS animations under [data-leaving], which would replay on re-insert.
  el.dataset['leaving'] = '';
  el.setAttribute('aria-hidden', 'true');
  el.inert = true;
  if (DISARMED_ATTRS.has(el)) return;
  // Nor does code that finds rows by their keys (scroll anchoring) or test ids see it.
  const saved: Array<[HTMLElement, string, string]> = [];
  const sel = DISARM_MARKS.map((m) => `[${m}]`).join(',');
  for (const node of [el, ...el.querySelectorAll<HTMLElement>(sel)]) {
    for (const m of DISARM_MARKS) {
      const v = node.getAttribute(m);
      if (v !== null) {
        saved.push([node, m, v]);
        node.removeAttribute(m);
      }
    }
  }
  DISARMED_ATTRS.set(el, saved);
}

/** Reverses `disarm` if a leaving element is resurrected mid-exit (e.g. rapid churn). */
export function rearm(el: HTMLElement): void {
  delete el.dataset['leaving'];
  el.removeAttribute('aria-hidden');
  el.inert = false;
  const saved = DISARMED_ATTRS.get(el);
  if (!saved) return;
  for (const [node, attr, val] of saved) {
    node.setAttribute(attr, val);
  }
  DISARMED_ATTRS.delete(el);
}

/**
 * Fades out surfaces that were just taken off the page (a menu's positioner, a dialog's
 * backdrop and panel): call it from the disposing component's cleanup. Each element that
 * is detached once the removal has run is put back where it was (its old parent, or the
 * body) as an inert overlay and fades out, then goes. `frames` pairs with `els`; the
 * default is a plain fade.
 */
export function fadeOutDetached(
  els: ReadonlyArray<HTMLElement | undefined>,
  frames: ReadonlyArray<Keyframe[] | undefined> = [],
): void {
  const targets = els
    .map((el, i) => ({ el, frames: frames[i] ?? [{ opacity: 1 }, { opacity: 0 }], parent: el?.parentElement }))
    .filter((t): t is { el: HTMLElement; frames: Keyframe[]; parent: HTMLElement | null } => !!t.el && animationsEnabled());
  if (targets.length === 0) return;
  // The cleanup may run before or after the nodes come off the page: decide once the
  // removal has run.
  queueMicrotask(() => {
    for (const t of targets) {
      if (t.el.isConnected) continue;
      disarm(t.el);
      t.el.style.pointerEvents = 'none';
      const parent = t.parent?.isConnected ? t.parent : document.body;
      parent.append(t.el);
      removeAfter(t.el, t.el.animate(t.frames, { duration: DURATION_MS.exit, easing: EASE_IN_OUT, fill: 'forwards' }));
    }
  });
}
