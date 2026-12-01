import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  linkedSignal,
  output,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import type { CurrentFile, ToolCallDetail } from '../../core/models/file-view.models';
import { PathRootsStore } from '../../core/state/path-roots.store';
import { ContextMenuDirective } from '../context-menu/context-menu.directive';
import { ContextMenuEntry, ContextMenuProvider } from '../context-menu/context-menu.models';
import { ContextMenuService } from '../context-menu/context-menu.service';
import { PathComponent } from '../file-path/path.component';
import { pathParts } from '../file-path/path-display';
import { IconComponent } from '../icon.component';
import { TooltipDirective } from '../tooltip.directive';
import { DatePipe, DecimalPipe } from '@angular/common';
import { DocumentPreviewComponent } from './document-preview.component';
import { FileImageComponent } from './file-image.component';
import { fileUrl, imagePath, previewFormat } from './file-preview-path';
import { languageFor } from './file-language';
import {
  FileViewRequest,
  diffContent,
  filesOf,
  inputTruncated,
  isEditCall,
  isReadCall,
  isWriteCall,
  recordedFile,
  snapshotNote,
  snapshotFor,
} from './file-view-model';
import { FileViewerService, Loaded } from './file-viewer.service';
import { ToastService } from '../toast/toast.service';
import { MonacoViewComponent } from './monaco-view.component';

const SPLIT_KEY = 'syre.file-viewer.split';

function loadSplit(): boolean {
  try {
    return localStorage.getItem(SPLIT_KEY) === '1';
  } catch {
    return false;
  }
}

let nextId = 0;

/**
 * A file from the chat, read-only in Monaco (SYR-YKPXR): as the agent wrote, edited or
 * read it, or the change an edit made as a diff (SYR-QXT2B), or the file as it is now
 * (SYR-4BX4X). The same body is the dialog and a docked Command tab (SYR-48ZVG).
 */
