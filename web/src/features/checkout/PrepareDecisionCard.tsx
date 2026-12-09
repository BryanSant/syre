import { Show, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { safeHttpUrl } from '../../shared/safe-url';
import { PrepareFailureNote } from './CheckoutPrep';
import type { PrepareFailure } from './checkout-prep';
import { errorText } from '../../shared/error-text';

/**
 * Decisions → an issue whose run failed in checkout prep (desktop dialog and phone sheet):
 * what failed with the redacted prepare output, and what a person does about it: fix the repo
 * or the machine, then retry the issue; or open it in Plan.
 */
export function PrepareDecisionCard(props: { failure: PrepareFailure; pending: boolean; onDone: () => void }) {
  const app = useApp();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [retried, setRetried] = createSignal(false);

  async function retry(): Promise<void> {
    setBusy(true);
    setError('');
    try {
      await app.issues.requeue(props.failure.issue.id);
      setRetried(true);
      props.onDone();
    } catch (err) {
      setError(errorText(err, String(err)));
    } finally {
      setBusy(false);
    }
  }

  return (
    <article
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-3 sm:p-4 space-y-3 min-w-0"
      data-testid="decision-prepare"
      data-issue={props.failure.issue.sid}
    >
      <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-red)]">
        Checkout prep · {displayId(props.failure.issue.sid)}
      </div>
      <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)] break-words">{props.failure.issue.title}</h3>
      <PrepareFailureNote lines={props.failure.tail} machine={props.failure.machine} />
      <Show
        when={props.pending && !retried()}
        fallback={
          <p class="m-0 fs-12.5 text-[var(--sy-green)]" role="status">
            Queued again.
          </p>
        }
      >
        <div class="flex flex-wrap gap-2">
          <button type="button" class="sy-btn sy-btn-primary h-10" data-testid="prepare-retry" disabled={busy()} onClick={() => void retry()}>
            Fixed: retry the issue
          </button>
          <a
            class="sy-btn sy-btn-soft h-10"
            href={safeHttpUrl(`/plan/${props.failure.issue.sid}`)}
            onClick={() => app.decisions.close()}
            data-testid="prepare-open"
          >
            Open in Plan
          </a>
        </div>
        <Show when={error()}>
          {(e) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
              {e()}
            </p>
          )}
        </Show>
      </Show>
    </article>
  );
}
