import { Injectable, inject, signal } from '@angular/core';
import { Router } from '@angular/router';
import { ApiError, ApiClientService } from '../../core/services/api-client.service';
import type { CurrentFile, ToolCallDetail } from '../../core/models/file-view.models';
import { CommandTabsStore } from '../../modes/command/command-tabs.store';
import { FileViewRequest, requestKey } from './file-view-model';

/** A fetch's outcome for the viewer: loading, the value, or a sentence to show. */
export type Loaded<T> =
  { state: 'loading' } | { state: 'ok'; value: T } | { state: 'error'; message: string };

/**
 * Opens files from the chat (SYR-YKPXR): as a dialog over the page, or docked as a tab
 * in Command (SYR-48ZVG); opening a file already docked selects its tab. Also fetches
 * what a viewer shows: a call's full input and snapshots (SYR-3K9GB), and the file as it
 * is now (SYR-4BX4X).
 */
@Injectable({ providedIn: 'root' })
export class FileViewerService {
  private readonly api = inject(ApiClientService);
  private readonly router = inject(Router);
  private readonly tabs = inject(CommandTabsStore);

  /** The request shown in the dialog, if any. */
  readonly modal = signal<FileViewRequest | null>(null);

  private readonly details = new Map<string, Promise<ToolCallDetail | null>>();
  private readonly editor = new Map<string, Promise<boolean>>();

  open(req: FileViewRequest): void {
    const key = requestKey(req);
    if (this.tabs.file(key)) {
      this.modal.set(null);
      void this.router.navigate(['/command'], { queryParams: { file: key } });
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
    void this.router.navigate(['/command'], { queryParams: { file: key } });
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

  /**
   * Whether "Open in editor" shows for the request's files: the hub says so only for a
   * browser on its own machine and a file on that machine (SYR-KQNW8). Asked once per
   * session; an error means no.
   */
  editorAvailable(req: FileViewRequest): Promise<boolean> {
    const base = editorBase(req);
    if (!base) return Promise.resolve(false);
    let p = this.editor.get(base);
    if (!p) {
      p = this.api.getEditorAvailable(base).catch(() => false);
      this.editor.set(base, p);
    }
    return p;
  }

  /** Opens a file of the request in the user's editor on this machine; rejects with a sentence to show. */
  async openInEditor(req: FileViewRequest, path: string, line?: number): Promise<void> {
    const base = editorBase(req);
    if (!base) throw new Error('This file is not on this machine.');
    try {
      await this.api.openInEditor(base, path, line);
    } catch (err) {
      throw new Error(editorError(err));
    }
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
    if (!req.source)
      return {
        state: 'error',
        message: 'There is no machine to read the current version from here.',
      };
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

function editorError(err: unknown): string {
  if (err instanceof ApiError) {
    switch (err.status) {
      case 404:
        return 'The file is not there any more.';
      case 403:
        return 'That file can’t be opened in an editor from here.';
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
        return "The file is outside the session's folder, so its current version can't be shown.";
      case 503:
        return 'The machine is offline, so the current version can’t be read.';
      case 400:
        return 'That path is a folder, not a file.';
    }
    return err.message || 'The current version could not be read.';
  }
  return 'The current version could not be read.';
}