@Component({
  selector: 'sy-file-viewer',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    IconComponent,
    MonacoViewComponent,
    PathComponent,
    TooltipDirective,
    ContextMenuDirective,
    FileImageComponent,
    DocumentPreviewComponent,
    DatePipe,
    DecimalPipe,
  ],
  host: { class: 'flex flex-col min-h-0 min-w-0 bg-[var(--sy-surface-1)]' },
  template: `
    <header class="flex items-center gap-2 px-3 py-2 border-b border-[var(--sy-hairline)] shrink-0">
      <span class="text-[var(--sy-text-secondary)] shrink-0"
        ><app-icon [name]="showing() === 'diff' ? 'file-edit' : 'file'" [size]="14"
      /></span>
      <h2
        [id]="titleId"
        class="m-0 flex-1 min-w-0 truncate fs-13 font-medium text-[var(--sy-text)] font-mono-ide"
        data-testid="file-viewer-title"
        [syTooltip]="titleParts().absolute"
        syTooltipPlacement="bottom"
      >
        {{ titleParts().name }}
      </h2>
      @if (canDiff() && hasFile()) {
        <div
          class="flex shrink-0 rounded-[var(--sy-radius-sm)] bg-[var(--sy-raised)] p-0.5"
          role="group"
          aria-label="Show"
        >
          <button
            type="button"
            class="sy-fv-seg"
            [attr.aria-pressed]="showing() === 'file'"
            data-testid="file-viewer-show-file"
            (click)="mode.set('file'); version.set('recorded')"
          >
            File
          </button>
          <button
            type="button"
            class="sy-fv-seg"
            [attr.aria-pressed]="showing() === 'diff'"
            data-testid="file-viewer-show-diff"
            (click)="mode.set('diff'); version.set('recorded')"
          >
            Changes
          </button>
        </div>
      }
      @if (showing() === 'diff') {
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft shrink-0 hidden sm:inline-flex"
          [attr.aria-pressed]="split()"
          data-testid="file-viewer-split"
          (click)="toggleSplit()"
        >
          <app-icon name="split" [size]="12" /> Side by side
        </button>
      }
      @if (editorOk()) {
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
          data-testid="file-viewer-open-editor"
          [disabled]="opening()"
          (click)="openInEditor()"
        >
          <app-icon name="edit" [size]="12" /> Open in editor
        </button>
      }
      @if (!docked()) {
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
          data-testid="file-viewer-dock"
          (click)="dock.emit()"
        >
          <app-icon name="sidebar-right" [size]="12" /> Dock as tab
        </button>
        <button
          type="button"
          class="sy-icon-btn shrink-0"
          aria-label="Close"
          data-testid="file-viewer-close"
          (click)="close.emit()"
        >
          <app-icon name="close" [size]="13" />
        </button>
      }
    </header>

    @if (files().length > 1) {
      <nav
        class="flex gap-1 overflow-x-auto px-3 py-1.5 border-b border-[var(--sy-hairline)] shrink-0"
        aria-label="Files in this change"
        data-testid="file-viewer-files"
      >
        @for (f of files(); track f) {
          <button
            type="button"
            class="sy-fv-file"
            [attr.aria-current]="f === path() ? 'true' : null"
            (click)="selectFile(f)"
          >
            <sy-path [path]="f" [roots]="roots()" [chars]="40" />
          </button>
        }
      </nav>
    }

    <div
      class="flex flex-wrap items-center gap-x-3 gap-y-1 px-3 py-1.5 fs-11.5 text-[var(--sy-text-secondary)] border-b border-[var(--sy-hairline)] shrink-0"
      data-testid="file-viewer-bar"
    >
      @if (req().savedSession) {
        <span class="text-[var(--sy-text)]">Saved session</span>
        <span class="text-[var(--sy-text-muted)]">on the hub</span>
      } @else if (version() === 'current') {
        <span class="text-[var(--sy-text)]">Current version</span>
        <span class="text-[var(--sy-text-muted)]">the file as it is now on its machine</span>
      } @else {
        <span class="text-[var(--sy-text)]">{{ recordedLabel() }}</span>
      }
      @if (editorError(); as e) {
        <span class="text-[var(--sy-amber)]" role="alert" data-testid="file-viewer-editor-error">{{
          e
        }}</span>
      }
      @for (n of notes(); track n) {
        <span
          class="inline-flex items-center gap-1 text-[var(--sy-amber)]"
          data-testid="file-viewer-note"
          ><app-icon name="info" [size]="11" />{{ n }}</span
        >
      }
      @if (format(); as format) {
        <div class="flex gap-2" aria-label="Document view">
          <button
            type="button"
            class="sy-fv-link"
            [attr.aria-pressed]="!showSource()"
            (click)="showSource.set(false)"
          >
            Preview
          </button>
          <button
            type="button"
            class="sy-fv-link"
            [attr.aria-pressed]="showSource()"
            (click)="showSource.set(true)"
          >
            Source
          </button>
        </div>
        @if (
          !showSource() &&
          version() === 'recorded' &&
          req().source &&
          (format === 'markdown' || format === 'asciidoc')
        ) {
          <span class="text-[var(--sy-text-muted)]">Linked files use their current versions.</span>
        }
      }
      <span class="flex-1"></span>
      @if (req().source && req().call && (version() === 'recorded' || hasRecorded())) {
        <button
          type="button"
          class="sy-fv-link"
          data-testid="file-viewer-version"
          (click)="toggleVersion()"
        >
          {{
            version() === 'current'
              ? 'Show ' + recordedLabel().toLowerCase()
              : 'Open current version'
          }}
        </button>
      }
    </div>

    <div class="flex-1 min-h-0 relative focus-visible:-outline-offset-1" data-dialog-focus tabindex="-1" role="region" aria-label="File content" [syContextMenu]="fileContextMenu">
      @switch (body().kind) {
        @case ('loading') {
          <div
            class="absolute inset-0 flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
            role="status"
          >
            Loading…
          </div>
        }
        @case ('message') {
          <div
            class="absolute inset-0 flex items-center justify-center p-6"
            role="status"
            data-testid="file-viewer-message"
          >
            <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-text-secondary)]">
              {{ body().text }}
            </p>
          </div>
        }
        @case ('diff') {
          <sy-monaco-view
            class="absolute inset-0"
            mode="diff"
            [original]="body().original ?? ''"
            [modified]="body().modified ?? ''"
            [language]="language()"
            [sideBySide]="split()"
            [foldUnchanged]="!!body().whole"
            data-testid="file-viewer-diff"
          />
        }
        @case ('image') {
          <sy-file-image [src]="body().text ?? ''" [name]="titleParts().name || path()" />
        }
        @case ('binary') {
          <section class="absolute inset-0 overflow-auto p-4" aria-label="File properties">
            <table class="sy-file-properties">
              <tbody>
                <tr>
                  <th scope="row">Filename</th>
                  <td>{{ titleParts().name || path() }}</td>
                </tr>
                <tr>
                  <th scope="row">Type</th>
                  <td>{{ currentMeta()?.media_type || 'Binary file' }}</td>
                </tr>
                @if (currentMeta()?.size != null) {
                  <tr>
                    <th scope="row">Size</th>
                    <td>{{ currentMeta()?.size | number }} bytes</td>
                  </tr>
                }
                @if (currentMeta()?.modified; as modified) {
                  <tr>
                    <th scope="row">Modified</th>
                    <td>{{ modified | date: 'medium' }}</td>
                  </tr>
                }
              </tbody>
            </table>
            @if (downloadUrl(); as url) {
              <a class="sy-fv-link inline-block mt-3" [href]="url" download>Download</a>
            } @else {
              <p class="mt-3" role="status">
                {{
                  version() === 'recorded'
                    ? 'The original bytes were not recorded for this version.'
                    : 'Downloads are unavailable on this worker.'
                }}
              </p>
            }
          </section>
        }
        @default {
          @if (activePreview(); as format) {
            <sy-document-preview
              [format]="format"
              [text]="body().text ?? ''"
              [path]="documentPath()"
              [source]="req().source"
            />
          } @else {
            <sy-monaco-view
              class="absolute inset-0"
              mode="file"
              [text]="body().text ?? ''"
              [language]="language()"
              [firstLine]="body().firstLine ?? 1"
              [line]="req().line"
              data-testid="file-viewer-file"
            />
          }
        }
      }
    </div>
  `,
  styles: `
    .sy-file-properties th,
    .sy-file-properties td {
      padding: 0.5rem 1rem;
      border-bottom: 1px solid var(--sy-border);
    }
    .sy-file-properties th {
      text-align: left;
    }
    .sy-fv-link[aria-pressed='true'] {
      font-weight: 650;
      text-decoration: underline;
    }

    .sy-fv-seg {
      border: 0;
      background: transparent;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11.5);
      padding: 2px 10px;
      border-radius: 5px;
      cursor: pointer;
    }
    .sy-fv-seg[aria-pressed='true'] {
      background: var(--sy-surface-3);
      color: var(--sy-text);
    }
    .sy-fv-seg:focus-visible,
    .sy-fv-file:focus-visible,
    .sy-fv-link:focus-visible {
      outline: none;
      box-shadow: var(--sy-focus-ring);
    }
    .sy-fv-file {
      flex: 0 0 auto;
      max-width: 22rem;
      border: 0;
      border-radius: var(--sy-radius-sm);
      background: transparent;
      color: var(--sy-text-secondary);
      font-family: var(--sy-font-mono, ui-monospace, monospace);
      font-size: calc(var(--sy-fs) * 11);
      padding: 2px 8px;
      cursor: pointer;
    }
    .sy-fv-file:hover {
      background: var(--sy-raised);
      color: var(--sy-text);
    }
    .sy-fv-file[aria-current='true'] {
      background: var(--sy-raised-strong);
      color: var(--sy-text);
    }
    .sy-fv-link {
      border: 0;
      background: transparent;
      color: #7aa8e8;
      cursor: pointer;
      padding: 0;
      font-size: inherit;
    }
    .sy-fv-link:hover {
      color: #9ec2f5;
      text-decoration: underline;
    }
  `,
})
export class FileViewerComponent {
  private readonly viewer = inject(FileViewerService);
  private readonly toast = inject(ToastService);
  private readonly rootsStore = inject(PathRootsStore);
  private readonly contextMenu = inject(ContextMenuService);
  private readonly monacoView = viewChild(MonacoViewComponent);

