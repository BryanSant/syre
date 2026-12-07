import { For, Show } from 'solid-js';
import type { TaskWorktree } from '../../core/models/syre.models';
import { ToneChip } from '../../shared/ToneChip';
import { shortSha } from '../deploy/deploy.models';
import { prepareRunText } from './checkout-prep';

/** The redacted output a failed checkout prep left, as it printed it. */
export function PrepareOutput(props: { lines: readonly string[]; label?: string }) {
  return (
    <pre
      class="m-0 max-h-64 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2 font-mono-ide fs-11 whitespace-pre-wrap break-words text-[var(--sy-text)]"
      aria-label={props.label ?? 'Prepare output (redacted)'}
      data-testid="prepare-output"
    >
      {props.lines.length ? props.lines.join('\n') : '(no output)'}
    </pre>
  );
}

/** A failed checkout prep: what it means and what to fix, with its output. */
export function PrepareFailureNote(props: { lines: readonly string[]; machine?: string }) {
  return (
    <div class="flex flex-col gap-1.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] p-3 fs-12" role="note" data-testid="prepare-failure">
      <div class="flex flex-wrap items-center gap-2">
        <ToneChip tone="bad">checkout prep failed</ToneChip>
        <Show when={props.machine}>{(m) => <span class="text-[var(--sy-text-secondary)]">on {m()}</span>}</Show>
      </div>
      <p class="m-0 text-[var(--sy-text)]">
        The repo&apos;s <span class="font-mono-ide">.syre/checkout.toml</span> failed (its prepare script or a linked file)
        before the agent started. A retry fails the same way until the repo or the machine is fixed.
      </p>
      <PrepareOutput lines={props.lines} />
    </div>
  );
}

/** How each checkout of a run was prepared: base, linked files, and the prepare script's run. */
export function CheckoutPrepSection(props: { worktrees: readonly TaskWorktree[] }) {
  return (
    <section class="flex flex-col gap-2 fs-12" aria-label="Checkout prep" data-testid="checkout-prep">
      <For each={props.worktrees.filter((w) => w.prep)} keyed={(w) => w.worktree_path}>
        {(w) => (
          <div class="flex flex-col gap-1 min-w-0" data-repo={w().repo_name}>
            <div class="flex flex-wrap items-center gap-2">
              <span class="font-semibold text-[var(--sy-text)]">{w().repo_name}</span>
              <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]" title={w().prep?.base}>
                prepared at {shortSha(w().prep?.base)}
              </span>
            </div>
            <Show when={w().prep?.linked?.length}>
              <ul class="m-0 p-0 list-none flex flex-col gap-0.5" aria-label="Linked files">
                <For each={w().prep?.linked ?? []} keyed={(l) => l.path}>
                  {(l) => (
                    <li class="flex flex-wrap items-center gap-1.5 fs-11.5 min-w-0">
                      <span class="font-mono-ide text-[var(--sy-text)] break-all">{l().path}</span>
                      <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                        →
                      </span>
                      <span class="sr-only">links to</span>
                      <span class="font-mono-ide text-[var(--sy-text-muted)] break-all">{l().source}</span>
                      <ToneChip tone="muted">{l().kind}</ToneChip>
                    </li>
                  )}
                </For>
              </ul>
            </Show>
            <Show when={w().prep?.prepare}>
              {(p) => (
                <details class="fs-11.5" open={p().exit !== 0 || !!p().timed_out}>
                  <summary class="cursor-pointer flex flex-wrap items-center gap-2">
                    <span class="font-mono-ide text-[var(--sy-text)]">{p().script}</span>
                    <ToneChip tone={p().exit === 0 && !p().timed_out ? 'ok' : 'bad'}>{prepareRunText(p())}</ToneChip>
                    <Show when={p().timed_out}>
                      <ToneChip tone="bad">timed out</ToneChip>
                    </Show>
                  </summary>
                  <div class="mt-1">
                    <PrepareOutput lines={(p().output ?? '').split('\n')} label={`Output of ${p().script} (redacted)`} />
                  </div>
                </details>
              )}
            </Show>
          </div>
        )}
      </For>
    </section>
  );
}
