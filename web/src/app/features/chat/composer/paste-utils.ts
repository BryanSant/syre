/**
 * Clipboard & paste helpers for the chat composer (SYR-XA8SV, SYR-EW63Z):
 * - Extracting pasted images/files and giving generic clipboard images clean filenames.
 * - Converting pasted HTML tables (web, Excel, Google Sheets, Notion) and TSV selections
 *   into GFM Markdown pipe tables while leaving existing Markdown tables untouched.
 */

const IMAGE_EXT_RE = /\.(png|jpe?g|gif|webp|bmp|ico|avif|svg)$/i;

const MIME_TO_EXT: Record<string, string> = {
  'image/png': 'png',
  'image/jpeg': 'jpg',
  'image/gif': 'gif',
  'image/webp': 'webp',
  'image/bmp': 'bmp',
  'image/avif': 'avif',
  'image/svg+xml': 'svg',
};

/** Reports whether a File (or filename/type pair) is an image. */
export function isImageFile(file: { type?: string; name?: string }): boolean {
  if (file.type && file.type.toLowerCase().startsWith('image/')) return true;
  if (file.name && IMAGE_EXT_RE.test(file.name)) return true;
  return false;
}

function pad2(n: number): string {
  return String(n).padStart(2, '0');
}

/**
 * Produces a readable filename for a pasted file. Generic clipboard names like "image.png"
 * or empty names get a timestamped name (e.g. "pasted-image-20261202-174512.png").
 */
export function normalizePastedFilename(file: Pick<File, 'name' | 'type'>, now = new Date()): string {
  const raw = (file.name || '').trim();
  const generic = !raw || /^image(\.[a-z0-9]+)?$/i.test(raw) || /^blob(\.[a-z0-9]+)?$/i.test(raw);
  if (!generic) return raw;
  const extFromName = raw.includes('.') ? raw.split('.').pop()?.toLowerCase() : '';
  const ext = extFromName || MIME_TO_EXT[(file.type || '').toLowerCase()] || (isImageFile(file) ? 'png' : 'bin');
  const stamp = `${now.getFullYear()}${pad2(now.getMonth() + 1)}${pad2(now.getDate())}-${pad2(now.getHours())}${pad2(now.getMinutes())}${pad2(now.getSeconds())}`;
  const prefix = isImageFile(file) ? 'pasted-image' : 'pasted-file';
  return `${prefix}-${stamp}.${ext}`;
}

/**
 * Wraps a File with a normalized name when its original name is missing or generic
 * (browsers often report clipboard screenshots as "image.png").
 */
export function withNormalizedPastedName(file: File, now = new Date()): File {
  const next = normalizePastedFilename(file, now);
  if (next === file.name || typeof File === 'undefined') return file;
  try {
    return new File([file], next, { type: file.type, lastModified: file.lastModified });
  } catch {
    return file;
  }
}

/** Extracts all File entries from a ClipboardEvent's DataTransfer. */
export function extractClipboardFiles(dt: DataTransfer | null | undefined): File[] {
  if (!dt) return [];
  const out: File[] = [];
  if (dt.items && dt.items.length > 0) {
    for (let i = 0; i < dt.items.length; i++) {
      const item = dt.items[i];
      if (item.kind === 'file') {
        const f = item.getAsFile();
        if (f) out.push(f);
      }
    }
  }
  if (out.length === 0 && dt.files && dt.files.length > 0) {
    for (let i = 0; i < dt.files.length; i++) {
      const f = dt.files[i];
      if (f) out.push(f);
    }
  }
  return out;
}

// --- Smart table pasting (SYR-EW63Z) ---------------------------------------------------

const MD_TABLE_SEP_RE = /^\s*\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)+\|?\s*$/;

/** Reports whether text already contains a GFM Markdown pipe table. */
export function hasMarkdownTable(text: string): boolean {
  if (!text || !text.includes('|')) return false;
  const lines = text.replace(/\r\n?/g, '\n').split('\n');
  for (let i = 1; i < lines.length; i++) {
    if (MD_TABLE_SEP_RE.test(lines[i]) && lines[i - 1].includes('|')) {
      return true;
    }
  }
  return false;
}

function escapeCell(raw: string): string {
  return raw
    .replace(/\r\n?/g, '\n')
    .replace(/\|/g, '\\|')
    .split('\n')
    .map((l) => l.trim())
    .filter((l, idx, arr) => l !== '' || (idx > 0 && idx < arr.length - 1))
    .join('<br>')
    .replace(/\s+/g, ' ')
    .trim();
}

