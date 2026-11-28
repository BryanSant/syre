import { Injectable, inject } from '@angular/core';
import { Router } from '@angular/router';
import { ApiClientService } from '../core/services/api-client.service';
import { FleetStore } from '../core/state/fleet.store';
import { TakeControlService } from './take-control.service';

/**
 * The one-click shell (docs/design/work-context.md, "Plain shell stays one click"): a
 * terminal in the home folder, no project, on the given machine or the session-defaults
 * one, opened in Command with the user in control.
 */
@Injectable({ providedIn: 'root' })
export class QuickShellService {
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  private readonly takeControl = inject(TakeControlService);
  private readonly router = inject(Router);

  /** Opens the shell; false when there is no machine to put it on or the hub refused. */
  async open(workerId = ''): Promise<boolean> {
    const machine = workerId || this.fleet.resolveSessionDefaults().machine_id;
    if (!machine) return false;
    const sandboxed = (this.fleet.settings().default_permission_mode || 'full_access') === 'sandboxed';
    try {
      const res = await this.api.createSession({
        worker_selector: { worker_id: machine },
        session_kind: 'terminal',
        agent: 'shell',
        repo_path: '~',
        use_worktree: false,
        prompt: '',
        mode: 'interactive',
        origin: 'direct',
        permission_mode: sandboxed ? 'sandboxed' : 'full_access',
      });
      // As from the dialog: a terminal the user starts is theirs from the start.
      await this.takeControl.set(res.task_id, true);
      await Promise.all([this.fleet.refresh(), this.fleet.loadSettings()]);
      const task = this.fleet.tasksById()[res.task_id];
      if (task) void this.router.navigate(['/command', task.sid]);
      return true;
    } catch {
      return false;
    }
  }
}
