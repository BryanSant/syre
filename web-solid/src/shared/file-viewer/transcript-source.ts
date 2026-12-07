import { createContext, useContext, type Accessor } from 'solid-js';
import type { TranscriptSource } from '../../core/models/file-view.models';

export interface TranscriptHost {
  readonly source: Accessor<TranscriptSource | null>;
}

/** Optional Solid 2.0 context (`null` when outside a transcript). */
export const TranscriptHostContext = createContext<TranscriptHost | null>(null);

export function useTranscriptHost(): TranscriptHost | null {
  return useContext(TranscriptHostContext);
}
