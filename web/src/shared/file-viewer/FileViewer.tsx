import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { CurrentFile, ToolCallDetail } from '../../core/models/file-view.models';
import type { ContextMenuEntry, ContextMenuProvider } from '../context-menu/context-menu.models';
import { useContextMenu } from '../context-menu/context-menu-ref';
import { PathChip } from '../file-path/PathChip';
import { pathParts } from '../file-path/path-display';
import { Icon } from '../Icon';
import { Tooltip } from '../Tooltip';
import { DocumentPreview } from './DocumentPreview';
import { FileImage } from './FileImage';
import { languageFor } from './file-language';
import { fileUrl, imagePath, previewFormat } from './file-preview-path';
import {
  type FileViewRequest,
  diffContent,
  filesOf,
  inputTruncated,
  isEditCall,
  isReadCall,
  isWriteCall,
  recordedFile,
  snapshotFor,
  snapshotNote,
} from './file-view-model';
import type { Loaded } from './file-viewer.service';
import { CodeView } from '../code-view/CodeView';
import './FileViewer.css';
import { errorText } from '../error-text';

const SPLIT_KEY = 'syre.file-viewer.split';

function loadSplit(): boolean {
  try {
    return localStorage.getItem(SPLIT_KEY) === '1';
  } catch {
    return false;
  }
}

let nextId = 0;

function formatNumber(n: number): string {
  return new Intl.NumberFormat().format(n);
}

function formatDate(raw: string): string {
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw;
  return new Intl.DateTimeFormat(undefined, {
    dateStyle: 'medium',
    timeStyle: 'medium',
  }).format(d);
}

export interface FileViewerProps {
  req: FileViewRequest;
  /** In a Command tab: no dock or close buttons (the tab has its own close). */
  docked?: boolean;
  onClose?: () => void;
  onDock?: () => void;
  testId?: string;
  class?: string;
}

type ViewerBody = {
  kind: 'loading' | 'message' | 'file' | 'diff' | 'image' | 'binary';
  text?: string;
  original?: string;
  modified?: string;
  whole?: boolean;
  firstLine?: number;
};

/**
 * Read-only file & diff viewer powered by lazy Shiki (zero Monaco), document previews,
 * and image zoom controls. Shared by the global FileViewerHost dialog and docked Work tabs.
 */
