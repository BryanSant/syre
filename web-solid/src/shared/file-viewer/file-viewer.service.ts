import { ApiError, type ApiClientService } from '../../core/services/api-client.service';
import type {
  CurrentFile,
  EditorAvailability,
  EditorOpenResult,
  ToolCallDetail,
} from '../../core/models/file-view.models';
import { writableSignal } from '../../core/state/orchestrator.store';
import type { WorkTabsStore } from '../../views/work/work-tabs.store';
import { LINK_EDITORS, editorLink, isAbsolutePath, loadDeviceEditor } from './editor-links';
import { type FileViewRequest, requestKey } from './file-view-model';

/** A fetch's outcome for the viewer: loading, the value, or a sentence to show. */
export type Loaded<T> =
  | { state: 'loading' }
  | { state: 'ok'; value: T }
  | { state: 'error'; message: string };

function defaultNavigate(to: string): void {
  if (typeof window === 'undefined') return;
  window.history.pushState({}, '', to);
  window.dispatchEvent(new PopStateEvent('popstate'));
}

/**
 * Opens files from the chat (SYR-YKPXR): as a dialog over the page, or docked as a tab
 * in Command (SYR-48ZVG); opening a file already docked selects its tab. Also fetches
 * what a viewer shows: a call's full input and snapshots (SYR-3K9GB), and the file as it
 * is now (SYR-4BX4X).
 */
export class FileViewerService {
  /** The request shown in the dialog, if any. */
  readonly modal = writableSignal<FileViewRequest | null>(null);

  private readonly details = new Map<string, Promise<ToolCallDetail | null>>();
  private readonly editor = new Map<string, Promise<EditorAvailability | null>>();

  constructor(
    private readonly api: ApiClientService,
    private readonly tabs: WorkTabsStore,
    private readonly navigate: (to: string) => void = defaultNavigate,
  ) {}

  /** Opens a URL (an editor's scheme, a download); tests replace it. */
  openUrl = (url: string, download?: string): void => {
    const a = document.createElement('a');
    a.href = url;
    if (download !== undefined) a.download = download;
    a.rel = 'noopener';
    a.click();
  };

  /** A touch device (a phone, a tablet) has no editor to open. */
  coarsePointer = (): boolean =>
    typeof matchMedia === 'function' &&
    matchMedia('(pointer: coarse)').matches &&
    !matchMedia('(pointer: fine)').matches;

  open(req: FileViewRequest): void {
    const key = requestKey(req);
    if (this.tabs.file(key)) {
      this.modal.set(null);
      this.navigate(`/work?file=${encodeURIComponent(key)}`);
      return;
    }
    this.modal.set(req);
  }

  close(): void {
    this.modal.set(null);
  }

  /** Moves the dialog's file into a Command tab and shows it. */
  dock(req: FileViewRequest): void {
    const key = requestKey(req);
    this.tabs.addFile(key, req);
    this.modal.set(null);
    this.navigate(`/work?file=${encodeURIComponent(key)}`);
  }

  /** The hub's detail for a call (null when it holds none), fetched once per call. */
  detail(req: FileViewRequest): Promise<ToolCallDetail | null> {
    const src = req.source;
    const call = req.call;
    if (!src || !call?.id || !call.has_detail) return Promise.resolve(null);
    const key = `${src.scope}:${src.id}:${call.id}`;
    let p = this.details.get(key);
    if (!p) {
      p = this.api.getToolCallDetail(src, call.id).then(
        (d) => d ?? null,
        (err: unknown) => {
          this.details.delete(key);
          if (err instanceof ApiError && err.status === 404) return null;
          throw err;
        },
      );
      this.details.set(key, p);
    }
    return p;
  }

  /** What the hub says about the request's files, asked once per session; null on error. */
  editorInfo(req: FileViewRequest): Promise<EditorAvailability | null> {
    const base = editorBase(req);
    if (!base) return Promise.resolve(null);
    let p = this.editor.get(base);
    if (!p) {
      p = this.api.getEditorAvailable(base).catch(() => null);
      this.editor.set(base, p);
    }
    return p;
  }

  /**
   * Whether "Open in editor" shows for the request's files (SYR-KQNW8, SYR-6AWRA): the
   * hub opens them for a browser on its own machine; another browser opens its own
   * editor through the editor's URL, for a session's files, except on a touch device.
   */
  async editorAvailable(req: FileViewRequest): Promise<boolean> {
    const info = await this.editorInfo(req);
    if (!info) return false;
    if (info.hub) return info.available;
    return !!info.machine && !!req.source && !this.coarsePointer();
  }

