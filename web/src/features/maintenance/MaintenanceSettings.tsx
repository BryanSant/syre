import { For, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Contained } from '../../shared/Contained';
import { MaintenanceList } from './MaintenanceList';

/**
 * Settings → Maintenance (docs/design/maintenance.md): a project's scheduled checks (disk,
 * TLS, backups, security updates, runbook drift) with their thresholds, made, changed and
 * deleted here. Results and Run now are in Ship too. The cap of open maintenance issues is
 * hub.toml's ([maintenance] max_open_issues).
 */
export function MaintenanceSettings() {
  const app = useApp();
  const [picked, setPicked] = createSignal('');
  const [now, setNow] = createSignal(Date.now());

  const projectId = createMemo(() => {
    const projects = app.fleet.projects();
    if (projects.some((p) => p.id === picked())) return picked();
    return (projects.find((p) => !p.is_default) ?? projects[0])?.id ?? '';
  });

  onSettled(() => {
    const t = setInterval(() => setNow(Date.now()), 30_000);
    return () => clearInterval(t);
  });

  return (
    <section
      id="settings-maintenance"
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-maintenance"
      aria-labelledby="sy-maint-title"
    >
      <div id="sy-maint-title" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
        Maintenance
      </div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        Checks the hub runs on a schedule, on itself or on a machine: disk space, TLS certificates, backup age,
        pending security updates, and whether a runbook still holds. A check that crosses its warn or fail threshold
        files one backlog issue, and notes it when it recovers.
      </p>
      <div class="flex items-center gap-2">
        <label for="sy-maint-project" class="text-[var(--sy-text)]">
          Project
        </label>
        <select
          id="sy-maint-project"
          class="sy-field sy-field-sm w-64"
          data-testid="maint-project"
          value={projectId()}
          onChange={(e) => setPicked(e.currentTarget.value)}
        >
          <For each={app.fleet.projects()} keyed={(p) => p.id}>
            {(p) => (
              <option value={p().id} selected={p().id === projectId()}>
                {p().name}
              </option>
            )}
          </For>
        </select>
      </div>
      <Contained name="Maintenance">
        <MaintenanceList projectId={projectId()} mode="settings" now={now()} />
      </Contained>
    </section>
  );
}

export default MaintenanceSettings;
