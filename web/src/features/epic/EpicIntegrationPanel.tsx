import { useInRouter, useNavigate } from '@solidjs/router';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { ApiError } from '../../core/services/api-client.service';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { safeHttpUrl } from '../../shared/safe-url';
import { resolutionRef, shownSyncs, syncLabel, syncTitle } from './epic-logic';
import type { EpicFinal, EpicIntegration, EpicMerge, EpicMergeState, EpicSync, EpicSyncState } from './epic.models';
import { errorText } from '../../shared/error-text';
import { shortSha } from '../../shared/digest';

const MERGE_LABEL: Record<EpicMergeState, string> = {
  pending: 'waiting',
  merged: 'merged',
  conflict: 'conflict',
  resolved: 'resolved',
  failed: 'failed',
};

function chipClass(state: EpicMergeState | EpicSyncState): string {
  switch (state) {
    case 'merged':
    case 'resolved':
      return 'bg-[var(--sy-green-soft)] text-[var(--sy-green)]';
    case 'conflict':
      return 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber-fg)]';
    case 'failed':
      return 'bg-[var(--sy-red-soft)] text-[var(--sy-red)]';
    case 'pending':
      return 'bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]';
    case 'superseded':
      return 'bg-[var(--sy-raised)] text-[var(--sy-text-muted)]';
  }
}

type Load = { state: 'loading' } | { state: 'none' } | { state: 'ok'; value: EpicIntegration } | { state: 'error'; message: string };

/**
 * An epic's integration (D4): its branch and each repo's tip, every child's fan-in into
 * it (merged, a conflict and the issue resolving it, failed), the default branch's new
 * heads merged in while the epic is open, and the final gate (gating, failed with its
 * step's output and Retry, or in review with a link to the review).
 */
