/**
 * Computes how many characters to advance a live streaming reveal on the next animation
 * frame. Advances smoothly along whitespace boundaries when possible so bursty token
 * arrivals read fluidly without falling behind fast models.
 */
export function nextStreamLength(full: string, currentLen: number): number {
  const target = full.length;
  if (currentLen >= target) return target;
  const remaining = target - currentLen;

  // Adaptive pace: gentle (~4 chars/frame) when nearly caught up, faster when a large
  // burst arrives so visual lag stays under ~150ms (~9 frames at 60fps).
  const minStep = Math.max(3, Math.ceil(remaining / 7));
  let next = Math.min(target, currentLen + minStep);

  // Snap forward a few characters to the end of the current word so words don't flicker
  // mid-syllable when caught up.
  if (next < target && remaining <= 40) {
    const lookahead = full.indexOf(' ', next);
    if (lookahead !== -1 && lookahead - next <= 8) {
      next = lookahead + 1;
    }
  }
  return next;
}
