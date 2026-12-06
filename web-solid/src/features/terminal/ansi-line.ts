/**
 * One line of raw terminal output drawn as styled text for the paged-in history view
 * (SYR-HXACJ). Only what a line of scrollback needs: SGR colors and attributes, tabs,
 * backspace and carriage-return overwrites. Every other escape sequence is dropped.
 */

/** A run of text with one style (CSS declarations, '' for the default). */
export interface AnsiSegment {
  text: string;
  style: string;
}

/** The terminal theme's first 8 colors, then xterm.js's bright defaults. */
export const ANSI_PALETTE = [
  '#18191c', '#e05d5d', '#69b879', '#d9a043', '#60a5fa', '#b894f6', '#56c2c6', '#d4d4d8',
  '#555753', '#ef2929', '#8ae234', '#fce94f', '#729fcf', '#ad7fa8', '#34e2e2', '#eeeeec',
];

const ESC = '\x1b';
// CSI, OSC (BEL or ST), DCS/SOS/PM/APC strings, and two-byte escapes.
const ESCAPE_RE = /\x1b\[([0-9:;?<=>]*)[ -/]*([@-~])|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b[PX^_][^\x1b]*(?:\x1b\\)?|\x1b[ -/]*[0-~]?/g;

interface Pen {
  fg: string | null;
  bg: string | null;
  bold: boolean;
  dim: boolean;
  italic: boolean;
  underline: boolean;
  inverse: boolean;
  strike: boolean;
}

function freshPen(): Pen {
  return { fg: null, bg: null, bold: false, dim: false, italic: false, underline: false, inverse: false, strike: false };
}

function color256(n: number): string | null {
  if (!Number.isFinite(n) || n < 0 || n > 255) return null;
  if (n < 16) return ANSI_PALETTE[n];
  if (n >= 232) {
    const v = 8 + (n - 232) * 10;
    return `rgb(${v},${v},${v})`;
  }
  const i = n - 16;
  const step = (c: number) => (c === 0 ? 0 : 55 + c * 40);
  return `rgb(${step(Math.floor(i / 36))},${step(Math.floor(i / 6) % 6)},${step(i % 6)})`;
}

function applySgr(pen: Pen, params: string): void {
  const p = params === '' ? [0] : params.split(/[;:]/).map((s) => (s === '' ? 0 : Number(s)));
  for (let i = 0; i < p.length; i++) {
    const n = p[i];
    if (n === 0) Object.assign(pen, freshPen());
    else if (n === 1) pen.bold = true;
    else if (n === 2) pen.dim = true;
    else if (n === 3) pen.italic = true;
    else if (n === 4) pen.underline = true;
    else if (n === 7) pen.inverse = true;
    else if (n === 9) pen.strike = true;
    else if (n === 22) pen.bold = pen.dim = false;
    else if (n === 23) pen.italic = false;
    else if (n === 24) pen.underline = false;
    else if (n === 27) pen.inverse = false;
    else if (n === 29) pen.strike = false;
    else if (n >= 30 && n <= 37) pen.fg = ANSI_PALETTE[n - 30];
    else if (n === 39) pen.fg = null;
    else if (n >= 40 && n <= 47) pen.bg = ANSI_PALETTE[n - 40];
    else if (n === 49) pen.bg = null;
    else if (n >= 90 && n <= 97) pen.fg = ANSI_PALETTE[n - 90 + 8];
    else if (n >= 100 && n <= 107) pen.bg = ANSI_PALETTE[n - 100 + 8];
    else if (n === 38 || n === 48) {
      let c: string | null = null;
      if (p[i + 1] === 5) {
        c = color256(p[i + 2]);
        i += 2;
      } else if (p[i + 1] === 2) {
        const [r, g, b] = [p[i + 2], p[i + 3], p[i + 4]].map((v) => Math.max(0, Math.min(255, v || 0)));
        c = `rgb(${r},${g},${b})`;
        i += 4;
      }
      if (n === 38) pen.fg = c;
      else pen.bg = c;
    }
  }
}

function penStyle(pen: Pen): string {
  let fg = pen.fg;
  let bg = pen.bg;
  if (pen.inverse) {
    [fg, bg] = [bg ?? '#111214', fg ?? '#e4e4e7'];
  }
  const out: string[] = [];
  if (fg) out.push(`color:${fg}`);
  if (bg) out.push(`background:${bg}`);
  if (pen.bold) out.push('font-weight:600');
  if (pen.dim) out.push('opacity:.6');
  if (pen.italic) out.push('font-style:italic');
  const deco = [pen.underline ? 'underline' : '', pen.strike ? 'line-through' : ''].filter(Boolean).join(' ');
  if (deco) out.push(`text-decoration:${deco}`);
  return out.join(';');
}

/** The part of a line still visible after carriage returns overwrote it (approximately). */
function afterLastReturn(raw: string): string {
  const s = raw.endsWith('\r') ? raw.slice(0, -1) : raw;
  const i = s.lastIndexOf('\r');
  return i < 0 ? s : s.slice(i + 1);
}

/** Splits a raw line into styled segments. */
export function ansiSegments(raw: string): AnsiSegment[] {
  const line = afterLastReturn(raw);
  const pen = freshPen();
  const out: AnsiSegment[] = [];
  let col = 0;
  const emit = (text: string) => {
    let t = '';
    for (const ch of text) {
      const code = ch.codePointAt(0) ?? 0;
      if (ch === '\t') {
        const n = 8 - (col % 8);
        t += ' '.repeat(n);
        col += n;
      } else if (ch === '\b') {
        if (t.length > 0) {
          t = t.slice(0, -1);
          col--;
        } else if (out.length > 0) {
          const last = out[out.length - 1];
          last.text = last.text.slice(0, -1);
          col--;
        }
      } else if (code >= 0x20 && code !== 0x7f) {
        t += ch;
        col++;
      }
    }
    if (!t) return;
    const style = penStyle(pen);
    const last = out[out.length - 1];
    if (last && last.style === style) last.text += t;
    else out.push({ text: t, style });
  };
  if (!line.includes(ESC)) {
    emit(line);
    return out;
  }
  let at = 0;
  ESCAPE_RE.lastIndex = 0;
  for (let m = ESCAPE_RE.exec(line); m; m = ESCAPE_RE.exec(line)) {
    if (m.index > at) emit(line.slice(at, m.index));
    if (m[2] === 'm') applySgr(pen, m[1] ?? '');
    at = m.index + m[0].length;
    if (m[0].length === 0) ESCAPE_RE.lastIndex++;
  }
  if (at < line.length) emit(line.slice(at));
  return out.filter((s) => s.text.length > 0);
}

/** A raw line as the plain text the terminal would show. */
export function ansiText(raw: string): string {
  return ansiSegments(raw)
    .map((s) => s.text)
    .join('');
}

/** Text compared when lining up history with the terminal's rows: whitespace-insensitive. */
export function normalizeForMatch(text: string): string {
  return text.replace(/\s+/g, ' ').trim();
}
