import type { PathRoots } from '../../shared/file-path/path-display';

/** Where a transcript comes from: an agent chat, or an observed session's task. */
export interface TranscriptSource {
  scope: 'chats' | 'tasks';
  id: string;
}

/** One file an edit touched, as the worker snapshotted it (SYR-4BX4X). */
export interface ToolFileSnapshot {
  path: string;
  before?: string;
  after?: string;
  /** before is the file before the call ('' with created); false: unknown. */
  has_before?: boolean;
  has_after?: boolean;
  created?: boolean;
  /** A side was over the size limit and is left out. */
  truncated?: boolean;
  binary?: boolean;
}

/** GET /api/{scope}/{id}/tool-calls/{callId}/detail (SYR-3K9GB). */
export interface ToolCallDetail {
  input?: string;
  input_truncated?: boolean;
  files?: ToolFileSnapshot[];
}

/** GET /api/{scope}/{id}/file: the file as it is now on the worker. */
export interface CurrentFile {
  path: string;
  media_type?: string;
  modified?: string;
  can_download?: boolean;
  content?: string;
  size?: number;
  truncated?: boolean;
  binary?: boolean;
}

/** POST /api/{chats,tasks}/{id}/save: a session saved to ~/.syre/sessions on the hub (SYR-3HRV2). */
export interface SaveSessionResult {
  path: string;
  filename: string;
  updated: boolean;
  bytes: number;
}

export type { PathRoots };