  readonly req = input.required<FileViewRequest>();
  /** In a Command tab: no dock or close buttons (the tab has its own close). */
  readonly docked = input(false);
  readonly close = output<void>();
  readonly dock = output<void>();

  readonly titleId = `sy-file-viewer-${++nextId}`;

  readonly fileContextMenu: ContextMenuProvider = () => {
    const items: ContextMenuEntry[] = [];
    const selected = this.monacoView()?.selectedText() || window.getSelection?.()?.toString() || '';
    if (selected) {
      items.push({
        id: 'file-copy-selection',
        label: 'Copy',
        icon: 'copy',
        action: () => this.contextMenu.copyText(selected),
      });
    }
    const parts = this.titleParts();
    if (parts.absolute) {
      items.push({
        id: 'file-copy-path',
        label: 'Copy Path',
        icon: 'copy',
        action: () => this.contextMenu.copyText(parts.absolute),
      });
    }
    if (parts.name && parts.name !== parts.absolute) {
      items.push({
        id: 'file-copy-name',
        label: 'Copy File Name',
        icon: 'file',
        action: () => this.contextMenu.copyText(parts.name),
      });
    }
    const body = this.body();
    const fullText = body.kind === 'diff' ? body.modified : body.text;
    if (fullText) {
      items.push({
        id: 'file-copy-all',
        label: 'Copy File Contents',
        icon: 'copy',
        action: () => this.contextMenu.copyText(fullText),
      });
    }
    if (this.editorOk()) {
      items.push(
        { type: 'separator' },
        {
          id: 'file-open-editor',
          label: 'Open in Editor',
          icon: 'edit',
          disabled: this.opening(),
          action: () => this.openInEditor(),
        },
      );
    }
    if (this.canDiff() && this.hasFile()) {
      items.push({
        id: 'file-toggle-diff',
        label: this.showing() === 'diff' ? 'Show Full File' : 'Show Changes',
        icon: this.showing() === 'diff' ? 'file' : 'file-edit',
        action: () => {
          this.mode.set(this.showing() === 'diff' ? 'file' : 'diff');
          this.version.set('recorded');
        },
      });
    }
    return items;
  };

