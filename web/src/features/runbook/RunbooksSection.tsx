import { For, Show, createMemo } from 'solid-js';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { type Environment } from '../deploy/deploy.models';
import { ProofLine, StepChips, ToneChip } from './RunbookParts';
import {
  type ApplicationView,
  type RunbookView,
  applicationStateLabel,
  applicationTone,
  stepSummary,
  targetStateLabel,
  targetTone,
} from './runbook.models';
import './runbook.css';
import { absoluteTime, timeAgo } from '../../shared/duration';
import { shortSha } from '../../shared/digest';

/** One environment's latest application of a runbook: its state, and each machine's steps. */
export function ApplicationSummary(props: { application: ApplicationView; now: number; selected?: boolean }) {
  const app = useApp();
  return (
    <div
      class={[
        'flex flex-col gap-1.5 min-w-0 rounded-[var(--sy-radius-md)] px-2 py-1.5',
        { 'shadow-[inset_0_0_0_1px_var(--sy-accent-tab)]': props.selected },
      ]}
      data-testid="runbook-application"
      data-application={props.application.sid}
      data-state={props.application.state}
    >
      <div class="flex flex-wrap items-center gap-x-2 gap-y-1 fs-12">
        <ToneChip tone={applicationTone(props.application.state)} testId="runbook-application-state">
          {applicationStateLabel(props.application.state)}
        </ToneChip>
        <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">{displayId(props.application.sid)}</span>
        <span class="text-[var(--sy-text-secondary)]">
          at <span class="font-mono-ide">{shortSha(props.application.sha)}</span>
          {props.application.approver ? `, approved by ${props.application.approver}` : ''}
        </span>
        <time
          class="text-[var(--sy-text-muted)]"
          datetime={props.application.updated_at}
          title={absoluteTime(props.application.updated_at)}
        >
          {timeAgo(props.application.updated_at, props.now)}
        </time>
        <Show when={props.application.state === 'awaiting_approval'}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            aria-label={`Open the approval of runbook application ${displayId(props.application.sid)} in Decisions`}
            onClick={() => app.decisions.open(`ap:${props.application.id}`)}
          >
            Open in Decisions
          </button>
        </Show>
      </div>
      <Show when={props.application.error}>
        {(err) => <p class="m-0 fs-11.5 text-[var(--sy-red)] break-words">{err()}</p>}
      </Show>
      <ul class="m-0 p-0 list-none flex flex-col gap-1" aria-label="Machines">
        <For each={props.application.targets} keyed={(t) => t.machine_id}>
          {(t) => (
            <li class="flex flex-col gap-1 min-w-0" data-machine={t().machine}>
              <div class="flex flex-wrap items-center gap-2 fs-11.5">
                <span class="font-semibold text-[var(--sy-text)]">{t().machine}</span>
                <ToneChip tone={targetTone(t().state)}>{targetStateLabel(t().state)}</ToneChip>
                <Show when={t().error}>
                  {(err) => <span class="text-[var(--sy-red)] break-words">{err()}</span>}
                </Show>
              </div>
              <Show when={(t().steps?.length ?? 0) > 0}>
                <StepChips steps={t().steps ?? []} label={`Steps on ${t().machine}`} testId="runbook-target-steps" />
              </Show>
            </li>
          )}
        </For>
      </ul>
    </div>
  );
}

