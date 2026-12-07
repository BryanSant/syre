import { Show, createMemo } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { RunDigest } from '../../core/models/syre.models';
import { compareTimes } from '../../shared/time-order';
import { CheckoutPrepSection, PrepareFailureNote } from './CheckoutPrep';
import { isPrepareFailure } from './checkout-prep';

/**
 * An issue's checkout prep (Plan → the issue): a failed prep (its digest's failure category
 * "prepare") with its redacted output, and how its latest run's checkouts were prepared.
 */
export function IssueCheckoutPrep(props: { issueId: string; digest: RunDigest | null }) {
  const app = useApp();
  const latest = createMemo(() =>
    app.fleet
      .tasks()
      .filter((t) => t.issue_id === props.issueId)
      .sort((a, b) => compareTimes(b.created_at, a.created_at))[0],
  );
  const prepared = createMemo(() => (latest()?.worktrees ?? []).filter((w) => w.prep));
  return (
    <>
      <Show when={isPrepareFailure(props.digest)}>
        <div class="mt-1.5">
          <PrepareFailureNote lines={props.digest?.failure?.tail ?? []} machine={props.digest?.machine} />
        </div>
      </Show>
      <Show when={prepared().length > 0}>
        <details class="mt-1.5 fs-12">
          <summary class="cursor-pointer text-[var(--sy-text-secondary)]">Checkout prep</summary>
          <div class="mt-1">
            <CheckoutPrepSection worktrees={prepared()} />
          </div>
        </details>
      </Show>
    </>
  );
}