  readonly roots = computed(() => this.rootsStore.peek(this.req().source));
  /** The heading is the file name; its tooltip is the absolute path (SYR-0FSFF). */
  readonly titleParts = computed(() => pathParts(this.path(), this.roots()));
  readonly detail = signal<Loaded<ToolCallDetail | null>>({ state: 'loading' });
  readonly current = signal<Loaded<CurrentFile> | null>(null);
  readonly path = linkedSignal(() => this.req().path);
  readonly mode = linkedSignal(() => this.req().mode);
  /** recorded: from the call; current: the file now. */
  readonly version = linkedSignal<'recorded' | 'current'>(() =>
    this.req().call ? 'recorded' : 'current',
  );
  readonly split = signal(loadSplit());
  /** "Open in editor" shows: the hub opens it for this browser, or this device's editor does (SYR-KQNW8, SYR-6AWRA). */
  readonly editorOk = signal(false);
  readonly opening = signal(false);
  readonly editorError = signal('');
  private currentSeq = 0;

  private readonly det = computed(() => {
    const d = this.detail();
    return d.state === 'ok' ? d.value : null;
  });
  readonly files = computed(() => {
    const list = filesOf(this.req().call, this.det());
    return list.length ? list : [this.req().path];
  });
  readonly diff = computed(() => {
    const call = this.req().call;
    return call ? diffContent(call, this.det(), this.path()) : null;
  });
  readonly recorded = computed(() => {
    const call = this.req().call;
    return call ? recordedFile(call, this.det(), this.path()) : null;
  });
  readonly canDiff = computed(() => !imagePath(this.path()) && !!this.diff());
  readonly hasFile = computed(() => !!this.recorded());
  readonly recordedBinary = computed(() => !!snapshotFor(this.det(), this.path())?.binary);
  readonly hasRecorded = computed(() => this.canDiff() || this.hasFile() || this.recordedBinary());
  /** What the recorded body shows: the diff when asked for and there is one, else the file. */
  readonly showing = computed<'file' | 'diff'>(() => {
    if (this.version() === 'current') return 'file';
    if (this.mode() === 'diff' && this.canDiff()) return 'diff';
    if (this.hasFile()) return 'file';
    return this.canDiff() ? 'diff' : 'file';
  });
  readonly language = computed(() => languageFor(this.path()));
  readonly documentPath = computed(
    () => this.currentMeta()?.path || this.titleParts().absolute || this.path(),
  );
  readonly currentMeta = computed(() => {
    const current = this.current();
    return this.version() === 'current' && current?.state === 'ok' ? current.value : undefined;
  });
  readonly downloadUrl = computed(() => {
    const source = this.req().source;
    const file = this.currentMeta();
    return source && file?.can_download ? fileUrl(source, file.path, 'download') : undefined;
  });
  readonly format = computed(() =>
    this.body().kind === 'file' ? previewFormat(this.path()) : undefined,
  );
  readonly showSource = linkedSignal(() => {
    this.req();
    this.path();
    this.version();
    return false;
  });
  readonly activePreview = computed(() => (this.showSource() ? undefined : this.format()));

  readonly recordedLabel = computed(() => {
    const call = this.req().call;
    if (this.showing() === 'diff')
      return this.diff()?.whole ? 'The change, in the whole file' : 'The lines the edit changed';
    if (isWriteCall(call)) return 'As written';
    if (isReadCall(call)) return 'As read';
    if (isEditCall(call)) return 'After the edit';
    return 'As recorded';
  });

