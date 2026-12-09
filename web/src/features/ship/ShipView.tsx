import { useInRouter, useParams } from '@solidjs/router';
import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Issue, Project } from '../../core/models/syre.models';
import { parseSid, routeSid } from '../../core/routing/sid-links';
import { deployTitle } from '../../core/state/decisions.store';
import { displayId } from '../../shared/DisplayId';
import { IssueId } from '../../shared/IssueId';
import { Collapse } from '../../shared/motion/Collapse';
import { PresenceList } from '../../shared/motion/PresenceList';
import {
  type DeployState,
  type DeployView,
  type Environment,
  deployStateLabel,
  deployTone,
  deployTriggerLabel,
  releaseServicePins,
} from '../deploy/deploy.models';
import {
  type IncidentView,
  checkKindLabel,
  incidentDecisionLabel,
} from '../incident/incident.models';
import { RECENT_DEPLOYS, decisionTimingLine } from './ship.models';
import { safeHttpUrl } from '../../shared/safe-url';
import { ShipOps, hasShipOps, useShipOpsLoad } from '../ops/ShipOps';
import { GitOpsDeployInfo } from '../deploy/DeployOpsParts';
import { gitopsSummary } from '../deploy/deploy.models';
import { absoluteTime, timeAgo } from '../../shared/duration';
import { shortSha } from '../../shared/digest';