export function FileViewer(props: FileViewerProps) {
  const app = useApp();
  const titleId = `sy-file-viewer-${++nextId}`;

  const [detail, setDetail] = createSignal<Loaded<ToolCallDetail | null>>({ state: 'loading' });
  const [current, setCurrent] = createSignal<Loaded<CurrentFile> | null>(null);
  const [pathOverride, setPathOverride] = createSignal<string | null>(null);
  const [modeOverride, setModeOverride] = createSignal<'file' | 'diff' | null>(null);
  const [versionOverride, setVersionOverride] = createSignal<'recorded' | 'current' | null>(null);
  const [split, setSplit] = createSignal(loadSplit());
  const [editorOk, setEditorOk] = createSignal(false);
  const [opening, setOpening] = createSignal(false);
  const [editorError, setEditorError] = createSignal('');
  const [showSource, setShowSource] = createSignal(false);

  let currentSeq = 0;

  const path = createMemo(() => pathOverride() ?? props.req.path);
  const mode = createMemo(() => modeOverride() ?? props.req.mode);
  const version = createMemo<'recorded' | 'current'>(
    () => versionOverride() ?? (props.req.call ? 'recorded' : 'current'),
  );

  const roots = createMemo(() => app.pathRoots.peek(props.req.source));
  const titleParts = createMemo(() => pathParts(path(), roots()));

  const det = createMemo(() => {
    const d = detail();
    return d.state === 'ok' ? d.value : null;
  });

  const files = createMemo(() => {
    const list = filesOf(props.req.call, det());
    return list.length ? list : [props.req.path];
  });

  const diff = createMemo(() => {
    const call = props.req.call;
    return call ? diffContent(call, det(), path()) : null;
  });

  const recorded = createMemo(() => {
    const call = props.req.call;
    return call ? recordedFile(call, det(), path()) : null;
  });

  const canDiff = createMemo(() => !imagePath(path()) && !!diff());
  const hasFile = createMemo(() => !!recorded());
  const recordedBinary = createMemo(() => !!snapshotFor(det(), path())?.binary);
  const hasRecorded = createMemo(() => canDiff() || hasFile() || recordedBinary());

  const showing = createMemo<'file' | 'diff'>(() => {
    if (version() === 'current') return 'file';
    if (mode() === 'diff' && canDiff()) return 'diff';
    if (hasFile()) return 'file';
    return canDiff() ? 'diff' : 'file';
  });

  const language = createMemo(() => languageFor(path()));
  const currentMeta = createMemo(() => {
    const c = current();
    return version() === 'current' && c?.state === 'ok' ? c.value : undefined;
  });
  const documentPath = createMemo(() => currentMeta()?.path || titleParts().absolute || path());
  const downloadUrl = createMemo(() => {
    const source = props.req.source;
    const file = currentMeta();
    return source && file?.can_download ? fileUrl(source, file.path, 'download') : undefined;
  });

  const fileBody = (text: string, firstLine: number): ViewerBody => {
    if (/\.svg$/i.test(path())) {
      return {
        kind: 'image',
        text: 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(text),
      };
    }
    if (version() === 'recorded' && imagePath(path())) return { kind: 'image' };
    return { kind: 'file', text, firstLine };
  };

  const body = createMemo<ViewerBody>(() => {
    if (version() === 'current') {
      const c = current();
      if (!c || c.state === 'loading') return { kind: 'loading' };
      if (c.state === 'error') return { kind: 'message', text: c.message };
      const src = props.req.source;
      if (src && c.value.media_type?.startsWith('image/')) {
        return { kind: 'image', text: fileUrl(src, c.value.path, 'image') };
      }
      if (c.value.binary) return { kind: 'binary' };
      return fileBody(c.value.content ?? '', 1);
    }
    if (detail().state === 'loading') return { kind: 'loading' };
    if (showing() === 'diff') {
      const d = diff()!;
      return { kind: 'diff', original: d.original, modified: d.modified, whole: d.whole };
    }
    const r = recorded();
    if (recordedBinary()) return { kind: imagePath(path()) ? 'image' : 'binary' };
    if (r) return fileBody(r.text, r.firstLine);
    if (imagePath(path())) return { kind: 'image' };
    return {
      kind: 'message',
      text: props.req.source
        ? 'This call doesn’t carry the file. Open the current version to see it.'
        : 'This call doesn’t carry the file.',
    };
  });

  const format = createMemo(() => (body().kind === 'file' ? previewFormat(path()) : undefined));
  const activePreview = createMemo(() => (showSource() ? undefined : format()));

  const recordedLabel = createMemo(() => {
    const call = props.req.call;
    if (showing() === 'diff') {
      return diff()?.whole ? 'The change, in the whole file' : 'The lines the edit changed';
    }
    if (isWriteCall(call)) return 'As written';
    if (isReadCall(call)) return 'As read';
    if (isEditCall(call)) return 'After the edit';
    return 'As recorded';
  });

  const notes = createMemo<string[]>(() => {
    const out: string[] = [];
    const call = props.req.call;
    if (version() === 'current') {
      if (currentMeta()?.truncated && body().kind === 'file') {
        out.push('Only the start of the file is shown.');
      }
      return out;
    }
    if (!call) return out;
    const d = det();
    const note = snapshotNote(d, path());
    if (note && !recordedBinary()) out.push(note);
    const rec = recorded();
    if (showing() === 'file' && rec?.truncated) {
      out.push(
        rec.origin === 'read'
          ? 'The read was cut short here; open the current version for the whole file.'
          : 'Only the start of the file reached the hub.',
      );
    } else if (showing() === 'diff' && !diff()?.whole && inputTruncated(call, d)) {
      out.push('The edit was cut short; only its start is shown.');
    }
    if (showing() === 'diff' && diff()?.created) out.push('New file');
    return out;
  });

  // Reset per-request overrides and fetch editor availability + call detail when `req` changes.
  createEffect(
    () => props.req,
    (req) => {
      setPathOverride(null);
      setModeOverride(null);
      setVersionOverride(null);
      setEditorOk(false);
      setEditorError('');
      setDetail({ state: 'loading' });

      let active = true;
      void app.fileViewer.editorAvailable(req).then((ok) => {
        if (active) setEditorOk(ok);
      });
      void app.fileViewer.detail(req).then(
        (value) => {
          if (active) setDetail({ state: 'ok', value });
        },
        () => {
          if (active) setDetail({ state: 'ok', value: null });
        },
      );
      return () => {
        active = false;
      };
    },
  );

  // Reset source/preview toggle whenever request, path, or version changes.
  createEffect(
    () => ({ req: props.req, p: path(), v: version() }),
    () => {
      setShowSource(false);
    },
  );

  // Load current version whenever asked for (or when there is no call).
  createEffect(
    () => ({
      want: version() === 'current',
      resolvedPath: pathParts(path(), roots()).absolute || path(),
      req: props.req,
    }),
    ({ want, resolvedPath, req }) => {
      if (!want) return;
      const seq = ++currentSeq;
      setCurrent({ state: 'loading' });
      void app.fileViewer.current(req, resolvedPath).then((c) => {
        if (seq === currentSeq) setCurrent(c);
      });
    },
  );

  const openInEditor = async () => {
    setOpening(true);
    setEditorError('');
    try {
      const resolvedPath = pathParts(path(), roots()).absolute || path();
      const note = await app.fileViewer.openInEditor(props.req, resolvedPath, props.req.line);
      if (note) app.toast.showInfo(note);
    } catch (err) {
      setEditorError(errorText(err, 'The editor could not be opened.'));
    } finally {
      setOpening(false);
    }
  };

  const toggleVersion = () => {
    setVersionOverride(version() === 'current' ? 'recorded' : 'current');
  };

  const toggleSplit = () => {
    const next = !split();
    setSplit(next);
    try {
      localStorage.setItem(SPLIT_KEY, next ? '1' : '0');
    } catch {
      // storage unavailable: choice lasts for this page
    }
  };

  const fileContextMenu: ContextMenuProvider = () => {
    const items: ContextMenuEntry[] = [];
    const selected = window.getSelection?.()?.toString() || '';
    if (selected) {
      items.push({
        id: 'file-copy-selection',
        label: 'Copy',
        icon: 'copy',
        action: () => app.contextMenu.copyText(selected),
      });
    }
    const parts = titleParts();
    if (parts.absolute) {
      items.push({
        id: 'file-copy-path',
        label: 'Copy Path',
        icon: 'copy',
        action: () => app.contextMenu.copyText(parts.absolute),
      });
    }
    if (parts.name && parts.name !== parts.absolute) {
      items.push({
        id: 'file-copy-name',
        label: 'Copy File Name',
        icon: 'file',
        action: () => app.contextMenu.copyText(parts.name),
      });
    }
    const b = body();
    const fullText = b.kind === 'diff' ? b.modified : b.text;
    if (fullText) {
      items.push({
        id: 'file-copy-all',
        label: 'Copy File Contents',
        icon: 'copy',
        action: () => app.contextMenu.copyText(fullText),
      });
    }
    if (editorOk()) {
      items.push(
        { type: 'separator' },
        {
          id: 'file-open-editor',
          label: 'Open in Editor',
          icon: 'edit',
          disabled: opening(),
          action: () => openInEditor(),
        },
      );
    }
    if (canDiff() && hasFile()) {
      items.push({
        id: 'file-toggle-diff',
        label: showing() === 'diff' ? 'Show Full File' : 'Show Changes',
        icon: showing() === 'diff' ? 'file' : 'file-edit',
        action: () => {
          setModeOverride(showing() === 'diff' ? 'file' : 'diff');
          setVersionOverride('recorded');
        },
      });
    }
    return items;
  };

  const menuRef = useContextMenu(fileContextMenu);

  return (
    <div
      class={['flex flex-col min-h-0 min-w-0 bg-[var(--sy-surface-1)]', props.class]}
      data-testid={props.testId}
    >
      <header class="flex items-center gap-2 px-3 py-2 border-b border-[var(--sy-hairline)] shrink-0">
        <span class="text-[var(--sy-text-secondary)] shrink-0">
          <Icon name={showing() === 'diff' ? 'file-edit' : 'file'} size={14} />
        </span>
        <Tooltip text={titleParts().absolute} placement="bottom" triggerClass="flex-1 min-w-0">
          <h2
            id={titleId}
            class="m-0 flex-1 min-w-0 truncate fs-13 font-medium text-[var(--sy-text)] font-mono-ide"
            data-testid="file-viewer-title"
          >
            {titleParts().name}
          </h2>
        </Tooltip>

        <Show when={canDiff() && hasFile()}>
          <div
            class="flex shrink-0 rounded-[var(--sy-radius-sm)] bg-[var(--sy-raised)] p-0.5"
            role="group"
            aria-label="Show"
          >
            <button
              type="button"
              class="sy-fv-seg"
              aria-pressed={showing() === 'file' ? 'true' : 'false'}
              data-testid="file-viewer-show-file"
              onClick={() => {
                setModeOverride('file');
                setVersionOverride('recorded');
              }}
            >
              File
            </button>
            <button
              type="button"
              class="sy-fv-seg"
              aria-pressed={showing() === 'diff' ? 'true' : 'false'}
              data-testid="file-viewer-show-diff"
              onClick={() => {
                setModeOverride('diff');
                setVersionOverride('recorded');
              }}
            >
              Changes
            </button>
          </div>
        </Show>

        <Show when={showing() === 'diff'}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft shrink-0 hidden sm:inline-flex"
            aria-pressed={split() ? 'true' : 'false'}
            data-testid="file-viewer-split"
            onClick={toggleSplit}
          >
            <Icon name="split" size={12} /> Side by side
          </button>
        </Show>

        <Show when={editorOk()}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
            data-testid="file-viewer-open-editor"
            disabled={opening()}
            onClick={() => void openInEditor()}
          >
            <Icon name="edit" size={12} /> Open in editor
          </button>
        </Show>

        <Show when={!props.docked}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
            data-testid="file-viewer-dock"
            onClick={() => props.onDock?.()}
          >
            <Icon name="sidebar-right" size={12} /> Dock as tab
          </button>
          <button
            type="button"
            class="sy-icon-btn shrink-0"
            aria-label="Close"
            data-testid="file-viewer-close"
            onClick={() => props.onClose?.()}
          >
            <Icon name="close" size={13} />
          </button>
        </Show>
      </header>

      <Show when={files().length > 1}>
        <nav
          class="flex gap-1 overflow-x-auto px-3 py-1.5 border-b border-[var(--sy-hairline)] shrink-0"
          aria-label="Files in this change"
          data-testid="file-viewer-files"
        >
          <For each={files()}>
            {(f) => (
              <button
                type="button"
                class="sy-fv-file"
                aria-current={f === path() ? 'true' : undefined}
                onClick={() => setPathOverride(f)}
              >
                <PathChip path={f} roots={roots()} chars={40} />
              </button>
            )}
          </For>
        </nav>
      </Show>

      <div
        class="flex flex-wrap items-center gap-x-3 gap-y-1 px-3 py-1.5 fs-11.5 text-[var(--sy-text-secondary)] border-b border-[var(--sy-hairline)] shrink-0"
        data-testid="file-viewer-bar"
      >
        <Switch fallback={<span class="text-[var(--sy-text)]">{recordedLabel()}</span>}>
          <Match when={props.req.savedSession}>
            <span class="text-[var(--sy-text)]">Saved session</span>
            <span class="text-[var(--sy-text-muted)]">on the hub</span>
          </Match>
          <Match when={version() === 'current'}>
            <span class="text-[var(--sy-text)]">Current version</span>
            <span class="text-[var(--sy-text-muted)]">the file as it is now on its machine</span>
          </Match>
        </Switch>

        <Show when={editorError()}>
          {(err) => (
            <span class="text-[var(--sy-amber)]" role="alert" data-testid="file-viewer-editor-error">
              {err()}
            </span>
          )}
        </Show>

        <For each={notes()}>
          {(n) => (
            <span class="inline-flex items-center gap-1 text-[var(--sy-amber)]" data-testid="file-viewer-note">
              <Icon name="info" size={11} />
              {n}
            </span>
          )}
        </For>

        <Show when={format()}>
          {(fmt) => (
            <>
              <div class="flex gap-2" aria-label="Document view">
                <button
                  type="button"
                  class="sy-fv-link"
                  aria-pressed={!showSource() ? 'true' : 'false'}
                  onClick={() => setShowSource(false)}
                >
                  Preview
                </button>
                <button
                  type="button"
                  class="sy-fv-link"
                  aria-pressed={showSource() ? 'true' : 'false'}
                  onClick={() => setShowSource(true)}
                >
                  Source
                </button>
              </div>
              <Show
                when={
                  !showSource() &&
                  version() === 'recorded' &&
                  props.req.source &&
                  (fmt() === 'markdown' || fmt() === 'asciidoc')
                }
              >
                <span class="text-[var(--sy-text-muted)]">Linked files use their current versions.</span>
              </Show>
            </>
          )}
        </Show>

        <span class="flex-1" />

        <Show when={props.req.source && props.req.call && (version() === 'recorded' || hasRecorded())}>
          <button
            type="button"
            class="sy-fv-link"
            data-testid="file-viewer-version"
            onClick={toggleVersion}
          >
            {version() === 'current'
              ? `Show ${recordedLabel().toLowerCase()}`
              : 'Open current version'}
          </button>
        </Show>
      </div>

      <div
        ref={menuRef}
        class="flex-1 min-h-0 relative focus-visible:outline-none"
        data-dialog-focus=""
        tabindex={-1}
        role="region"
        aria-label="File content"
      >
        <Switch
          fallback={
            <Show
              when={activePreview()}
              fallback={
                <div class="absolute inset-0" data-testid="file-viewer-file">
                  <CodeView
                    text={body().text ?? ''}
                    lang={language()}
                    firstLine={body().firstLine ?? 1}
                    line={props.req.line}
                    theme={app.theme.resolved()}
                    label={`Source of ${titleParts().name || path()}`}
                  />
                </div>
              }
            >
              {(fmt) => (
                <DocumentPreview
                  format={fmt()}
                  text={body().text ?? ''}
                  path={documentPath()}
                  source={props.req.source}
                />
              )}
            </Show>
          }
        >
          <Match when={body().kind === 'loading'}>
            <div
              class="absolute inset-0 flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
              role="status"
            >
              Loading…
            </div>
          </Match>

          <Match when={body().kind === 'message'}>
            <div
              class="absolute inset-0 flex items-center justify-center p-6"
              role="status"
              data-testid="file-viewer-message"
            >
              <p class="m-0 max-w-md text-center fs-12.5 text-[var(--sy-text-secondary)]">
                {body().text}
              </p>
            </div>
          </Match>

          <Match when={body().kind === 'diff'}>
            <div class="absolute inset-0" data-testid="file-viewer-diff">
              <CodeView
                before={body().original ?? ''}
                after={body().modified ?? ''}
                lang={language()}
                split={split()}
                foldUnchanged={!!body().whole}
                theme={app.theme.resolved()}
                label={`Changes to ${titleParts().name || path()}`}
              />
            </div>
          </Match>

          <Match when={body().kind === 'image'}>
            <FileImage src={body().text ?? ''} name={titleParts().name || path()} />
          </Match>

          <Match when={body().kind === 'binary'}>
            <section class="absolute inset-0 overflow-auto p-4" aria-label="File properties">
              <table class="sy-file-properties">
                <tbody>
                  <tr>
                    <th scope="row">Filename</th>
                    <td>{titleParts().name || path()}</td>
                  </tr>
                  <tr>
                    <th scope="row">Type</th>
                    <td>{currentMeta()?.media_type || 'Binary file'}</td>
                  </tr>
                  <Show when={currentMeta()?.size != null}>
                    <tr>
                      <th scope="row">Size</th>
                      <td>{formatNumber(currentMeta()!.size!)} bytes</td>
                    </tr>
                  </Show>
                  <Show when={currentMeta()?.modified}>
                    {(mod) => (
                      <tr>
                        <th scope="row">Modified</th>
                        <td>{formatDate(mod())}</td>
                      </tr>
                    )}
                  </Show>
                </tbody>
              </table>
              <Show
                when={downloadUrl()}
                fallback={
                  <p class="mt-3" role="status">
                    {version() === 'recorded'
                      ? 'The original bytes were not recorded for this version.'
                      : 'Downloads are unavailable on this worker.'}
                  </p>
                }
              >
                {(url) => (
                  <a class="sy-fv-link inline-block mt-3" href={url()} download="">
                    Download
                  </a>
                )}
              </Show>
            </section>
          </Match>
        </Switch>
      </div>
    </div>
  );
}

export default FileViewer;
