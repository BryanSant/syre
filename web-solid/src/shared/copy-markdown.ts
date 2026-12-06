import { Marked } from 'marked';

const ESC: Record<string, string> = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' };
const escapeHtml = (s: string) => s.replace(/[&<>"']/g, (c) => ESC[c]);

/**
 * Markdown as HTML for the clipboard only (never put into the page): raw HTML in the
 * source is escaped, and only http(s) links stay links.
 */
const clipboardMarked = new Marked({
  gfm: true,
  breaks: true,
  renderer: {
    html: ({ text }) => escapeHtml(text),
    link({ href, tokens }) {
      const label = this.parser.parseInline(tokens);
      return /^https?:\/\//i.test(href) ? `<a href="${escapeHtml(href)}">${label}</a>` : label;
    },
    image: ({ href, text }) => (/^https?:\/\//i.test(href) ? `<a href="${escapeHtml(href)}">${escapeHtml(text || href)}</a>` : escapeHtml(text)),
  },
});

export function markdownToHtml(md: string): string {
  return clipboardMarked.parse(md, { async: false }) as string;
}

/**
 * Puts markdown on the clipboard as its source (text/plain), and as rendered HTML
 * (text/html) where the browser allows it, so a table pastes as a table into docs and
 * chat apps and as markdown into editors.
 */
export async function copyMarkdown(md: string): Promise<void> {
  const clip = navigator.clipboard;
  if (typeof ClipboardItem !== 'undefined' && clip?.write) {
    try {
      await clip.write([
        new ClipboardItem({
          'text/plain': new Blob([md], { type: 'text/plain' }),
          'text/html': new Blob([markdownToHtml(md)], { type: 'text/html' }),
        }),
      ]);
      return;
    } catch {
      /* fall back to plain text */
    }
  }
  await clip.writeText(md);
}