function formatGfmTable(rows: string[][]): string | null {
  if (rows.length === 0) return null;
  const cols = rows.reduce((m, r) => Math.max(m, r.length), 0);
  // Ignore trivial 1x1 layout tables.
  if (cols < 2 && rows.length < 2) return null;
  if (cols === 0) return null;
  const norm = rows.map((r) => {
    const padded = r.map(escapeCell);
    while (padded.length < cols) padded.push('');
    return padded;
  });
  // Require at least one non-empty cell overall.
  if (!norm.some((r) => r.some((c) => c !== ''))) return null;
  const header = `| ${norm[0].join(' | ')} |`;
  const sep = `| ${norm[0].map(() => '---').join(' | ')} |`;
  const body = norm.slice(1).map((r) => `| ${r.join(' | ')} |`);
  return [header, sep, ...body].join('\n');
}

function extractCellText(cell: Element): string {
  // Replace <br> tags with newlines before reading textContent so multi-line cells stay readable.
  const clone = cell.cloneNode(true) as Element;
  const brs = clone.querySelectorAll('br');
  for (let i = 0; i < brs.length; i++) {
    brs[i].replaceWith('\n');
  }
  const blocks = clone.querySelectorAll('p, div, li');
  for (let i = 0; i < blocks.length; i++) {
    const b = blocks[i];
    if (b.nextSibling) b.after('\n');
  }
  return clone.textContent ?? '';
}

/** Converts the first meaningful HTML <table> in an HTML clipboard fragment into a GFM table. */
export function htmlTableToMarkdown(html: string): string | null {
  if (!html || !/<table[\s>]/i.test(html) || typeof DOMParser === 'undefined') return null;
  const doc = new DOMParser().parseFromString(html, 'text/html');
  const tables = Array.from(doc.querySelectorAll('table'));
  for (const table of tables) {
    // Skip nested wrapper tables if an inner data table exists, or read direct rows.
    const trs = Array.from(table.querySelectorAll('tr')).filter((tr) => tr.closest('table') === table);
    if (trs.length === 0) continue;
    const rows: string[][] = [];
    for (const tr of trs) {
      const cells = Array.from(tr.children).filter((el) => el.tagName === 'TD' || el.tagName === 'TH');
      if (cells.length === 0) continue;
      const row: string[] = [];
      for (const cell of cells) {
        row.push(extractCellText(cell));
        const span = Math.min(Math.max(1, parseInt(cell.getAttribute('colspan') || '1', 10) || 1), 32);
        for (let s = 1; s < span; s++) row.push('');
      }
      rows.push(row);
    }
    const md = formatGfmTable(rows);
    if (md) return md;
  }
  return null;
}

/** Converts multi-line TSV (tab-separated values, e.g. spreadsheets) into a GFM table. */
export function tsvToMarkdownTable(text: string): string | null {
  if (!text || !text.includes('\t')) return null;
  const lines = text.replace(/\r\n?/g, '\n').split('\n');
  // Trim trailing blank lines common when copying spreadsheet ranges.
  while (lines.length > 0 && lines[lines.length - 1].trim() === '') lines.pop();
  while (lines.length > 0 && lines[0].trim() === '') lines.shift();
  if (lines.length < 2) return null;

  const split = lines.map((l) => l.split('\t'));
  const colCounts = split.map((r) => r.length);
  const firstCols = colCounts[0];
  if (firstCols < 2) return null;
  // Require every line to have tabs and consistent column count (spreadsheets / TSV).
  const matching = colCounts.filter((c) => c === firstCols).length;
  if (matching / split.length < 0.8 || colCounts.some((c) => c < 2)) return null;

  return formatGfmTable(split);
}

/**
 * Converts clipboard HTML or TSV tabular content into a GFM Markdown table.
 * Returns null if the clipboard does not contain a table or already has a Markdown table.
 */
export function clipboardTableToMarkdown(html: string, plain: string): string | null {
  if (plain && hasMarkdownTable(plain)) return null;
  if (html) {
    const fromHtml = htmlTableToMarkdown(html);
    if (fromHtml) return fromHtml;
  }
  if (plain) {
    return tsvToMarkdownTable(plain);
  }
  return null;
}