  readonly notes = computed<string[]>(() => {
    const out: string[] = [];
    const call = this.req().call;
    if (this.version() === 'current') {
      if (this.currentMeta()?.truncated && this.body().kind === 'file')
        out.push('Only the start of the file is shown.');
      return out;
    }
    if (!call) return out;
    const det = this.det();
    const note = snapshotNote(det, this.path());
    if (note && !this.recordedBinary()) out.push(note);
    const rec = this.recorded();
    if (this.showing() === 'file' && rec?.truncated) {
      out.push(
        rec.origin === 'read'
          ? 'The read was cut short here; open the current version for the whole file.'
          : 'Only the start of the file reached the hub.',
      );
    } else if (this.showing() === 'diff' && !this.diff()?.whole && inputTruncated(call, det)) {
      out.push('The edit was cut short; only its start is shown.');
    }
    if (this.showing() === 'diff' && this.diff()?.created) out.push('New file');
    return out;
  });

  readonly body = computed<{
    kind: 'loading' | 'message' | 'file' | 'diff' | 'image' | 'binary';
    text?: string;
    original?: string;
    modified?: string;
    whole?: boolean;
    firstLine?: number;
  }>(() => {
    if (this.version() === 'current') {
      const c = this.current();
      if (!c || c.state === 'loading') return { kind: 'loading' };
      if (c.state === 'error') return { kind: 'message', text: c.message };
      const src = this.req().source;
      if (src && c.value.media_type?.startsWith('image/')) {
        return { kind: 'image', text: fileUrl(src, c.value.path, 'image') };
      }
      if (c.value.binary) return { kind: 'binary' };
      return this.fileBody(c.value.content ?? '', 1);
    }
    if (this.detail().state === 'loading') return { kind: 'loading' };
    if (this.showing() === 'diff') {
      const d = this.diff()!;
      return { kind: 'diff', original: d.original, modified: d.modified, whole: d.whole };
    }
    const r = this.recorded();
    if (this.recordedBinary()) return { kind: imagePath(this.path()) ? 'image' : 'binary' };
    if (r) return this.fileBody(r.text, r.firstLine);
    if (imagePath(this.path())) return { kind: 'image' };
    return {
      kind: 'message',
      text: this.req().source
        ? 'This call doesn’t carry the file. Open the current version to see it.'
        : 'This call doesn’t carry the file.',
    };
  });

  private fileBody(text: string, firstLine: number) {
    if (/\.svg$/i.test(this.path())) {
      return {
        kind: 'image' as const,
        text: 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(text),
      };
    }
    if (this.version() === 'recorded' && imagePath(this.path())) return { kind: 'image' as const };
    return { kind: 'file' as const, text, firstLine };
  }

  constructor() {
    // Ask the hub whether the button shows for this request's files.
    effect(() => {
      const req = this.req();
      untracked(() => {
        this.editorOk.set(false);
        this.editorError.set('');
        void this.viewer.editorAvailable(req).then((ok) => {
          if (this.req() === req) this.editorOk.set(ok);
        });
      });
    });
    // Fetch the call's detail (when the hub holds some) once per request.
    effect(() => {
      const req = this.req();
      untracked(() => {
        this.detail.set({ state: 'loading' });
        this.viewer.detail(req).then(
          (value) => {
            if (this.req() === req) this.detail.set({ state: 'ok', value });
          },
          () => {
            // The call's own input still shows what it can.
            if (this.req() === req) this.detail.set({ state: 'ok', value: null });
          },
        );
      });
    });
    // Load the current version when it is asked for (or is all there is).
    effect(() => {
      const want = this.version() === 'current';
      // A relative path (Codex patches) is read from the session's cwd.
      const path = pathParts(this.path(), this.roots()).absolute || this.path();
      const req = this.req();
      if (!want) return;
      untracked(() => {
        const seq = ++this.currentSeq;
        this.current.set({ state: 'loading' });
        void this.viewer.current(req, path).then((c) => {
          // Only the latest ask lands (files switched, version toggled meanwhile).
          if (seq === this.currentSeq) this.current.set(c);
        });
      });
    });
  }

  selectFile(f: string): void {
    this.path.set(f);
  }

  /** Opens the shown file in the user's editor (SYR-KQNW8). */
  async openInEditor(): Promise<void> {
    this.opening.set(true);
    this.editorError.set('');
    try {
      const path = pathParts(this.path(), this.roots()).absolute || this.path();
      const note = await this.viewer.openInEditor(this.req(), path, this.req().line);
      if (note) this.toast.showInfo(note);
    } catch (err) {
      this.editorError.set(err instanceof Error ? err.message : 'The editor could not be opened.');
    } finally {
      this.opening.set(false);
    }
  }

  toggleVersion(): void {
    this.version.set(this.version() === 'current' ? 'recorded' : 'current');
  }

  toggleSplit(): void {
    const v = !this.split();
    this.split.set(v);
    try {
      localStorage.setItem(SPLIT_KEY, v ? '1' : '0');
    } catch {
      // storage unavailable: the choice lasts for this page
    }
  }
}
