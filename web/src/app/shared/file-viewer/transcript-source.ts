import { InjectionToken, Signal } from '@angular/core';
import type { TranscriptSource } from '../../core/models/file-view.models';

/**
 * The transcript a tool card or a file link sits in, so it can show paths from the
 * session's repo (SYR-AGZBX) and open files from its machine (SYR-YKPXR). Provided by
 * sy-chat-transcript; absent elsewhere (a link then shows its path but opens nothing).
 */
export interface TranscriptHost {
  readonly source: Signal<TranscriptSource | null>;
}

export const TRANSCRIPT_HOST = new InjectionToken<TranscriptHost>('sy.transcript-host');