/** One repo's runbook: its revision, proofs, and what each environment ran of it. */
function RunbookCardRow(props: {
  projectId: string;
  view: RunbookView;
  envs: readonly Environment[];
  now: number;
  selectedSid: string;
}) {
  const app = useApp();
  const rev = createMemo(() => props.view.revision);
  const latestFor = (envId: string) => props.view.applications.find((a) => a.environment_id === envId);
  const applyBusy = (envId: string) => !!app.runbooks.busy()[`apply:${props.view.repo_id}:${envId}`];
  return (
    <li
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-3 flex flex-col gap-2 fs-12.5 min-w-0"
      data-testid="runbook"
      data-repo={props.view.repo}
    >
      <div class="flex flex-wrap items-center gap-2">
        <h4 class="m-0 fs-13 font-semibold text-[var(--sy-text)]">{props.view.repo}</h4>
        <span class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]" title={rev().sha}>
          {shortSha(rev().sha)}
        </span>
        <span class="text-[var(--sy-text-secondary)]">
          {rev().steps.length} {rev().steps.length === 1 ? 'step' : 'steps'}
        </span>
        <Show when={rev().privileged}>
          <ToneChip tone="bad" testId="runbook-privileged" title="Some steps run as root (sudo -n)">
            privileged
          </ToneChip>
        </Show>
        <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">pipeline {displayId(rev().run_sid)}</span>
      </div>
      <Show when={rev().problem}>
        {(p) => (
          <p class="m-0 fs-12 text-[var(--sy-red)] break-words" role="alert" data-testid="runbook-problem">
            Cannot be applied: {p()}
          </p>
        )}
      </Show>
      <Show when={rev().steps.length > 0}>
        <details class="fs-11.5">
          <summary class="text-[var(--sy-text-secondary)]">Steps</summary>
          <ol class="m-0 mt-1 pl-5 space-y-0.5">
            <For each={rev().steps} keyed={(s) => s.name}>
              {(s) => (
                <li class="break-words">
                  <span class="text-[var(--sy-text)]">{s().name}</span>
                  {s().privileged ? ' (root)' : ''}{' '}
                  <span class="font-mono-ide text-[var(--sy-text-muted)]">{stepSummary(s())}</span>
                </li>
              )}
            </For>
          </ol>
        </details>
      </Show>
      <div class="flex flex-col gap-1" aria-label="Proofs">
        <For
          each={props.view.proofs}
          keyed={(p) => p.id}
          fallback={<span class="fs-11.5 text-[var(--sy-text-muted)]">Not proven yet: a proof runs when it is first applied.</span>}
        >
          {(p) => <ProofLine proof={p()} />}
        </For>
      </div>
      <ul class="m-0 p-0 list-none flex flex-col gap-1.5" aria-label="Environments">
        <For each={props.envs} keyed={(e) => e.id}>
          {(env) => {
            const latest = createMemo(() => latestFor(env().id));
            return (
              <li class="flex flex-col gap-1 border-t border-[var(--sy-hairline)] pt-1.5 min-w-0" data-env={env().name}>
                <div class="flex flex-wrap items-center gap-2">
                  <span class="font-semibold text-[var(--sy-text)]">{env().name}</span>
                  <Show when={!latest()}>
                    <span class="text-[var(--sy-text-muted)]">never applied</span>
                  </Show>
                  <span class="flex-1" />
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    data-testid="runbook-apply"
                    disabled={!!rev().problem || applyBusy(env().id) || env().targets.length === 0}
                    title={env().targets.length === 0 ? `${env().name} has no machines yet` : undefined}
                    aria-label={`Apply ${props.view.repo}'s runbook to ${env().name}`}
                    onClick={() => void app.runbooks.requestApply(props.projectId, props.view.repo_id, env().id)}
                  >
                    Apply
                  </button>
                </div>
                <Show when={latest()}>
                  {(a) => (
                    <ApplicationSummary application={a()} now={props.now} selected={props.selectedSid === a().sid} />
                  )}
                </Show>
              </li>
            );
          }}
        </For>
      </ul>
    </li>
  );
}

/**
 * Ship → a project's runbooks (docs/design/runbooks.md): each repo's latest revision with its
 * steps, its proofs (an unavailable one says so: nothing ran it on a guest), and for each
 * environment the latest application with every machine's steps (satisfied, applied,
 * failed), and Apply. An application waiting for a person opens in Decisions.
 */
export function RunbooksSection(props: { projectId: string; now: number; selectedSid: string }) {
  const app = useApp();
  const views = createMemo(() => app.runbooks.runbooksFor(props.projectId));
  const envs = createMemo(() => app.deploys.environmentsFor(props.projectId).filter((e) => e.deployer !== 'gitops'));
  return (
    <Show when={views().length > 0}>
      <div class="flex flex-col gap-1" data-testid="ship-runbooks">
        <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
          Runbooks · {views().length}
        </h3>
        <Show when={app.runbooks.error()}>
          {(err) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="runbook-error">
              {err()}
            </p>
          )}
        </Show>
        <ul class="m-0 p-0 list-none grid gap-2 lg:grid-cols-2">
          <For each={views()} keyed={(v) => v.repo_id}>
            {(v) => (
              <RunbookCardRow
                projectId={props.projectId}
                view={v()}
                envs={envs()}
                now={props.now}
                selectedSid={props.selectedSid}
              />
            )}
          </For>
        </ul>
      </div>
    </Show>
  );
}
