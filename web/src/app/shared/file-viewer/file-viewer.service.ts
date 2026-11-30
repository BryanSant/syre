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
