import DOMPurify from 'dompurify';
import { Lexer, Parser, Renderer, TextRenderer, type Tokens } from 'marked';
import { highlightCodeLines, normalizeShikiLang } from '../../components/ui/shiki-highlight';
import type { PreviewFormat } from './file-preview-path';

let nextDiagram = 0;

/** Loads once and keeps the result, but forgets a failed load so the next call tries again. */
export function loadOnce<T>(load: () => Promise<T>): () => Promise<T> {
  let loaded: Promise<T> | undefined;
  return () =>
    (loaded ??= load().catch((err: unknown) => {
      loaded = undefined;
      throw err;
    }));
}

const mermaidRenderer = loadOnce(() =>
  import('mermaid').then(({ default: renderer }) => {
    renderer.initialize({
      startOnLoad: false,
      securityLevel: 'strict',
      htmlLabels: false,
      suppressErrorRendering: true,
    });
    return renderer;
  }),
);
const graphvizRenderer = loadOnce(() => import('@viz-js/viz').then(({ instance }) => instance()));

function escapeHTML(value: string): string {
  return value.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;');
}

async function diagramSource(format: 'mermaid' | 'dot', text: string): Promise<string> {
  const svg =
    format === 'mermaid'
      ? (
          await (
            await mermaidRenderer()
          ).render(`sy-file-diagram-${++nextDiagram}`, text)
        ).svg
      : (await graphvizRenderer()).renderString(text, { format: 'svg' });
  const clean = DOMPurify.sanitize(svg, { USE_PROFILES: { svg: true, svgFilters: true } });
  return 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(clean);
}

function renderCode(block: Tokens.Code): string {
  const language = block.lang?.trim().split(/\s+/, 1)[0] ?? '';
  const dataLang = language ? ` data-lang="${escapeHTML(language)}"` : '';
  return `<pre><code${dataLang}>${escapeHTML(block.text)}</code></pre>`;
}

function renderMarkdown(text: string): { html: string; diagrams: Tokens.Code[] } {
  const tokens = Lexer.lex(text);
  const diagrams: Tokens.Code[] = [];
  const headings = new Set<string>();
  const html = Parser.parse(tokens, {
    renderer: Object.assign(new Renderer(), {
      heading(this: Renderer, heading: Tokens.Heading) {
        const title = this.parser.parseInline(heading.tokens, new TextRenderer());
        const base = title
          .toLowerCase()
          .trim()
          .replace(/[^\p{L}\p{N}\p{M} _-]/gu, '')
          .replace(/ /g, '-');
        let id = base;
        for (let suffix = 1; headings.has(id); suffix++) id = `${base}-${suffix}`;
        headings.add(id);
        return `<h${heading.depth} id="${id}">${this.parser.parseInline(heading.tokens)}</h${heading.depth}>`;
      },
      code(block: Tokens.Code) {
        if (['mermaid', 'dot', 'graphviz'].includes(block.lang?.trim() ?? '')) {
          const index = diagrams.push(block) - 1;
          return `<div data-file-diagram="${index}">${renderCode(block)}</div>`;
        }
        return renderCode(block);
      },
    }),
  });
  return { html, diagrams };
}

function diagramImage(format: string, src: string): HTMLImageElement {
  const image = document.createElement('img');
  image.alt = format === 'mermaid' ? 'Mermaid diagram or chart' : 'Graphviz diagram';
  image.src = src;
  return image;
}

export async function renderDocument(
  format: PreviewFormat,
  text: string,
  targetUrl: (target: string, image: boolean) => string | undefined,
  aborted: () => boolean,
  theme: 'dark' | 'light' = 'dark',
): Promise<DocumentFragment> {
  if (format === 'mermaid' || format === 'dot') {
    const content = document.createDocumentFragment();
    content.append(diagramImage(format, await diagramSource(format, text)));
    return content;
  }

  const { html, diagrams } =
    format === 'markdown'
      ? renderMarkdown(text)
      : {
          html: String(
            (await import('@asciidoctor/core')).default().convert(text, { safe: 'secure' }),
          ),
          diagrams: [],
        };
  const content =
    DOMPurify.sanitize(html, {
      RETURN_DOM_FRAGMENT: true,
      USE_PROFILES: { html: true },
      FORBID_TAGS: ['style', 'form', 'input', 'video', 'audio', 'source', 'picture', 'iframe'],
      FORBID_ATTR: ['style', 'srcset', 'ping', 'name', 'target'],
      SANITIZE_NAMED_PROPS: true,
    }) ?? document.createDocumentFragment();
  for (const element of content.querySelectorAll('[class]')) {
    element.removeAttribute('class');
  }
  for (const codeEl of content.querySelectorAll<HTMLElement>('pre > code[data-lang]')) {
    if (aborted()) break;
    const rawLang = codeEl.getAttribute('data-lang') ?? '';
    const lang = normalizeShikiLang(rawLang);
    if (lang === 'plaintext') continue;
    const source = codeEl.textContent ?? '';
    const lines = await highlightCodeLines(source, lang, theme);
    if (aborted()) break;
    const frag = document.createDocumentFragment();
    lines.forEach((lineTokens, idx) => {
      if (idx > 0) frag.append(document.createTextNode('\n'));
      for (const tok of lineTokens) {
        if (tok.color) {
          const span = document.createElement('span');
          span.style.color = tok.color;
          span.textContent = tok.content;
          frag.append(span);
        } else {
          frag.append(document.createTextNode(tok.content));
        }
      }
    });
    codeEl.replaceChildren(frag);
  }
  for (const image of content.querySelectorAll('img')) {
    const src = targetUrl(image.getAttribute('src') ?? '', true);
    image.removeAttribute('src');
    if (src) {
      image.loading = 'lazy';
      image.referrerPolicy = 'no-referrer';
      image.src = src;
    }
  }
  for (const link of content.querySelectorAll<HTMLAnchorElement>('a[href]')) {
    const href = link.getAttribute('href') ?? '';
    const url = targetUrl(href, false);
    link.removeAttribute('href');
    if (url) {
      link.href = url;
      link.rel = 'noopener noreferrer';
      if (/^https?:/i.test(url)) link.target = '_blank';
    }
  }
  const rendered = new Set<number>();
  for (const slot of content.querySelectorAll('[data-file-diagram]')) {
    if (aborted()) break;
    const index = Number(slot.getAttribute('data-file-diagram'));
    const diagram = diagrams[index];
    if (!diagram || rendered.has(index)) continue;
    rendered.add(index);
    const type = diagram.lang?.trim() === 'mermaid' ? 'mermaid' : 'dot';
    try {
      slot.replaceChildren(diagramImage(type, await diagramSource(type, diagram.text)));
    } catch {
      const error = document.createElement('p');
      error.textContent = 'This diagram could not be rendered.';
      slot.prepend(error);
    }
  }
  return content;
}
