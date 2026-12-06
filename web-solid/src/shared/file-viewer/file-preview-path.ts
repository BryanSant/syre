import type { TranscriptSource } from '../../core/models/file-view.models';

export type PreviewFormat = 'markdown' | 'mermaid' | 'dot' | 'asciidoc';

export function previewFormat(path: string): PreviewFormat | undefined {
  switch (path.toLowerCase().split('.').pop()) {
    case 'md':
    case 'markdown':
    case 'mdown':
      return 'markdown';
    case 'mmd':
    case 'mermaid':
      return 'mermaid';
    case 'dot':
    case 'gv':
      return 'dot';
    case 'adoc':
    case 'asciidoc':
    case 'asc':
      return 'asciidoc';
    default:
      return undefined;
  }
}

export function imagePath(path: string): boolean {
  return /\.(?:avif|bmp|gif|ico|jpe?g|png|svg|webp)$/i.test(path);
}

export function fileUrl(src: TranscriptSource, path: string, view?: 'image' | 'download'): string {
  const query = new URLSearchParams({ path });
  if (view) {
    query.set('view', view);
    // Original bytes should stream directly from the hub.
    query.set('ngsw-bypass', '');
  }
  return `/api/${src.scope}/${encodeURIComponent(src.id)}/file?${query}`;
}

/** Resolve document links with URL semantics while retaining the worker's drive prefix. */
export function resolveDocumentPath(documentPath: string, target: string): string | undefined {
  const normalized = documentPath.replaceAll('\\', '/');
  const drive = /^[a-z]:/i.exec(normalized)?.[0] ?? '';
  const path = normalized.slice(drive.length);
  if (!path.startsWith('/') || !target || target.startsWith('#')) return;
  const origin = 'https://document.invalid';
  try {
    const url = new URL(target, origin + path.split('/').map(encodeURIComponent).join('/'));
    if (url.origin === origin && !target.startsWith('//') && !target.includes('\\')) {
      return drive + decodeURIComponent(url.pathname);
    }
  } catch {
    // A malformed escape has no usable file path.
  }
  return undefined;
}
