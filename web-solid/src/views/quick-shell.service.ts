import type { ApiClientService } from '../core/services/api-client.service';
import type { FleetStore } from '../core/state/fleet.store';
import type { ToastService } from '../shared/toast/toast.service';
import type { WorkTabsStore } from './work/work-tabs.store';
import type { TakeControlService } from './take-control.service';

function defaultNavigate(to: string): void {
  if (typeof window === 'undefined') return;
  window.history.pushState({}, '', to);
  window.dispatchEvent(new PopStateEvent('popstate'));
}

/**
 * Opens a machine-scoped manual shell as a utility tab in Work (SYR-82KQ8).
 * Always targets a specific machine (and optional folder, defaulting to `~`).
 */
export class QuickShellService {
  constructor(
    private readonly api: ApiClientService,
    private readonly fleet: FleetStore,
    private readonly takeControl: TakeControlService,
    private readonly tabs: WorkTabsStore,
    private readonly toast: ToastService,
    private readonly navigate: (to: string) => void = defaultNavigate,
  ) {}

  /** Opens a shell on `workerId` in `cwd` (default `~`); false when missing machine or refused. */
  async open(workerId: string, cwd = '~'): Promise<boolean> {
    if (!workerId) return false;
    const repoPath = (cwd || '').trim() || '~';
    const sandboxed = (this.fleet.settings().default_permission_mode || 'full_access') === 'sandboxed';
    try {
      const res = await this.api.createSession({
        worker_selector: { worker_id: workerId },
        session_kind: 'terminal',
        agent: 'shell',
        repo_path: repoPath,
        use_worktree: false,
        prompt: '',
        mode: 'interactive',
        origin: 'direct',
        permission_mode: sandboxed ? 'sandboxed' : 'full_access',
      });
      // A manual shell is always user-controlled from the start.
      await this.takeControl.set(res.task_id, true);
      await Promise.all([this.fleet.refresh(), this.fleet.loadSettings()]);
      const task = this.fleet.tasksById()[res.task_id];
      if (task) {
        this.tabs.addTerminal(task.id);
        this.navigate(`/work/${encodeURIComponent(task.sid)}`);
      }
      return true;
    } catch (err) {
      this.toast.showError('Could not open terminal', err instanceof Error ? err.message : undefined);
      return false;
    }
  }
}
