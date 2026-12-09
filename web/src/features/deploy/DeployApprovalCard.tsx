import { For, Show, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { type DeployView, changedServices, commitRange } from './deploy.models';

const CHANGE_LABEL: Record<string, string> = {
  added: 'new',
  changed: 'new build',
  removed: 'removed',
  unchanged: 'unchanged',
};

export interface DeployApprovalCardProps {
  deploy: DeployView;
  /** Still waiting for a decision (false shows the receipt). Default: true. */
  pending?: boolean;
  /** The decision made here, for the receipt. */
  decided?: 'approve' | 'deny';
  /** Called once a decision went through. */
  onDecision?: (decision: 'approve' | 'deny') => void;
}

/**
 * A deploy waiting for a person's approval, as a Decisions card (desktop and phone): where
 * it goes, the commits it brings per repo since what the environment runs and the pipeline
 * runs that passed them, and which services change. Approve and Deny are REST calls from
 * this session; the Orchestrator can ask for a deploy but never approve one.
 */
export function DeployApprovalCard(props: DeployApprovalCardProps) {
  const app = useApp();

  const [note, setNote] = createSignal('');
  const pending = () => props.pending ?? true;
  const changes = createMemo(() => changedServices(props.deploy));
  const busy = createMemo(() => app.deploys.busy.has(props.deploy.id));

  const requester = createMemo(() => {
    const r = props.deploy.requester;
    if (r === 'syre') {
      return props.deploy.trigger === 'promote'
        ? 'Syre: it succeeded in the environment before'
        : 'Syre: a new release';
    }
    if (r === 'orchestrator') return 'The orchestrator';
    return r;
  });

  function changeLabel(change: string): string {
    return CHANGE_LABEL[change] ?? change;
  }

  async function decide(decision: 'approve' | 'deny'): Promise<void> {
    if (await app.deploys.decide(props.deploy, decision, note().trim() || undefined)) {
      props.onDecision?.(decision);
    }
  }

  return (
    <article
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3"
      data-testid="decision-deploy"
      data-deploy={props.deploy.sid}
    >
      <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
        Deploy to {props.deploy.environment} · {displayId(props.deploy.sid)}
      </div>
      <h3
        class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]"
        data-testid="deploy-title"
      >
        Release {displayId(props.deploy.release_sid)} of {props.deploy.project} to{' '}
        {props.deploy.environment}
      </h3>

      <dl class="sy-dec-facts m-0 fs-12.5">
        <dt>Replaces</dt>
        <dd data-testid="deploy-from">
          {props.deploy.from_release_sid
            ? `Release ${displayId(props.deploy.from_release_sid)}`
            : 'Nothing yet: the first release here'}
        </dd>
        <dt>Commits</dt>
        <dd>
          <ul class="m-0 p-0 list-none space-y-0.5" data-testid="deploy-commits">
            <For each={props.deploy.commits} keyed={(c) => c.repo_id}>
              {(c) => (
                <li>
                  <span class="font-semibold">{c().repo}</span>
                  <span class="font-mono-ide fs-11.5"> {commitRange(c())}</span>
                  <span class="text-[var(--sy-text-muted)]">
                    {' '}
                    · pipeline {displayId(c().run_sid)}{' '}
                  </span>
                  <span class="text-[var(--sy-green)]" data-testid="deploy-pipeline">
                    passed
                  </span>
                </li>
              )}
            </For>
          </ul>
        </dd>
        <dt>Services</dt>
        <dd data-testid="deploy-services">
          <Show
            when={changes().length > 0}
            fallback="None change (the same builds again)."
          >
            <For each={changes()} keyed={(s) => s.name}>
              {(s, i) => (
                <>
                  <span>
                    {s().name}{' '}
                    <span class="text-[var(--sy-text-muted)]">({changeLabel(s().change)})</span>
                  </span>
                  {i() === changes().length - 1 ? '' : ', '}
                </>
              )}
            </For>
          </Show>
        </dd>
        <dt>Asked by</dt>
        <dd data-testid="deploy-requester">{requester()}</dd>
      </dl>

      <Show
        when={pending()}
        fallback={
          <p class="m-0 fs-12.5 text-[var(--sy-green)]" role="status" data-testid="deploy-decided">
            {props.decided === 'deny'
              ? 'Denied: nothing was deployed.'
              : 'Approved: the deploy is on its way.'}
          </p>
        }
      >
        <input
          type="text"
          class="sy-field w-full fs-12.5"
          placeholder="Note if you deny (optional)"
          aria-label="Note if you deny (optional)"
          data-testid="deploy-note"
          value={note()}
          onInput={(e) => setNote(e.currentTarget.value)}
        />
        <div class="flex flex-wrap gap-2">
          <button
            type="button"
            class="sy-btn sy-btn-primary h-10"
            data-testid="deploy-approve"
            disabled={busy()}
            onClick={() => void decide('approve')}
          >
            <Icon name="check" size={12} />
            Approve deploy to {props.deploy.environment}
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-soft h-10"
            data-testid="deploy-deny"
            disabled={busy()}
            onClick={() => void decide('deny')}
          >
            Deny
          </button>
        </div>
        <Show when={app.deploys.error()}>
          {(err) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="deploy-error">
              {err()}
            </p>
          )}
        </Show>
        <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
          The target machines fetch the release, start it and check its health; one that fails goes
          back to the release it ran before, with no approval.
        </p>
      </Show>
    </article>
  );
}

export default DeployApprovalCard;
