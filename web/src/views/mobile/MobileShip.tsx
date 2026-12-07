import { useInRouter, useParams } from '@solidjs/router';
import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import type { Issue, Project } from '../../core/models/syre.models';
import { parseSid, routeSid } from '../../core/routing/sid-links';
import { deployTitle } from '../../core/state/decisions.store';
import { useApp } from '../../core/app-context';
import {
  type DeployState,
  type DeployView,
  type Environment,
  deployStateLabel,
  deployTone,
  deployTriggerLabel,
  shortDigest,
  shortSha,
} from '../../features/deploy/deploy.models';
import {
  type IncidentView,
  checkKindLabel,
  incidentDecisionLabel,
} from '../../features/incident/incident.models';
import {
  RECENT_DEPLOYS,
  absoluteTime,
  ago,
  decisionTimingLine,
} from '../../features/ship/ship.models';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { IssueId } from '../../shared/IssueId';
import './MobileShip.css';
import { safeHttpUrl } from '../../shared/safe-url';
import { ShipOps, hasShipOps, useShipOpsLoad } from '../../features/ops/ShipOps';
import { GitOpsDeployInfo } from '../../features/deploy/DeployOpsParts';
import { gitopsSummary } from '../../features/deploy/deploy.models';

function deployGlyph(state: DeployState): string {
  switch (state) {
    case 'succeeded':
      return '✓';
    case 'failed':
      return '✕';
    case 'rolled_back':
      return '↩';
    case 'awaiting_approval':
      return '⏸';
    case 'queued':
      return '…';
    case 'applying':
    case 'health_check':
      return '●';
    case 'canceled':
      return '–';
  }
}

function incidentIssueLink(
  inc: Pick<IncidentView, 'issue_id' | 'issue_ref'>,
  issues: readonly Issue[],
): { href: string; issue?: Issue } | null {
  if (!inc.issue_id && !inc.issue_ref) return null;
  const issue = inc.issue_id ? issues.find((i) => i.id === inc.issue_id) : undefined;
  if (issue) return { href: `/plan/${encodeURIComponent(issue.sid)}`, issue };
  const sid = routeSid(inc.issue_ref ?? '');
  return { href: parseSid(sid)?.prefix === 'i' ? `/plan/${encodeURIComponent(sid)}` : '/plan' };
}

interface ShipProject {
  project: Project;
  envs: Environment[];
  deploys: DeployView[];
  incidents: IncidentView[];
  awaiting: DeployView[];
}

/**
 * Ship on a phone (/inbox/ship): the same environments, deploys and incidents as the
 * desktop view, one column, under a way back to the inbox. Approvals open in Decisions.
 */
