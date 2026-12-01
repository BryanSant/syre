import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  ViewEncapsulation,
  effect,
  inject,
  input,
  signal,
  viewChild,
} from '@angular/core';
import type { TranscriptSource } from '../../core/models/file-view.models';
import { fileUrl, resolveDocumentPath, type PreviewFormat } from './file-preview-path';
import { FileViewerService } from './file-viewer.service';

@Component({
  selector: 'sy-document-preview',
  changeDetection: ChangeDetectionStrategy.OnPush,
  encapsulation: ViewEncapsulation.None,
  host: { class: 'sy-document-preview absolute inset-0 overflow-auto' },
  template: `
    @if (loading()) {
      <p role="status">Rendering preview…</p>
    }
    @if (error()) {
      <p role="status">{{ error() }}</p>
    }
    <article #content (click)="openLink($event)"></article>
  `,
  styles: `
    .sy-document-preview {
      padding: 1rem 1.5rem;
      color: var(--sy-text);
      line-height: 1.6;
    }
    .sy-document-preview article {
      max-width: 76ch;
      margin-inline: auto;
      overflow-wrap: anywhere;
    }
    .sy-document-preview :is(h1, h2, h3, h4) {
      font-weight: 650;
      line-height: 1.25;
      margin: 1.25em 0 0.45em;
    }
    .sy-document-preview h1 {
      font-size: 1.8em;
    }
    .sy-document-preview h2 {
      font-size: 1.4em;
    }
    .sy-document-preview h3 {
      font-size: 1.15em;
    }
    .sy-document-preview :is(p, pre, ul, ol, table, blockquote) {
      margin-block: 0.7em;
    }
    .sy-document-preview ul {
      list-style: disc;
      padding-inline-start: 1.5em;
    }
    .sy-document-preview ol {
      list-style: decimal;
      padding-inline-start: 1.5em;
    }
    .sy-document-preview a {
      color: var(--sy-link, var(--sy-text));
      text-decoration: underline;
    }
    .sy-document-preview pre {
      padding: 0.75em 1em;
      background: var(--sy-surface-2);
      overflow: auto;
    }
    .sy-document-preview :is(th, td) {
      border: 1px solid var(--sy-border);
      padding: 0.3em 0.6em;
    }
    .sy-document-preview blockquote {
      border-inline-start: 3px solid var(--sy-border);
      padding-inline-start: 1em;
    }
    .sy-document-preview img {
      max-width: 100%;
      height: auto;
    }
    .sy-document-preview :is(.hljs-keyword, .hljs-selector-tag, .hljs-literal) {
      color: #b181e5;
    }
    .sy-document-preview :is(.hljs-string, .hljs-regexp) {
      color: #4d9d60;
    }
    .sy-document-preview :is(.hljs-number, .hljs-built_in) {
      color: #548fd7;
    }
    .sy-document-preview .hljs-comment {
      color: var(--sy-text-muted);
    }
  `,
})
export class DocumentPreviewComponent {
  readonly format = input.required<PreviewFormat>();
  readonly text = input.required<string>();
  readonly path = input.required<string>();
  readonly source = input<TranscriptSource | null>(null);
  readonly loading = signal(true);
  readonly error = signal('');
  private readonly content = viewChild<ElementRef<HTMLElement>>('content');
  private readonly viewer = inject(FileViewerService);

  constructor() {
    effect((cleanup) => {
      const container = this.content()?.nativeElement;
      if (!container) return;
      const format = this.format();
      const text = this.text();
      const path = this.path();
      const source = this.source();
      let aborted = false;
      cleanup(() => {
        aborted = true;
      });
      this.loading.set(true);
      this.error.set('');
      container.replaceChildren();
      const targetUrl = (target: string, image: boolean) => {
        if (/^https?:\/\//i.test(target)) return target;
        if (!image && target.startsWith('#')) return target;
        const resolved = source && resolveDocumentPath(path, target);
        if (source && resolved) return fileUrl(source, resolved, image ? 'image' : undefined);
        return undefined;
      };
      void import('./document-renderers')
        .then(({ renderDocument }) => renderDocument(format, text, targetUrl, () => aborted))
        .then(
          (fragment) => {
            if (aborted) return;
            container.replaceChildren(fragment);
            this.loading.set(false);
          },
          () => {
            if (aborted) return;
            this.error.set('This file could not be rendered. Open Source to see its contents.');
            this.loading.set(false);
          },
        );
    });
  }

  openLink(event: MouseEvent): void {
    const link = (event.target as HTMLElement | null)?.closest('a');
    const href = link?.getAttribute('href');
    if (!href) return;
    const article = this.content()?.nativeElement;
    if (href.startsWith('#') && article) {
      event.preventDefault();
      const id = 'user-content-' + href.slice(1);
      Array.from(article.querySelectorAll('[id]'))
        .find((el) => el.id === id)
        ?.scrollIntoView();
      return;
    }
    const source = this.source();
    if (!source || !href.startsWith('/api/')) return;
    const url = new URL(href, window.location.origin);
    const path = url.searchParams.get('path');
    if (!path) return;
    event.preventDefault();
    this.viewer.open({ source, path, mode: 'file' });
  }
}
