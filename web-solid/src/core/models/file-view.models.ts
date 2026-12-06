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

/** An editor the hub knows (SYR-1KFC1); remote: it can open files over SSH as installed. */
export interface EditorView {
  id: string;
  name: string;
  remote?: boolean;
}

/** A fleet machine as Settings → Editor shows it (SYR-X4DDA). */
export interface EditorMachine {
  worker_id: string;
  name: string;
  os: string;
  local: boolean;
  ssh_host: string;
  default_ssh_host: string;
  override: boolean;
}

/** GET /api/settings/editor. */
export interface EditorSettings {
  /** auto, an editor id, system or custom. */
  app: string;
  command: string;
  /** This browser is on the hub's machine: it may set a custom command and SSH hosts. */
  local: boolean;
  detected: EditorView[];
  editors: EditorView[];
  resolved: { kind: string; id?: string; name: string };
  machines: EditorMachine[];
}

/** GET .../open-in-editor: whether the hub opens files for this browser, and where the file is. */
export interface EditorAvailability {
  available: boolean;
  /** The hub launches the editor (this browser is on its machine). */
  hub: boolean;
  machine?: {
    id: string;
    name: string;
    os: string;
    hostname?: string;
    hub_local: boolean;
    ssh_host?: string;
  };
}

/** POST .../open-in-editor: how the file opened. */
export interface EditorOpenResult {
  ok: boolean;
  /** local, remote (over SSH) or copy (a read-only copy on the hub's machine). */
  mode: 'local' | 'remote' | 'copy';
  editor: string;
  machine?: string;
  reason?: string;
}