/** A glyph beside a deploy's state, so the state never rests on color alone. */
export function deployGlyph(state: DeployState): string {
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

/** Where an incident's issue opens in Plan, and the issue when the app holds it. */
export function incidentIssueLink(
  inc: Pick<IncidentView, 'issue_id' | 'issue_ref'>,
  issues: readonly Issue[],
): { href: string; route: string[]; issue?: Issue } | null {
  if (!inc.issue_id && !inc.issue_ref) return null;
  const issue = inc.issue_id ? issues.find((i) => i.id === inc.issue_id) : undefined;
  if (issue) return { href: `/plan/${issue.sid}`, route: ['/plan', issue.sid], issue };
  const sid = routeSid(inc.issue_ref ?? '');
  return parseSid(sid)?.prefix === 'i'
    ? { href: `/plan/${sid}`, route: ['/plan', sid] }
    : { href: '/plan', route: ['/plan'] };
}

function stateToneClass(tone: ReturnType<typeof deployTone>): string {
  switch (tone) {
    case 'ok':
      return 'font-semibold text-[var(--sy-green)]';
    case 'bad':
      return 'font-semibold text-[var(--sy-red)]';
    case 'waiting':
      return 'font-semibold text-[var(--sy-amber)]';
    case 'active':
      return 'font-semibold text-[var(--sy-blue)]';
    case 'muted':
      return 'font-normal text-[var(--sy-text-muted)]';
  }
}

interface ShipProject {
  project: Project;
  envs: Environment[];
  deploys: DeployView[];
  incidents: IncidentView[];
  awaiting: DeployView[];
}

export interface ShipViewProps {
  /** Optional explicit sid override (defaults to `/ship/:sid?` route param). */
  sid?: string;
}

/**
 * Ship (docs/design/factory.md, "Deploys" and "Checks and incidents"): for each project with
 * environments, the deploys waiting for approval (each opens its card in Decisions), its open
 * incidents, its environments in promotion order with the release each runs, and its recent
 * deploys. One line on top says how fast and how often people approve. No charts. Live
 * through `fleet.update` (`deploy`, `environment`, `incident`).
 */
export function ShipView(props: ShipViewProps) {
  const app = useApp();
  const inRouter = useInRouter();
  const params = inRouter ? useParams<{ sid?: string }>() : { sid: undefined };

  /** An incident's or environment's sid from `/ship/:sid`: it is outlined and scrolled to. */
  const selectedSid = createMemo(() => routeSid(props.sid ?? params.sid ?? ''));

  /** Relative times move on by themselves. */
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

  // Each environment's current release, fetched once.
  createEffect(
    () =>
      shipping()
        .flatMap((p) => p.envs.map((e) => e.current_release_id ?? ''))
        .filter(Boolean),
    (ids) => {
      for (const id of ids) {
        void app.deploys.ensureRelease(id);
      }
    },
  );

  // `/ship/:sid`: bring the incident or environment into view once it is shown.
  createEffect(
    () => ({ sid: selectedSid(), hasShipping: shipping().length > 0 }),
    ({ sid, hasShipping }) => {
      if (!sid || !hasShipping || typeof document === 'undefined') return;
      const timer = setTimeout(() => {
        document
          .querySelector(
            `[data-incident="${sid}"], [data-env-sid="${sid}"], [data-application="${sid}"], [data-schedule="${sid}"], [data-source="${sid}"]`,
          )
          ?.scrollIntoView({ block: 'nearest' });
      });
      return () => clearTimeout(timer);
    },
  );

  function release(env: Environment) {
    return env.current_release_id ? app.deploys.release(env.current_release_id) : undefined;
  }

  function targetNames(env: Environment): string {
    return env.targets.map((t) => t.name).join(', ');
  }

  function issueLink(inc: IncidentView) {
    return incidentIssueLink(inc, app.issues.issues());
  }

  function openApproval(d: DeployView): void {
    app.decisions.open(`d:${d.id}`);
  }

  function fileIssue(inc: IncidentView): void {
    void app.incidents.fileIssue(inc.id);
  }

  function when(iso: string | undefined): string {
    return timeAgo(iso, now());
  }

  return (
    <div class="block h-full overflow-y-auto">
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
          each={shipping()}
          keyed={(p) => p.project.id}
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

              <Collapse when={p().awaiting.length > 0 && p().awaiting}>
                {(awaiting) => (
                  <div class="flex flex-col gap-1">
                    <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
                      Waiting for approval · {awaiting().length}
                    </h3>
                    <ul class="m-0 p-0 list-none" data-testid="ship-awaiting">
                      <PresenceList each={awaiting()} keyOf={(d) => d.id} gap={1}>
                        {(d) => (
                          <div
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
                              onClick={() => openApproval(d())}
                            >
                              Open in Decisions
                            </button>
                          </div>
                        )}
                      </PresenceList>
                    </ul>
                  </div>
                )}
              </Collapse>

              <Show when={p().incidents.length > 0}>
                <div class="flex flex-col gap-1">
                  <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
                    Open incidents · {p().incidents.length}
                  </h3>
                  <ul class="m-0 p-0 list-none flex flex-col gap-1" data-testid="ship-incidents">
                    <For each={p().incidents} keyed={(inc) => inc.id}>
                      {(inc) => {
                        const link = createMemo(() => issueLink(inc()));
                        const decLabel = createMemo(() => incidentDecisionLabel(inc().decision));
                        return (
                          <li
                            class={[
                              'sy-ship-incident flex flex-col gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 fs-12.5',
                              {
                                'sy-ship-selected shadow-[inset_0_0_0_1px_var(--sy-accent-tab)]':
                                  selectedSid() === inc().sid,
                              },
                            ]}
                            data-incident={inc().sid}
                          >
                            <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
                              <span class="sy-ship-badge sy-ship-bad rounded-full px-2 py-[1px] fs-11 font-semibold whitespace-nowrap text-[var(--sy-red)] bg-[var(--sy-red-soft)]">
                                ✕ Failing
                              </span>{' '}
                              <span class="font-semibold text-[var(--sy-text)]">
                                {inc().service} {checkKindLabel(inc().kind)}
                              </span>{' '}
                              <span class="text-[var(--sy-text-secondary)]">
                                in {inc().environment}
                              </span>{' '}
                              <Show when={inc().count > 1}>
                                <span class="font-mono-ide text-[var(--sy-text-secondary)]">
                                  ×{inc().count}
                                  <span class="sr-only"> failing reports</span>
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
                                {(rbSid) => (
                                  <>
                                    <span data-testid="incident-rolled-back">
                                      Rolled back deploy{' '}
                                      <span class="font-mono-ide">{displayId(rbSid())}</span>
                                    </span>{' '}
                                  </>
                                )}
                              </Show>

                              <Show when={link()}>
                                {(l) => (
                                  <>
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
                                    </a>{' '}
                                  </>
                                )}
                              </Show>

                              <Show when={decLabel()}>
                                {(label) => (
                                  <>
                                    <span
                                      class="text-[var(--sy-amber)]"
                                      data-testid="incident-decision"
                                    >
                                      {label()}
                                    </span>{' '}
                                  </>
                                )}
                              </Show>

                              <Show when={inc().decision === 'capped'}>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-soft"
                                  data-testid="incident-file"
                                  disabled={app.incidents.busy.has(inc().id)}
                                  aria-label={`File an issue for incident ${displayId(inc().sid)}`}
                                  onClick={() => fileIssue(inc())}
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
                <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
                  Environments
                </h3>
                <ul
                  class="m-0 p-0 list-none grid gap-2 sm:grid-cols-2 xl:grid-cols-3"
                  data-testid="ship-environments"
                >
                  <For each={p().envs} keyed={(e) => e.id}>
                    {(env) => {
                      const rel = createMemo(() => release(env()));
                      return (
                        <li
                          class={[
                            'rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-3 flex flex-col gap-2 fs-12.5 min-w-0',
                            {
                              'sy-ship-selected shadow-[inset_0_0_0_1px_var(--sy-accent-tab)]':
                                selectedSid() === env().sid,
                            },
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
                                {env().targets.length ? `On ${targetNames(env())}` : 'No machines yet'}
                              </div>
                            }
                          >
                            <div class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)] break-all" data-testid="env-gitops">
                              {gitopsSummary(env().gitops)}
                              {env().gitops?.argocd ? ` · Argo CD ${env().gitops?.argocd?.application}` : ''}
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
                                              </span>
                                              <For each={releaseServicePins(s())} keyed={(p) => p.digest}>
                                                {(pin) => (
                                                  <>
                                                    {' · '}
                                                    <span class="font-mono-ide" title={pin().digest}>
                                                      {pin().label}
                                                    </span>
                                                  </>
                                                )}
                                              </For>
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
                                              <Show when={repo().external === 'passed'}>
                                                {' '}
                                                <span class="text-[var(--sy-green)]" data-testid="release-gate-passed">
                                                  ✓ external CI passed
                                                </span>
                                              </Show>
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
                            {(d) => {
                              const toneVal = createMemo(() => deployTone(d().state));
                              const ts = createMemo(() => d().finished_at ?? d().created_at);
                              return (
                                <div class="text-[var(--sy-text-muted)]">
                                  Last deploy{' '}
                                  <span class="font-mono-ide">{displayId(d().sid)}</span>{' '}
                                  <span
                                    class={[
                                      'sy-ship-state whitespace-nowrap',
                                      stateToneClass(toneVal()),
                                    ]}
                                    data-tone={toneVal()}
                                  >
                                    {deployGlyph(d().state)} {deployStateLabel(d().state)}
                                  </span>{' '}
                                  <time datetime={ts()} title={absoluteTime(ts())}>
                                    {when(ts())}
                                  </time>
                                </div>
                              );
                            }}
                          </Show>
                        </li>
                      );
                    }}
                  </For>
                </ul>
              </div>

              <div class="flex flex-col gap-1">
                <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
                  Recent deploys
                </h3>
                <ul class="m-0 p-0 list-none flex flex-col" data-testid="ship-deploys">
                  <For
                    each={p().deploys}
                    keyed={(d) => d.id}
                    fallback={
                      <li class="py-1.5 fs-12.5 text-[var(--sy-text-muted)]">No deploys yet.</li>
                    }
                  >
                    {(d) => {
                      const toneVal = createMemo(() => deployTone(d().state));
                      return (
                        <li
                          class="flex flex-wrap items-center gap-x-3 gap-y-0.5 py-1.5 border-b border-[var(--sy-hairline)] fs-12.5"
                          data-deploy={d().sid}
                          data-state={d().state}
                        >
                          <span
                            class={[
                              'sy-ship-state min-w-[8.5rem] whitespace-nowrap',
                              stateToneClass(toneVal()),
                            ]}
                            data-tone={toneVal()}
                          >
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
                                  {' '}
                                  · ended{' '}
                                  <time datetime={fin()} title={`Ended ${absoluteTime(fin())}`}>
                                    {when(fin())}
                                  </time>
                                </>
                              )}
                            </Show>
                          </span>
                          <Show when={d().gitops}>
                            {(g) => (
                              <div class="basis-full pl-1">
                                <GitOpsDeployInfo gitops={g()} env={p().envs.find((e) => e.id === d().environment_id)} />
                              </div>
                            )}
                          </Show>
                        </li>
                      );
                    }}
                  </For>
                </ul>
              </div>
              </Show>
            </section>
          )}
        </For>
      </div>
    </div>
  );
}

export default ShipView;