export function MobileShip() {
  const app = useApp();
  const params = useInRouter() ? useParams<{ sid?: string }>() : ({} as { sid?: string });

  const selectedSid = createMemo(() => routeSid(params.sid ?? ''));
  const [now, setNow] = createSignal(Date.now());

  const error = createMemo(() => app.incidents.error() || app.deploys.error());
  const timing = createMemo(() =>
    decisionTimingLine(app.ship.reviewSummary(), app.ship.deploySummary()),
  );
  const projectIds = createMemo(() =>
    app.fleet
      .projects()
      .map((p) => p.id)
      .join(','),
  );

  const shipping = createMemo<ShipProject[]>(() => {
    const awaiting = app.deploys.awaiting();
    return app.fleet
      .projects()
      .map((project) => ({
        project,
        envs: app.deploys.environmentsFor(project.id),
        deploys: app.deploys.deploysFor(project.id, RECENT_DEPLOYS),
        incidents: app.incidents.openFor(project.id),
        awaiting: awaiting.filter((d) => d.project_id === project.id),
      }))
      .filter((p) => p.envs.length > 0 || hasShipOps(app, p.project.id))
      .sort((a, b) => a.project.name.localeCompare(b.project.name));
  });

  useShipOpsLoad(() => app.fleet.projects().map((p) => p.id));

  onSettled(() => {
    const stopWatch = app.ship.watch();
    void app.ship.loadSummaries();
    const tick = setInterval(() => setNow(Date.now()), 30_000);
    return () => {
      stopWatch();
      clearInterval(tick);
    };
  });

  createEffect(
    () => projectIds(),
    (ids) => {
      void app.ship.load(ids ? ids.split(',') : []);
    },
  );

  createEffect(
    () =>
      shipping()
        .flatMap((p) => p.envs.map((e) => e.current_release_id ?? ''))
        .filter(Boolean),
    (ids) => {
      for (const id of ids) void app.deploys.ensureRelease(id);
    },
  );

  createEffect(
    () => ({ sid: selectedSid(), count: shipping().length }),
    ({ sid, count }) => {
      if (!sid || !count || typeof document === 'undefined') return;
      const t = setTimeout(() => {
        document
          .querySelector(`[data-incident="${sid}"], [data-env-sid="${sid}"]`)
          ?.scrollIntoView({ block: 'nearest' });
      });
      return () => clearTimeout(t);
    },
  );

  const when = (iso: string | undefined): string => ago(iso, now());

  return (
    <div class="flex flex-col h-full min-h-0 bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]">
      <div class="px-4 pt-4 shrink-0">
        <a href="/inbox" class="sy-btn sy-btn-sm h-[44px] -ml-2 no-underline">
          <span class="inline-flex rotate-180">
            <Icon name="chevron-right" size={12} />
          </span>
          Inbox
        </a>
      </div>

      <div class="flex-1 min-h-0 overflow-y-auto" data-testid="mobile-ship">
        <div class="px-4 py-3 flex flex-col gap-5 max-w-[1500px]">
          <header class="flex flex-col gap-1">
            <h1 class="m-0 fs-15 font-semibold text-[var(--sy-text)]">Ship</h1>
            <Show when={timing()}>
              {(t) => (
                <p
                  class="m-0 fs-12.5 text-[var(--sy-text-secondary)]"
                  data-testid="ship-decision-timing"
                >
                  {t()}
                </p>
              )}
            </Show>
          </header>

          <Show when={error()}>
            {(err) => (
              <p class="m-0 fs-12.5 text-[var(--sy-danger-fg)]" role="alert" data-testid="ship-error">
                {err()}
              </p>
            )}
          </Show>

          <For
            each={shipping()} keyed={(p) => p.project.id}
            fallback={
              <Show
                when={app.ship.loaded()}
                fallback={
                  <p class="m-0 fs-13 text-[var(--sy-text-muted)]" role="status">
                    Loading…
                  </p>
                }
              >
                <p class="m-0 fs-13 text-[var(--sy-text-secondary)]" data-testid="ship-empty">
                  No project has environments yet. Add them in{' '}
                  <button
                    type="button"
                    class="sy-focusable font-semibold text-[var(--sy-text)] hover:underline"
                    onClick={() => app.ui.openSettings('environments')}
                  >
                    Settings → Environments
                  </button>
                  , and each project&apos;s releases, deploys and incidents show here.
                </p>
              </Show>
            }
          >
            {(p) => (
              <section
                class="flex flex-col gap-3"
                aria-labelledby={`sy-ship-${p().project.id}`}
                data-testid="ship-project"
                data-project={p().project.name}
              >
                <h2
                  id={`sy-ship-${p().project.id}`}
                  class="m-0 fs-14 font-semibold text-[var(--sy-text)]"
                >
                  {p().project.name}
                </h2>

                <Show when={p().awaiting.length > 0}>
                  <div class="flex flex-col gap-1">
                    <h3 class="sy-ship-h3">Waiting for approval · {p().awaiting.length}</h3>
                    <ul class="m-0 p-0 list-none flex flex-col gap-1" data-testid="ship-awaiting">
                      <For each={p().awaiting} keyed={(d) => d.id}>
                        {(d) => (
                          <li
                            class="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-amber-soft)] px-3 py-2 fs-12.5"
                            data-deploy={d().sid}
                          >
                            <span class="font-semibold text-[var(--sy-text)]">
                              {deployTitle(d())}
                            </span>{' '}
                            <span class="text-[var(--sy-text-secondary)]">
                              {d().requester === 'syre' ? 'by Syre' : `asked by ${d().requester}`}
                            </span>{' '}
                            <time
                              class="text-[var(--sy-text-muted)]"
                              datetime={d().created_at}
                              title={absoluteTime(d().created_at)}
                            >
                              {when(d().created_at)}
                            </time>
                            <span class="flex-1" />
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm sy-btn-soft"
                              aria-label={`Open the approval of deploy ${displayId(d().sid)} in Decisions`}
                              onClick={() => app.decisions.open(`d:${d().id}`)}
                            >
                              Open in Decisions
                            </button>
                          </li>
                        )}
                      </For>
                    </ul>
                  </div>
                </Show>

                <Show when={p().incidents.length > 0}>
                  <div class="flex flex-col gap-1">
                    <h3 class="sy-ship-h3">Open incidents · {p().incidents.length}</h3>
                    <ul class="m-0 p-0 list-none flex flex-col gap-1" data-testid="ship-incidents">
                      <For each={p().incidents} keyed={(inc) => inc.id}>
                        {(inc) => {
                          const link = createMemo(() =>
                            incidentIssueLink(inc(), app.issues.issues()),
                          );
                          const decisionLbl = createMemo(() => incidentDecisionLabel(inc().decision));
                          return (
                            <li
                              class={[
                                'sy-ship-incident flex flex-col gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 fs-12.5',
                                { 'sy-ship-selected': selectedSid() === inc().sid },
                              ]}
                              data-incident={inc().sid}
                            >
                              <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
                                <span class="sy-ship-badge sy-ship-bad">✕ Failing</span>{' '}
                                <span class="font-semibold text-[var(--sy-text)]">
                                  {inc().service} {checkKindLabel(inc().kind)}
                                </span>{' '}
                                <span class="text-[var(--sy-text-secondary)]">
                                  in {inc().environment}
                                </span>{' '}
                                <Show when={inc().count > 1}>
                                  <span class="font-mono-ide text-[var(--sy-text-secondary)]">
                                    ×{inc().count}
                                    <span class="sy-sr-only"> failing reports</span>
                                  </span>{' '}
                                </Show>
                                <Show when={inc().flapping}>
                                  <span class="text-[var(--sy-amber)]">flapping</span>{' '}
                                </Show>
                                <span class="text-[var(--sy-text-muted)]">
                                  last seen{' '}
                                  <time
                                    datetime={inc().last_seen}
                                    title={absoluteTime(inc().last_seen)}
                                  >
                                    {when(inc().last_seen)}
                                  </time>
                                </span>{' '}
                                <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">
                                  {displayId(inc().sid)}
                                </span>
                              </div>
                              <Show when={inc().detail}>
                                {(detail) => (
                                  <div
                                    class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)] truncate"
                                    title={detail()}
                                  >
                                    {detail()}
                                  </div>
                                )}
                              </Show>
                              <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-[var(--sy-text-secondary)]">
                                <Show when={inc().rolled_back_sid}>
                                  {(rbs) => (
                                    <span data-testid="incident-rolled-back">
                                      Rolled back deploy{' '}
                                      <span class="font-mono-ide">{displayId(rbs())}</span>
                                    </span>
                                  )}
                                </Show>
                                <Show when={link()}>
                                  {(l) => (
                                    <a
                                      class="sy-focusable inline-flex items-center gap-1 text-[var(--sy-text)] hover:underline"
                                      href={safeHttpUrl(l().href)}
                                      data-testid="incident-issue"
                                    >
                                      Issue{' '}
                                      <Show
                                        when={l().issue}
                                        fallback={<IssueId label={inc().issue_ref} />}
                                      >
                                        {(iss) => <IssueId issue={iss()} />}
                                      </Show>
                                    </a>
                                  )}
                                </Show>
                                <Show when={decisionLbl()}>
                                  <span class="text-[var(--sy-amber)]" data-testid="incident-decision">
                                    {decisionLbl()}
                                  </span>
                                </Show>
                                <Show when={inc().decision === 'capped'}>
                                  <button
                                    type="button"
                                    class="sy-btn sy-btn-sm sy-btn-soft"
                                    data-testid="incident-file"
                                    disabled={!!app.incidents.busy()[inc().id]}
                                    aria-label={`File an issue for incident ${displayId(inc().sid)}`}
                                    onClick={() => void app.incidents.fileIssue(inc().id)}
                                  >
                                    File issue
                                  </button>
                                </Show>
                              </div>
                            </li>
                          );
                        }}
                      </For>
                    </ul>
                  </div>
                </Show>

                <ShipOps project={p().project} now={now()} selectedSid={selectedSid()} />

                <Show when={p().envs.length > 0}>
                <div class="flex flex-col gap-1">
                  <h3 class="sy-ship-h3">Environments</h3>
                  <ul
                    class="m-0 p-0 list-none grid gap-2 sm:grid-cols-2 xl:grid-cols-3"
                    data-testid="ship-environments"
                  >
                    <For each={p().envs} keyed={(env) => env.id}>
                      {(env) => {
                        const rel = createMemo(() =>
                          env().current_release_id
                            ? app.deploys.release(env().current_release_id ?? '')
                            : undefined,
                        );
                        return (
                          <li
                            class={[
                              'rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-3 flex flex-col gap-2 fs-12.5 min-w-0',
                              { 'sy-ship-selected': selectedSid() === env().sid },
                            ]}
                            data-env={env().name}
                            data-env-sid={env().sid}
                          >
                            <div class="flex flex-wrap items-center gap-2">
                              <h4 class="m-0 fs-13 font-semibold text-[var(--sy-text)]">
                                {env().name}
                              </h4>{' '}
                              <span
                                class={[
                                  'rounded-full px-2 py-0.5 fs-10.5 font-semibold uppercase tracking-wide',
                                  {
                                    'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]':
                                      env().kind === 'production',
                                    'bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]':
                                      env().kind !== 'production',
                                  },
                                ]}
                                data-kind={env().kind}
                              >
                                {env().kind === 'production' ? 'Production' : 'Staging'}
                              </span>{' '}
                              <span
                                class="fs-11.5 text-[var(--sy-text-secondary)]"
                                data-testid="env-approval"
                              >
                                {env().requires_approval ? 'Approval required' : 'Deploys by itself'}
                              </span>
                            </div>
                            <Show
                              when={env().deployer === 'gitops'}
                              fallback={
                                <div class="text-[var(--sy-text-secondary)]" data-testid="env-machines">
                                  {env().targets.length
                                    ? `On ${env().targets.map((t) => t.name).join(', ')}`
                                    : 'No machines yet'}
                                </div>
                              }
                            >
                              <div class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)] break-all" data-testid="env-gitops">
                                {gitopsSummary(env().gitops)}
                              </div>
                            </Show>
                            <Show
                              when={env().current_release_sid}
                              fallback={
                                <div class="text-[var(--sy-text-muted)]" data-testid="env-release">
                                  Runs nothing yet
                                </div>
                              }
                            >
                              {(relSid) => (
                                <div class="flex flex-col gap-1" data-testid="env-release">
                                  <div class="text-[var(--sy-text)]">
                                    Runs <span class="font-mono-ide">{displayId(relSid())}</span>
                                  </div>
                                  <Show when={rel()}>
                                    {(r) => (
                                      <>
                                        <ul
                                          class="m-0 p-0 list-none flex flex-col gap-0.5"
                                          aria-label="Services"
                                        >
                                          <For each={r().services} keyed={(s) => s.name}>
                                            {(s) => (
                                              <li
                                                class="break-words text-[var(--sy-text-secondary)]"
                                                data-service={s().name}
                                              >
                                                <span class="text-[var(--sy-text)]">{s().name}</span>{' '}
                                                · {s().repo} at{' '}
                                                <span class="font-mono-ide" title={s().sha}>
                                                  {shortSha(s().sha)}
                                                </span>{' '}
                                                ·{' '}
                                                <span
                                                  class="font-mono-ide"
                                                  title={s().artifact.digest}
                                                >
                                                  {s().artifact.name} {shortDigest(s().artifact.digest)}
                                                </span>
                                              </li>
                                            )}
                                          </For>
                                        </ul>
                                        <ul
                                          class="m-0 p-0 list-none flex flex-wrap gap-x-3 text-[var(--sy-text-muted)]"
                                          aria-label="Commits"
                                        >
                                          <For each={r().repos} keyed={(repo) => repo.repo_id}>
                                            {(repo) => (
                                              <li data-repo={repo().repo}>
                                                {repo().repo}{' '}
                                                <span class="font-mono-ide" title={repo().sha}>
                                                  {shortSha(repo().sha)}
                                                </span>
                                              </li>
                                            )}
                                          </For>
                                        </ul>
                                      </>
                                    )}
                                  </Show>
                                </div>
                              )}
                            </Show>
                            <Show when={env().last_deploy}>
                              {(d) => (
                                <div class="text-[var(--sy-text-muted)]">
                                  Last deploy{' '}
                                  <span class="font-mono-ide">{displayId(d().sid)}</span>{' '}
                                  <span class="sy-ship-state" data-tone={deployTone(d().state)}>
                                    {deployGlyph(d().state)} {deployStateLabel(d().state)}
                                  </span>{' '}
                                  <time
                                    datetime={d().finished_at ?? d().created_at}
                                    title={absoluteTime(d().finished_at ?? d().created_at)}
                                  >
                                    {when(d().finished_at ?? d().created_at)}
                                  </time>
                                </div>
                              )}
                            </Show>
                          </li>
                        );
                      }}
                    </For>
                  </ul>
                </div>

                <div class="flex flex-col gap-1">
                  <h3 class="sy-ship-h3">Recent deploys</h3>
                  <ul class="m-0 p-0 list-none flex flex-col" data-testid="ship-deploys">
                    <For
                      each={p().deploys} keyed={(d) => d.id}
                      fallback={
                        <li class="py-1.5 fs-12.5 text-[var(--sy-text-muted)]">No deploys yet.</li>
                      }
                    >
                      {(d) => (
                        <li
                          class="flex flex-wrap items-center gap-x-3 gap-y-0.5 py-1.5 border-b border-[var(--sy-hairline)] fs-12.5"
                          data-deploy={d().sid}
                          data-state={d().state}
                        >
                          <span class="sy-ship-state min-w-[8.5rem]" data-tone={deployTone(d().state)}>
                            {deployGlyph(d().state)} {deployStateLabel(d().state)}
                          </span>{' '}
                          <span class="font-mono-ide text-[var(--sy-text-muted)]">
                            {displayId(d().sid)}
                          </span>{' '}
                          <span class="text-[var(--sy-text)]">
                            <span class="font-mono-ide">{displayId(d().release_sid)}</span> →{' '}
                            {d().environment}
                          </span>{' '}
                          <span class="text-[var(--sy-text-secondary)]">
                            {deployTriggerLabel(d().trigger)}
                          </span>{' '}
                          <span class="text-[var(--sy-text-secondary)]">
                            {d().requester === 'syre' ? 'by Syre' : `by ${d().requester}`}
                            {d().approver ? `, approved by ${d().approver}` : ''}
                          </span>{' '}
                          <span class="flex-1" />
                          <span class="text-[var(--sy-text-muted)]">
                            <time
                              datetime={d().created_at}
                              title={`Asked ${absoluteTime(d().created_at)}`}
                            >
                              {when(d().created_at)}
                            </time>
                            <Show when={d().finished_at}>
                              {(fin) => (
                                <>
                                  {' '}· ended{' '}
                                  <time datetime={fin()} title={`Ended ${absoluteTime(fin())}`}>
                                    {when(fin())}
                                  </time>
                                </>
                              )}
                            </Show>
                          </span>
                          <Show when={d().gitops}>
                            {(g) => (
                              <div class="basis-full">
                                <GitOpsDeployInfo gitops={g()} env={p().envs.find((e) => e.id === d().environment_id)} />
                              </div>
                            )}
                          </Show>
                        </li>
                      )}
                    </For>
                  </ul>
                </div>
                </Show>
              </section>
            )}
          </For>
        </div>
      </div>
    </div>
  );
}

export default MobileShip;