  /**
   * Opens a file of the request in the user's editor and returns a sentence to show, if
   * any; rejects with a sentence to show.
   */
  async openInEditor(req: FileViewRequest, path: string, line?: number): Promise<string | null> {
    const base = editorBase(req);
    if (!base) throw new Error('There is no machine to open this file from.');
    const info = await this.editorInfo(req);
    if (info && !info.hub) return this.openOnDevice(req, info, path, line);
    let res: EditorOpenResult;
    try {
      res = await this.api.openInEditor(base, path, line);
    } catch (err) {
      throw new Error(editorError(err), { cause: err });
    }
    return openedMessage(res);
  }

  /** A browser elsewhere: this device's own editor, through its URL. */
  private async openOnDevice(
    req: FileViewRequest,
    info: EditorAvailability,
    path: string,
    line?: number,
  ): Promise<string | null> {
    const m = info.machine;
    if (!m || !req.source) throw new Error('This file can be opened in an editor only from the hub’s machine.');
    const dev = loadDeviceEditor();
    if (!dev.app) throw new Error('Choose this device’s editor in Settings → Editor.');
    if (!isAbsolutePath(path, m.os)) {
      try {
        path = (await this.api.getCurrentFile(req.source, path)).path;
      } catch (err) {
        throw new Error(editorError(err), { cause: err });
      }
    }
    if (dev.app === 'download') {
      const name = path.split(/[\\/]/).pop() || 'file';
      this.openUrl(
        `/api/${req.source.scope}/${encodeURIComponent(req.source.id)}/file?path=${encodeURIComponent(path)}&view=download`,
        name,
      );
      return null;
    }
    const local = dev.machineId === m.id;
    const host = dev.hosts[m.id] || m.ssh_host || '';
    const url = editorLink(dev.app, { path, line: line ?? 1, os: m.os, local, host });
    if (!url) throw new Error(`There is no SSH host for ${m.name}; set one in Settings → Editor.`);
    this.openUrl(url);
    const name = LINK_EDITORS.find((e) => e.id === dev.app)?.name ?? 'your editor';
    return local ? null : `Asked ${name} to open the file on ${m.name} over SSH.`;
  }

  /** The file as it is now on the session's machine (or a saved session on the hub). */
  async current(req: FileViewRequest, path: string): Promise<Loaded<CurrentFile>> {
    if (req.savedSession) {
      try {
        return { state: 'ok', value: await this.api.getSavedSessionFile(req.savedSession) };
      } catch (err) {
        return { state: 'error', message: currentError(err) };
      }
    }
    if (!req.source) {
      return {
        state: 'error',
        message: 'There is no machine to read the current version from here.',
      };
    }
    try {
      return { state: 'ok', value: await this.api.getCurrentFile(req.source, path) };
    } catch (err) {
      return { state: 'error', message: currentError(err) };
    }
  }
}

/** The hub route prefix that names the request's files, or null when it names none. */
function editorBase(req: FileViewRequest): string | null {
  if (req.savedSession) return `/api/saved-sessions/${encodeURIComponent(req.savedSession)}`;
  if (req.source) return `/api/${req.source.scope}/${encodeURIComponent(req.source.id)}`;
  return null;
}

/** What to tell the user after an open, if anything. */
function openedMessage(res: EditorOpenResult): string | null {
  switch (res.mode) {
    case 'copy':
      return (
        `Opened a read-only copy from ${res.machine || 'the other machine'} in ${res.editor}.` +
        (res.reason ? ` ${res.reason}.` : '')
      );
    case 'remote':
      return `Opened in ${res.editor} on ${res.machine || 'the other machine'} over SSH.`;
  }
  return null;
}

function editorError(err: unknown): string {
  if (err instanceof ApiError) {
    switch (err.status) {
      case 404:
        return 'The file is not there any more.';
      case 403:
        return err.message || 'That file can’t be opened in an editor from here.';
      case 413:
        return err.message || 'The file is too large to copy.';
      case 409:
        return 'The file changed while it was being copied; try again.';
      case 503:
        return 'The machine is offline.';
    }
    return err.message || 'The editor could not be opened.';
  }
  return 'The editor could not be opened.';
}

function currentError(err: unknown): string {
  if (err instanceof ApiError) {
    switch (err.status) {
      case 404:
        return 'The file is not there any more.';
      case 403:
        return err.message || 'Permission denied reading this file.';
      case 503:
        return 'The machine is offline, so the current version can’t be read.';
      case 400:
        return 'That path is a folder, not a file.';
    }
    return err.message || 'The current version could not be read.';
  }
  return 'The current version could not be read.';
}