export function EpicIntegrationPanel(props: { epic: string }) {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;
  const [load, setLoad] = createSignal<Load>({ state: 'loading' });
  const [tick, setTick] = createSignal(0);
  const [retrying, setRetrying] = createSignal(false);
  const [error, setError] = createSignal('');

  // The epic through a memo, so a rebuilt epic row does not read the integration again.
  const epicId = createMemo(() => props.epic);
  createEffect(
    () => ({ epic: epicId(), n: tick() }),
    ({ epic }) => {
      let live = true;
      app.epicApi
        .integration(epic)
        .then((v) => live && setLoad({ state: 'ok', value: v }))
        .catch((e: unknown) => {
          if (!live) return;
          if (e instanceof ApiError && e.status === 404) setLoad({ state: 'none' });
          else setLoad({ state: 'error', message: errorText(e, 'The integration could not be read') });
        });
      return () => {
        live = false;
      };
    },
  );

  // Live: a child's fan-in, a default branch head's merge or the final gate moved.
  createEffect(
    () => {
      const l = load();
      return l.state === 'ok' ? l.value.epic_id : props.epic;
    },
    (epicId) => {
      const off = app.socket.onFleetUpdate((p) => {
        const kind = p.kind;
        const rec = (kind === 'epic_merge' || kind === 'epic_sync' || kind === 'epic_final' ? p[kind] : null) as EpicMerge | EpicSync | EpicFinal | null;
        if (rec?.epic_id === epicId) setTick((n) => n + 1);
      });
      return off;
    },
  );

  const view = createMemo(() => {
    const l = load();
    return l.state === 'ok' ? l.value : null;
  });
  const mergesOf = (issueId: string) => view()?.merges.filter((m) => m.issue_id === issueId) ?? [];

  const open = (href: string) => {
    if (navigate) navigate(href);
    else app.ui.openInWork(href.replace(/^\//, ''));
  };

  const retry = async () => {
    setRetrying(true);
    setError('');
    try {
      await app.epicApi.retryGate(props.epic);
      setTick((n) => n + 1);
    } catch (e) {
      setError(errorText(e, 'The gate could not be run again'));
    } finally {
      setRetrying(false);
    }
  };

  return (
    <section data-testid="epic-integration" aria-label="Epic integration">
      <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Integration</h3>
      <Switch>
        <Match when={load().state === 'loading'}>
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]" role="status">
            Loading…
          </p>
        </Match>
        <Match when={load().state === 'none'}>
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]" data-testid="epic-integration-none">
            No integration branch yet: it starts when the first child is approved.
          </p>
        </Match>
        <Match when={(() => { const l = load(); return l.state === 'error' ? l.message : undefined; })()}>
          {(m) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
              {m()}
            </p>
          )}
        </Match>
        <Match when={view()}>
          {(v) => (
            <div class="flex flex-col gap-2 fs-12.5">
              <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
                <Icon name="git-branch" size={12} class="text-[var(--sy-text-secondary)]" />
                <span class="font-mono-ide" data-testid="epic-branch">
                  {v().branch}
                </span>
                <For each={v().repos} keyed={(r) => r.repo_id}>
                  {(r) => (
                    <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]" title={`${r().repo} at ${r().tip}`}>
                      {r().repo}@{shortSha(r().tip)}
                    </span>
                  )}
                </For>
              </div>
              <ul class="m-0 flex list-none flex-col gap-1 p-0" data-testid="epic-children">
                <For each={v().children} keyed={(c) => c.issue_id}>
                  {(c) => (
                    <li class="flex flex-wrap items-center gap-1.5" data-testid="epic-child" data-issue={c().sid}>
                      <a
                        class="font-mono-ide fs-11 text-[var(--sy-text-muted)] hover:underline"
                        href={safeHttpUrl(`/plan/${c().sid}`)}
                        onClick={(e) => {
                          e.preventDefault();
                          open(`/plan/${c().sid}`);
                        }}
                      >
                        {displayId(c().sid)}
                      </a>
                      <span class="min-w-0 flex-1 truncate">{c().title}</span>
                      <span class="fs-11 text-[var(--sy-text-muted)]">{c().status.replace(/_/g, ' ')}</span>
                      <For each={mergesOf(c().issue_id)} keyed={(m) => m.id}>
                        {(m) => (
                          <span class="inline-flex items-center gap-1">
                            <span
                              class={['rounded-full px-1.5 fs-10.5', chipClass(m().state)]}
                              data-testid="epic-merge"
                              data-state={m().state}
                              title={m().error || (m().files?.length ? `Conflicts in ${m().files!.join(', ')}` : '')}
                            >
                              {v().repos.length > 1 ? `${m().repo}: ` : ''}
                              {MERGE_LABEL[m().state]}
                            </span>
                            <Show when={m().state === 'conflict' && m().resolution ? resolutionRef(v().children, m().resolution!) : undefined}>
                              {(res) => (
                                <a
                                  class="fs-11 text-[var(--sy-blue)] hover:underline"
                                  href={safeHttpUrl(`/${res().toLowerCase()}`)}
                                  data-testid="epic-resolution"
                                  onClick={(e) => {
                                    e.preventDefault();
                                    open(`/plan/${res().toLowerCase()}`);
                                  }}
                                >
                                  resolving in {displayId(res())}
                                </a>
                              )}
                            </Show>
                          </span>
                        )}
                      </For>
                    </li>
                  )}
                </For>
              </ul>
              <Show when={v().syncs.length > 0}>
                <ul class="m-0 flex list-none flex-col gap-1 p-0" data-testid="epic-syncs" aria-label="The default branch merged in">
                  <For each={shownSyncs(v().syncs)} keyed={(s) => s.id}>
                    {(s) => (
                      <li class="flex flex-wrap items-center gap-1.5" data-testid="epic-sync" data-head={s().head} data-state={s().state}>
                        <Icon name="git-branch" size={11} class="text-[var(--sy-text-muted)]" />
                        <span class="min-w-0 truncate">
                          {s().branch} moved to <span class="font-mono-ide fs-11">{shortSha(s().head)}</span>
                          {v().repos.length > 1 ? ` in ${s().repo}` : ''}
                        </span>
                        <span class={['rounded-full px-1.5 fs-10.5', chipClass(s().state)]} data-testid="epic-sync-state" title={syncTitle(s())}>
                          {syncLabel(s().state)}
                        </span>
                        <Show when={s().state === 'conflict' && s().resolution ? resolutionRef(v().children, s().resolution!) : undefined}>
                          {(res) => (
                            <a
                              class="fs-11 text-[var(--sy-blue)] hover:underline"
                              href={safeHttpUrl(`/${res().toLowerCase()}`)}
                              data-testid="epic-sync-resolution"
                              onClick={(e) => {
                                e.preventDefault();
                                open(`/plan/${res().toLowerCase()}`);
                              }}
                            >
                              resolving in {displayId(res())}
                            </a>
                          )}
                        </Show>
                      </li>
                    )}
                  </For>
                </ul>
              </Show>
              <Show when={v().final}>
                {(f) => (
                  <div class="flex flex-col gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2" data-testid="epic-final" data-state={f().state}>
                    <Switch>
                      <Match when={f().state === 'gating'}>
                        <span class="flex items-center gap-2" role="status">
                          <span class="sy-spinner" style={{ width: '10px', height: '10px' }} /> The final gate runs on the integration branch…
                        </span>
                      </Match>
                      <Match when={f().state === 'gate_failed'}>
                        <span class="text-[var(--sy-red)]">
                          The final gate failed{f().failed_step ? ` at ${f().failed_step}` : ''}
                          {f().error ? `: ${f().error}` : '.'}
                        </span>
                        <Show when={f().output}>
                          <details>
                            <summary class="fs-11.5 text-[var(--sy-text-secondary)]">Output</summary>
                            <pre class="m-0 mt-1 max-h-48 overflow-auto rounded bg-[var(--sy-surface-well)] p-2 font-mono-ide fs-11 whitespace-pre-wrap">{f().output}</pre>
                          </details>
                        </Show>
                        <div>
                          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" disabled={retrying()} data-testid="epic-retry-gate" onClick={() => void retry()}>
                            <Icon name="refresh" size={11} /> Retry gate
                          </button>
                        </div>
                      </Match>
                      <Match when={f().state === 'review'}>
                        <span class="text-[var(--sy-green)]">The final gate passed: the epic is in review.</span>
                        <Show when={f().task_id}>
                          {(tid) => (
                            <div>
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm sy-btn-primary"
                                data-testid="epic-open-review"
                                onClick={() => app.changes.open({ kind: 'review', taskId: tid() })}
                              >
                                <Icon name="file-edit" size={11} /> Review the epic
                              </button>
                            </div>
                          )}
                        </Show>
                      </Match>
                    </Switch>
                  </div>
                )}
              </Show>
              <Show when={error()}>
                {(e) => (
                  <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
                    {e()}
                  </p>
                )}
              </Show>
            </div>
          )}
        </Match>
      </Switch>
    </section>
  );
}
