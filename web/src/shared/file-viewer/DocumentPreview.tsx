import { Show, createEffect, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { TranscriptSource } from '../../core/models/file-view.models';
import { fileUrl, resolveDocumentPath, type PreviewFormat } from './file-preview-path';
import './DocumentPreview.css';

export interface DocumentPreviewProps {
  format: PreviewFormat;
  text: string;
  path: string;
  source?: TranscriptSource | null;
  class?: string;
}

/**
 * Renders sanitized Markdown, AsciiDoc, Mermaid, and Graphviz previews via lazy
 * `document-renderers.ts`, resolving relative links/images against the session's machine.
 */
export function DocumentPreview(props: DocumentPreviewProps) {
  const app = useApp();
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal('');
  const [articleEl, setArticleEl] = createSignal<HTMLElement | undefined>(undefined);

  createEffect(
    () => ({
      container: articleEl(),
      format: props.format,
      text: props.text,
      path: props.path,
      source: props.source ?? null,
      theme: app.theme.resolved(),
    }),
    ({ container, format, text, path, source, theme }) => {
      if (!container) return;
      let aborted = false;
      setLoading(true);
      setError('');
      container.replaceChildren();

      const targetUrl = (target: string, image: boolean) => {
        if (/^https?:\/\//i.test(target)) return target;
        if (!image && target.startsWith('#')) return target;
        const resolved = source && resolveDocumentPath(path, target);
        if (source && resolved) return fileUrl(source, resolved, image ? 'image' : undefined);
        return undefined;
      };

      void import('./document-renderers')
        .then(({ renderDocument }) => renderDocument(format, text, targetUrl, () => aborted, theme))
        .then(
          (fragment) => {
            if (aborted) return;
            container.replaceChildren(fragment);
            setLoading(false);
          },
          () => {
            if (aborted) return;
            setError('This file could not be rendered. Open Source to see its contents.');
            setLoading(false);
          },
        );

      return () => {
        aborted = true;
      };
    },
  );

  const openLink = (event: MouseEvent) => {
    const link = (event.target as HTMLElement | null)?.closest('a');
    const href = link?.getAttribute('href');
    if (!href) return;
    const article = articleEl();
    if (href.startsWith('#') && article) {
      event.preventDefault();
      const rawId = href.slice(1);
      const prefixed = 'user-content-' + rawId;
      Array.from(article.querySelectorAll('[id]'))
        .find((el) => el.id === prefixed || el.id === rawId)
        ?.scrollIntoView();
      return;
    }
    const source = props.source ?? null;
    if (!source || !href.startsWith('/api/')) return;
    const url = new URL(href, window.location.origin);
    const targetPath = url.searchParams.get('path');
    if (!targetPath) return;
    event.preventDefault();
    app.fileViewer.open({ source, path: targetPath, mode: 'file' });
  };

  return (
    <div
      class={['sy-document-preview absolute inset-0 overflow-auto', props.class]}
      data-testid="document-preview"
    >
      <Show when={loading()}>
        <p role="status">Rendering preview…</p>
      </Show>
      <Show when={error()}>
        {(msg) => <p role="status">{msg()}</p>}
      </Show>
      <article
        ref={(el) => {
          setArticleEl(el);
        }}
        onClick={openLink}
      />
    </div>
  );
}

export default DocumentPreview;
