import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { shortSha } from '../deploy/deploy.models';
import { FileChangeView, PlanBlock, ProofLine, StepChips } from './RunbookParts';
import {
  type ApplicationView,
  grantScopeText,
  imageLabel,
  plannedChanges,
  reasonText,
} from './runbook.models';
import './runbook.css';

export interface RunbookApprovalCardProps {
  application: ApplicationView;
  pending: boolean;
  decided?: 'approve' | 'deny';
  onDecision: (decision: 'approve' | 'deny') => void;
}

/**
 * A runbook application waiting for a person, in Decisions (the desktop dialog and the
 * phone's full-screen sheet): why it waits, a prominent warning when it was never proven on
 * a guest, each proof, each target's plan (a tofu step's redacted plan), and its scripts as
 * the diff against the version last applied in the environment (or whole on a first apply).
 * Approving grants the environment this exact digest; the card says so.
 */
export function RunbookApprovalCard(props: RunbookApprovalCardProps) {
  const app = useApp();
  const [note, setNote] = createSignal('');
  const card = createMemo(() => app.runbooks.card(props.application.id));
  const cardError = createMemo(() => app.runbooks.cardErrors()[props.application.id] ?? '');
  const busy = createMemo(() => !!app.runbooks.busy()[props.application.id]);
  const view = createMemo(() => card()?.application ?? props.application);
  const firstApply = createMemo(() => !!card() && !card()?.against);

  createEffect(
    () => props.application.id,
    (id) => {
      void app.runbooks.ensureCard(id);
    },
  );

  const requester = createMemo(() => {
    const r = view().requester;
    return r === 'orchestrator' ? 'The orchestrator' : r;
  });

  const decide = async (decision: 'approve' | 'deny') => {
    if (await app.runbooks.decide(view(), decision, note().trim() || undefined)) {
      props.onDecision(decision);
    }
  };

  return (
    <article
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-3 sm:p-4 space-y-3 min-w-0"
      data-testid="decision-runbook"
      data-application={view().sid}
    >
      <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
        Runbook for {view().environment} · {displayId(view().sid)}
      </div>
      <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)] break-words" data-testid="runbook-title">
        Apply {view().repo}&apos;s runbook at <span class="font-mono-ide fs-15">{shortSha(view().sha)}</span> to{' '}
        {view().environment}
      </h3>

      <ul class="m-0 pl-4 list-disc space-y-0.5 fs-12.5 text-[var(--sy-text)]" data-testid="runbook-reasons" aria-label="Why it waits for you">
        <For each={card()?.reasons ?? view().reasons ?? []} keyed={(r) => r}>
          {(r) => <li data-reason={r()}>{reasonText(r(), view().environment)}</li>}
        </For>
      </ul>

      <Show when={card()?.unproven}>
        {(text) => (
          <div
            class="flex items-start gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-amber-soft)] px-3 py-2 fs-12.5 text-[var(--sy-amber)]"
            role="note"
            data-testid="runbook-unproven"
          >
            <span class="shrink-0 mt-0.5" aria-hidden="true">
              <Icon name="alert" size={14} />
            </span>
            <span class="font-semibold">{text()}</span>
          </div>
        )}
      </Show>

      <dl class="sy-rb-facts fs-12.5">
        <dt>Machines</dt>
        <dd>
          <ul class="m-0 p-0 list-none space-y-0.5" data-testid="runbook-targets">
            <For each={view().targets} keyed={(t) => t.machine_id}>
              {(t) => (
                <li class="break-words">
                  <span class="font-semibold">{t().machine}</span>{' '}
                  <span class="text-[var(--sy-text-muted)]">
                    {imageLabel(t().image)}
                    {t().arch ? ` ${t().arch}` : ''}
                  </span>
                </li>
              )}
            </For>
          </ul>
        </dd>
        <dt>Against</dt>
        <dd data-testid="runbook-against">
          <Show when={card()} fallback="…">
            <Show
              when={card()?.against}
              fallback="Nothing yet: the first apply here. Every file is shown whole."
            >
              {(a) => (
                <>
                  The version last applied here, {a().repo} at <span class="font-mono-ide">{shortSha(a().sha)}</span>
                </>
              )}
            </Show>
          </Show>
        </dd>
        <dt>Root</dt>
        <dd data-testid="runbook-privileged">
          {view().privileged ? 'Some steps run as root (sudo -n on the machines).' : 'No step runs as root.'}
        </dd>
        <dt>Asked by</dt>
        <dd data-testid="runbook-requester">{requester()}</dd>
        <dt>Grant</dt>
        <dd data-testid="runbook-grant" title={view().digest}>
          {grantScopeText(view())}
        </dd>
      </dl>

      <section class="space-y-1.5" aria-label="Proofs">
        <h4 class="m-0 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">Proof on a disposable guest</h4>
        <For
          each={view().proofs}
          keyed={(p) => p.id}
          fallback={<p class="m-0 fs-12 text-[var(--sy-text-muted)]">No proof recorded.</p>}
        >
          {(p) => (
            <div class="space-y-1">
              <ProofLine proof={p()} />
              <Show when={(p().first?.length ?? 0) > 0 || (p().second?.length ?? 0) > 0}>
                <details class="fs-11.5">
                  <summary class="cursor-pointer text-[var(--sy-text-secondary)]">Both passes on the guest</summary>
                  <div class="mt-1 space-y-1.5">
                    <div class="text-[var(--sy-text-muted)]">First pass</div>
                    <StepChips steps={p().first ?? []} label={`First pass on ${imageLabel(p().image)}`} />
                    <div class="text-[var(--sy-text-muted)]">Second pass (every step must be satisfied)</div>
                    <StepChips steps={p().second ?? []} label={`Second pass on ${imageLabel(p().image)}`} />
                  </div>
                </details>
              </Show>
            </div>
          )}
        </For>
      </section>

      <Show when={card()?.plans?.length}>
        <section class="space-y-2" aria-label="Plans" data-testid="runbook-plans">
          <h4 class="m-0 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">What it would change</h4>
          <For each={card()?.plans ?? []} keyed={(t) => t.machine_id}>
            {(t) => (
              <div class="space-y-1" data-plan-machine={t().machine}>
                <div class="fs-12 text-[var(--sy-text)]">
                  <span class="font-semibold">{t().machine}</span>{' '}
                  <span class="text-[var(--sy-text-muted)]">
                    {plannedChanges(t().steps)} of {t().steps.length} steps would change it
                  </span>
                </div>
                <StepChips steps={t().steps} label={`Plan on ${t().machine}`} />
                <For each={t().steps.filter((s) => s.plan)} keyed={(s) => s.index}>
                  {(s) => (
                    <div class="space-y-0.5">
                      <div class="fs-11.5 text-[var(--sy-text-secondary)]">
                        <span class="font-mono-ide">tofu</span> plan of {s().name}
                      </div>
                      <PlanBlock plan={s().plan ?? ''} label={`Plan of ${s().name} on ${t().machine}`} />
                    </div>
                  )}
                </For>
              </div>
            )}
          </For>
        </section>
      </Show>

      <section class="space-y-1.5" aria-label="Files">
        <h4 class="m-0 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">
          {firstApply() ? 'The runbook and its scripts' : 'What changed since the version last applied'}
        </h4>
        <Show
          when={card()}
          fallback={
            <Show
              when={cardError()}
              fallback={
                <p class="m-0 fs-12 text-[var(--sy-text-muted)]" role="status">
                  Loading the scripts…
                </p>
              }
            >
              {(err) => (
                <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="runbook-card-error">
                  {err()}
                </p>
              )}
            </Show>
          }
        >
          {(c) => (
            <div class="space-y-1.5" data-testid="runbook-files">
              <For each={c().files} keyed={(f) => f.path}>
                {(f) => <FileChangeView file={f()} firstApply={firstApply()} />}
              </For>
            </div>
          )}
        </Show>
      </section>

      <Show
        when={props.pending && view().state === 'awaiting_approval'}
        fallback={
          <p class="m-0 fs-12.5 text-[var(--sy-green)]" role="status" data-testid="runbook-decided">
            {props.decided === 'deny'
              ? 'Denied: nothing runs on the machines.'
              : props.decided === 'approve'
                ? 'Approved: the machines apply it next.'
                : `No longer waiting: ${view().state.replace('_', ' ')}.`}
          </p>
        }
      >
        <input
          type="text"
          class="sy-field w-full fs-12.5"
          placeholder="Note if you deny (optional)"
          aria-label="Note if you deny (optional)"
          data-testid="runbook-note"
          value={note()}
          onInput={(ev) => setNote(ev.currentTarget.value)}
        />
        <div class="flex flex-wrap gap-2">
          <button
            type="button"
            class="sy-btn sy-btn-primary h-10"
            data-testid="runbook-approve"
            disabled={busy() || !card()}
            onClick={() => void decide('approve')}
          >
            <Icon name="check" size={12} />
            Approve on {view().environment}
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-soft h-10"
            data-testid="runbook-deny"
            disabled={busy()}
            onClick={() => void decide('deny')}
          >
            Deny
          </button>
        </div>
        <Show when={app.runbooks.error()}>
          {(err) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="runbook-error">
              {err()}
            </p>
          )}
        </Show>
      </Show>
    </article>
  );
}

export default RunbookApprovalCard;
