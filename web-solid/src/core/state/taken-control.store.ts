import { createSignal, type Accessor, type Setter } from 'solid-js';
import type { Task, TaskStatus } from '../models/syre.models';

/**
 * Which terminals the user has taken control of (typing goes to the PTY, nothing automatic
 * touches the session). Never persisted: a reload always starts handed back. Also spots
 * shells that exit while watched, so their tab can close like a desktop terminal.
 */
export class TakenControlStore {
  /** task id -> the user types into its PTY. */
  readonly takenControl: Accessor<Record<string, boolean>>;
  private readonly setTakenControl: Setter<Record<string, boolean>>;

  /** Last observed status per task, to detect live shell exits. */
  private readonly lastStatus = new Map<string, TaskStatus>();

  constructor() {
    const [takenControl, setTakenControl] = createSignal<Record<string, boolean>>({});
    this.takenControl = takenControl;
    this.setTakenControl = setTakenControl;
  }

  isInteractive(taskId: string): boolean {
    return !!this.takenControl()[taskId];
  }

  toggleInteractiveMode(taskId: string): void {
    this.setTakenControl((m) => {
      const next = { ...m };
      if (m[taskId]) delete next[taskId];
      else next[taskId] = true;
      return next;
    });
  }

  setInteractiveMode(taskId: string, enabled: boolean): void {
    this.setTakenControl((m) => {
      const next = { ...m };
      if (enabled) next[taskId] = true;
      else delete next[taskId];
      return next;
    });
  }

  /**
   * Shells whose process exited while we were watching (a live transition from an active
   * status; opening an already-finished shell doesn't count). Their taken control is
   * dropped; the caller closes their tab. Agent sessions never count: their final output
   * stays readable.
   */
  exitedShells(tasks: readonly Task[]): string[] {
    const exited: string[] = [];
    for (const t of tasks) {
      const prev = this.lastStatus.get(t.id);
      this.lastStatus.set(t.id, t.status);
      if (isShellTask(t) && prev && ACTIVE_STATUSES.has(prev) && SHELL_EXIT_STATUSES.has(t.status)) exited.push(t.id);
    }
    if (exited.length > 0) {
      this.setTakenControl((m) => {
        let changed = false;
        const next = { ...m };
        for (const id of exited) {
          if (next[id]) {
            delete next[id];
            changed = true;
          }
        }
        return changed ? next : m;
      });
    }
    return exited;
  }
}

export function isShellTask(t: Pick<Task, 'agent' | 'session_kind'>): boolean {
  return t.agent === 'shell' || t.session_kind === 'terminal';
}

export function isExitedShellTask(t: Pick<Task, 'agent' | 'session_kind' | 'status'>): boolean {
  return isShellTask(t) && SHELL_EXIT_STATUSES.has(t.status);
}

const ACTIVE_STATUSES = new Set<TaskStatus>(['queued', 'assigned', 'running', 'idle', 'waiting_input', 'suspended']);
// A shell's exit code is its last command's, so `exit` after a failing command reports 'failed',
// and closing/canceling from another client or reaper reports 'canceled'.
const SHELL_EXIT_STATUSES = new Set<TaskStatus>(['completed', 'failed', 'canceled']);
