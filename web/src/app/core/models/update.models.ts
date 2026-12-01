/** The hub's self-update state (GET /api/update, the update.status message; SYR-6CE34). */

export type UpdatePhase =
  | 'idle'
  | 'checking'
  | 'up_to_date'
  | 'no_release'
  | 'downloading'
  | 'restarting'
  | 'failed'
  | 'unsupported';

export type MachineUpdateState = 'current' | 'waiting' | 'updating' | 'restarting' | 'failed' | 'unsupported' | 'offline';

export interface UpdateMachine {
  worker_id: string;
  sid?: string;
  name: string;
  version: string;
  state: MachineUpdateState;
  detail?: string;
  chats: number;
  tasks: number;
  jobs: number;
  done?: number;
  total?: number;
  queued?: number;
}

export interface UpdateSettings {
  deadline_minutes: number;
  auto_resume: boolean;
}

export interface UpdateStatus {
  /** Grows with every change: the newest wins over a late request answer. */
  rev: number;
  current: string;
  latest?: string;
  available: boolean;
  phase: UpdatePhase;
  detail?: string;
  error?: string;
  checked_at?: string;
  notes_url?: string;
  done?: number;
  total?: number;
  updatable: boolean;
  deadline?: string;
  machines: UpdateMachine[];
  settings: UpdateSettings;
}
