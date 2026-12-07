import { createEffect, createMemo, onSettled } from 'solid-js';

/**
 * Syre's motion helpers, on the Web Animations API (compositor-only: transform and
 * opacity, never layout properties):
 *
 * - `createFlip`: rows of a list glide to their new place when the order changes, fade in
 *   when they arrive and fade out where they were when they leave.
 * - `fadeOutDetached`: a surface that was just removed (a menu, a dialog) fades out instead
 *   of vanishing.
 *
 * Both do nothing when the user prefers reduced motion, or where the browser (or jsdom) has
 * no `Element.animate`.
 */

export const EASE_OUT = 'cubic-bezier(0.22, 1, 0.36, 1)';
export const EASE_EXIT = 'cubic-bezier(0.4, 0, 0.2, 1)';
/** A row gliding to its new place. Matches --sy-dur-slow. */
export const MOVE_MS = 300;
/** A row or tab fading in. Matches --sy-dur-base. */
export const ENTER_MS = 280;
/** Anything fading out (rows, menus, dialogs). Matches --sy-dur-exit. */
export const LEAVE_MS = 240;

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

/** True when the environment supports animations and the user has not requested reduced motion. */
export function animationsEnabled(): boolean {
  return (
    typeof HTMLElement !== 'undefined' &&
    typeof HTMLElement.prototype.animate === 'function' &&
    !prefersReducedMotion()
  );
}

function canAnimate(el: Element): boolean {
  return typeof el.animate === 'function' && !prefersReducedMotion();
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
  let armed = false;
  let lastReset: unknown = UNSET;

  // Arm after the first paint, so the initial rows (and a list filled in the same frame)
  // appear at once.
  onSettled(() => {
    if (typeof requestAnimationFrame !== 'function') return;
    let second = 0;
    const first = requestAnimationFrame(() => {
      second = requestAnimationFrame(() => {
        armed = true;
      });
    });
    return () => {
      cancelAnimationFrame(first);
      cancelAnimationFrame(second);
    };
  });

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
      const first = armed && enabled && host?.isConnected && canAnimate(host) ? measure(host) : null;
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
            MOVE_MS,
          );
        }
      }
      if (enterFrames && entered.length <= BULK) {
        for (const el of entered) play(el, enterFrames, ENTER_MS);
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
  const anim = el.animate(LEAVE_FADE, { duration: LEAVE_MS, easing: EASE_EXIT, fill: 'forwards' });
  anim.onfinish = anim.oncancel = () => el.remove();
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
    .filter((t): t is { el: HTMLElement; frames: Keyframe[]; parent: HTMLElement | null } => !!t.el && canAnimate(t.el));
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
      const anim = t.el.animate(t.frames, { duration: LEAVE_MS, easing: EASE_EXIT, fill: 'forwards' });
      anim.onfinish = anim.oncancel = () => t.el.remove();
    }
  });
}
