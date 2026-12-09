import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp, type AppContainer } from '../../core/app-context';
import type { Project } from '../../core/models/syre.models';
import { Contained } from '../../shared/Contained';
import { displayId } from '../../shared/DisplayId';
import { ToneChip } from '../../shared/ToneChip';
import { safeHttpUrl } from '../../shared/safe-url';
import { AlertSourcesDialog } from '../alert/AlertSourcesDialog';
import { pollStatus, sourceKindLabel } from '../alert/alert.models';
import { externalStateLabel, externalStateTone } from '../deploy/deploy.models';
import { MaintenanceList } from '../maintenance/MaintenanceList';
import { RunbooksSection } from '../runbook/RunbooksSection';
import { shortSha } from '../../shared/digest';

/** Loads what Ship shows of the projects' operations: runbooks, maintenance, alert sources, release gates. */
export function loadShipOps(app: AppContainer, projectIds: readonly string[]): void {
  void app.maintenance.loadAll(projectIds);
  void app.alerts.loadAll();
  for (const id of projectIds) {
    void app.runbooks.loadProject(id);
    void app.releaseGates.load(id);
  }
}

/** Whether a project has anything operational to show (so Ship lists it without environments). */
export function hasShipOps(app: AppContainer, projectId: string): boolean {
  return (
    app.runbooks.runbooksFor(projectId).length > 0 ||
    app.maintenance.schedulesFor(projectId).length > 0 ||
    app.alerts.sourcesFor(projectId).length > 0
  );
}

/** A project's alert sources at a glance: each source's last poll and what fires. */
function AlertsSummary(props: { project: Project; now: number }) {
  const app = useApp();
  const [open, setOpen] = createSignal(false);
  const sources = createMemo(() => app.alerts.sourcesFor(props.project.id));
  return (
    <Show when={sources().length > 0}>
      <div class="flex flex-col gap-1" data-testid="ship-alerts">
        <div class="flex items-center gap-2">
          <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
            Alert sources · {sources().length}
          </h3>
          <span class="flex-1" />
          <button type="button" class="sy-btn sy-btn-sm" onClick={() => setOpen(true)}>
            Manage
          </button>
        </div>
        <ul class="m-0 p-0 list-none flex flex-wrap gap-1.5">
          <For each={sources()} keyed={(s) => s.id}>
            {(s) => {
              const st = createMemo(() => pollStatus(s(), props.now));
              return (
                <li
                  class="flex flex-wrap items-center gap-1.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-2.5 py-1.5 fs-12 min-w-0"
                  data-source={s().sid}
                >
                  <span class="font-semibold text-[var(--sy-text)]">{s().name}</span>
                  <span class="text-[var(--sy-text-muted)]">{sourceKindLabel(s().kind)}</span>
                  <ToneChip tone={st().tone}>{st().text}</ToneChip>
                  <Show when={s().last_error}>
                    {(e) => (
                      <span class="basis-full fs-11 text-[var(--sy-red)] break-words" title={e()}>
                        {e()}
                      </span>
                    )}
                  </Show>
                </li>
              );
            }}
          </For>
        </ul>
        <Show when={open()}>
          <AlertSourcesDialog project={props.project} onClose={() => setOpen(false)} />
        </Show>
      </div>
    </Show>
  );
}

/** Each repo's head the release gate looks at, when it waits on external CI or has a problem. */
function ReleaseHeads(props: { projectId: string }) {
  const app = useApp();
  const heads = createMemo(() =>
    app.releaseGates
      .heads(props.projectId)
      .filter((h) => h.problem || (h.external?.state && app.releaseGates.gate(props.projectId, h.repo_id)?.external_checks)),
  );
  return (
    <Show when={heads().length > 0}>
      <div class="flex flex-col gap-1" data-testid="ship-heads">
        <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
          Next release
        </h3>
        <ul class="m-0 p-0 list-none flex flex-col gap-1">
          <For each={heads()} keyed={(h) => h.repo_id}>
            {(h) => (
              <li class="flex flex-wrap items-center gap-2 fs-12 min-w-0" data-repo={h().repo}>
                <span class="font-semibold text-[var(--sy-text)]">{h().repo}</span>
                <span class="font-mono-ide text-[var(--sy-text-secondary)]">{shortSha(h().sha)}</span>
                <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">pipeline {displayId(h().run_sid)}</span>
                <Show when={h().external?.state}>
                  <ToneChip tone={externalStateTone(h().external?.state)} testId="ship-head-external">
                    {externalStateLabel(h().external?.state)}
                  </ToneChip>
                </Show>
                <Show when={safeHttpUrl(h().external?.url)}>
                  {(u) => (
                    <a class="text-[var(--sy-blue)] hover:underline" href={u()} target="_blank" rel="noopener noreferrer">
                      CI
                    </a>
                  )}
                </Show>
                <Show when={h().problem}>
                  {(p) => <span class="basis-full fs-11.5 text-[var(--sy-red)] break-words">{p()}</span>}
                </Show>
              </li>
            )}
          </For>
        </ul>
      </div>
    </Show>
  );
}

/**
 * The operations part of a project's section in Ship (desktop and phone): what blocks its
 * next release, its runbooks with their applications, its maintenance checks and results,
 * and its alert sources. Each part is contained, so one that fails leaves the rest.
 */
export function ShipOps(props: { project: Project; now: number; selectedSid: string }) {
  return (
    <>
      <Contained name="The release gate">
        <ReleaseHeads projectId={props.project.id} />
      </Contained>
      <Contained name="Runbooks">
        <RunbooksSection projectId={props.project.id} now={props.now} selectedSid={props.selectedSid} />
      </Contained>
      <Contained name="Maintenance">
        <MaintenanceList projectId={props.project.id} mode="ship" now={props.now} selectedSid={props.selectedSid} />
      </Contained>
      <Contained name="Alert sources">
        <AlertsSummary project={props.project} now={props.now} />
      </Contained>
    </>
  );
}

/** Keeps the ops of Ship's projects loaded while a Ship view is shown. */
export function useShipOpsLoad(projectIds: () => string[]): void {
  const app = useApp();
  createEffect(
    () => projectIds().join(','),
    (ids) => {
      if (ids) loadShipOps(app, ids.split(','));
    },
  );
}
