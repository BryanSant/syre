import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { ApiError } from '../../core/services/api-client.service';
import type { Repo } from '../../core/models/syre.models';
import { displayId } from '../../shared/DisplayId';
import { ToneChip } from '../../shared/ToneChip';
import { safeHttpUrl } from '../../shared/safe-url';
import { isHostedRepo } from '../githost/githost';
import {
  type CommitStatus,
  type Environment,
  type GitOpsApply,
  argoHealthTone,
  argoSyncTone,
  checksStateLabel,
  checksStateTone,
  commitUrl,
  externalStateLabel,
  externalStateTone,
  shortSha,
} from './deploy.models';

/**
 * Projects and repos → a repo's Release section: whether its releases also wait for its
 * external CI (GitHub Actions, GitLab CI, …), and its head's state there with the failed
 * job's digest and a link out.
 */
export function ReleaseGatePanel(props: { projectId: string; repo: Repo }) {
  const app = useApp();
  createEffect(
    () => props.projectId,
    (id) => {
      void app.releaseGates.load(id);
    },
  );
  const gate = createMemo(() => app.releaseGates.gate(props.projectId, props.repo.id));
  const head = createMemo(() => app.releaseGates.head(props.projectId, props.repo.id));
  /** What the person just set, shown until the hub answers (the switch never flips back meanwhile). */
  const [pending, setPending] = createSignal<boolean | null>(null);
  const on = createMemo(() => pending() ?? !!gate()?.external_checks);

  async function setGate(value: boolean): Promise<void> {
    setPending(value);
    await app.releaseGates.set(props.projectId, props.repo.id, value);
    setPending(null);
  }
  const busy = createMemo(() => !!app.releaseGates.busy()[props.repo.id]);
  const id = createMemo(() => `sy-gate-${props.repo.sid}`);
  return (
    <div class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)]" data-testid={`repo-release-${props.repo.sid}`}>
      <label class="inline-flex items-center gap-2 text-[var(--sy-text)]" for={id()}>
        <input
          id={id()}
          type="checkbox"
          role="switch"
          data-testid={`repo-release-gate-${props.repo.sid}`}
          checked={on()}
          aria-checked={on() ? 'true' : 'false'}
          disabled={busy() || !app.releaseGates.loaded(props.projectId)}
          onChange={(e) => void setGate(e.currentTarget.checked)}
        />
        Releases wait for its external CI too
      </label>
      <Show when={gate()?.updated_by}>
        {(by) => <span>Set by {by()}</span>}
      </Show>
      <Show when={head()}>
        {(h) => (
          <div class="flex flex-col gap-1" data-testid={`repo-head-${props.repo.sid}`}>
            <div class="flex flex-wrap items-center gap-2">
              <span>
                Head <span class="font-mono-ide">{shortSha(h().sha)}</span> · pipeline {displayId(h().run_sid)}{' '}
                {h().passed ? 'passed' : 'did not pass'}
              </span>
              <Show when={on() && h().external?.state}>
                <ToneChip tone={externalStateTone(h().external?.state)} testId="repo-head-external">
                  {externalStateLabel(h().external?.state)}
                </ToneChip>
              </Show>
              <Show when={safeHttpUrl(h().external?.url)}>
                {(url) => (
                  <a class="sy-focusable text-[var(--sy-blue)] hover:underline" href={url()} target="_blank" rel="noopener noreferrer">
                    Open in CI
                  </a>
                )}
              </Show>
            </div>
            <Show when={h().external?.summary}>{(s) => <span>{s()}</span>}</Show>
            <Show when={h().problem}>
              {(p) => (
                <span class="text-[var(--sy-red)] break-words" data-testid="repo-head-problem">
                  {p()}
                </span>
              )}
            </Show>
            <Show when={h().external?.digest}>
              {(d) => (
                <details>
                  <summary class="cursor-pointer">The failed job&apos;s log digest</summary>
                  <pre class="m-0 mt-1 max-h-48 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2 font-mono-ide fs-10.5 whitespace-pre-wrap break-words">
                    {d()}
                  </pre>
                </details>
              )}
            </Show>
          </div>
        )}
      </Show>
    </div>
  );
}

/**
 * A commit's external CI as its forge reports it (a pipeline run's commit, a release's): the
 * combined state, each check with a link, the failed job's digest; the forge's refusal (502)
 * says why it could not be asked. Read when it is shown.
 */
export function CommitChecks(props: { projectId: string; repo: string; sha: string }) {
  const app = useApp();
  const [status, setStatus] = createSignal<CommitStatus | null>(null);
  const [error, setError] = createSignal('');
  const [loading, setLoading] = createSignal(false);

  async function load(projectId: string, repo: string, sha: string): Promise<void> {
    setLoading(true);
    setError('');
    try {
      setStatus(await app.deployApi.commitChecks(projectId, repo, sha));
    } catch (err) {
      setStatus(null);
      setError(err instanceof ApiError || err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }

  // Held still while the row around it is replaced: an effect reruns its apply with its
  // compute, equal value or not, which would read the checks again and flash their loading.
  const commit = createMemo(
    () => ({ p: props.projectId, r: props.repo, s: props.sha }),
    { equals: (a, b) => a.p === b.p && a.r === b.r && a.s === b.s },
  );
  createEffect(
    commit,
    ({ p, r, s }) => {
      if (p && r && s) void load(p, r, s);
    },
  );

  return (
    <div class="flex flex-col gap-1 fs-11.5 min-w-0" data-testid="commit-checks">
      <div class="flex flex-wrap items-center gap-2">
        <span class="text-[var(--sy-text-muted)]">External CI</span>
        <Show when={status()}>
          {(st) => (
            <ToneChip tone={checksStateTone(st().state)} testId="commit-checks-state">
              {checksStateLabel(st().state)}
            </ToneChip>
          )}
        </Show>
        <Show when={loading()}>
          <span class="text-[var(--sy-text-muted)]" role="status">
            asking the forge…
          </span>
        </Show>
        <button
          type="button"
          class="sy-btn sy-btn-sm"
          disabled={loading()}
          aria-label="Ask the forge again"
          onClick={() => void load(props.projectId, props.repo, props.sha)}
        >
          Refresh
        </button>
      </div>
      <Show when={error()}>
        {(err) => (
          <span class="text-[var(--sy-text-secondary)] break-words" data-testid="commit-checks-error">
            {err()}
          </span>
        )}
      </Show>
      <Show when={status()?.checks?.length}>
        <ul class="m-0 p-0 list-none flex flex-col gap-0.5" aria-label="Checks">
          <For each={status()?.checks ?? []} keyed={(c) => c.name}>
            {(c) => (
              <li class="flex flex-wrap items-center gap-2 min-w-0" data-check={c().name}>
                <ToneChip tone={checksStateTone(c().state)}>{checksStateLabel(c().state)}</ToneChip>
                <Show
                  when={safeHttpUrl(c().url)}
                  fallback={<span class="text-[var(--sy-text)] truncate">{c().name}</span>}
                >
                  {(url) => (
                    <a class="text-[var(--sy-blue)] hover:underline truncate" href={url()} target="_blank" rel="noopener noreferrer">
                      {c().name}
                    </a>
                  )}
                </Show>
              </li>
            )}
          </For>
        </ul>
      </Show>
      <Show when={status()?.digest_text}>
        {(d) => (
          <details open>
            <summary class="cursor-pointer text-[var(--sy-text-secondary)]">
              Failed job {status()?.failure?.job ?? ''}
            </summary>
            <pre
              class="m-0 mt-1 max-h-48 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2 font-mono-ide fs-10.5 whitespace-pre-wrap break-words"
              data-testid="commit-checks-digest"
            >
              {d()}
            </pre>
          </details>
        )}
      </Show>
    </div>
  );
}

/** The web page of a gitops environment's manifests commit, when its repo has one. */
export function manifestsCommitUrl(env: Environment | undefined, repos: readonly Repo[], sha: string | undefined): string | undefined {
  const g = env?.gitops;
  if (!g || !sha) return undefined;
  const repo = g.repo_id ? repos.find((r) => r.id === g.repo_id) : undefined;
  const remote = repo ? (isHostedRepo(repo) ? '' : repo.remote_url) : g.url;
  return safeHttpUrl(commitUrl(remote, sha));
}

/**
 * What a gitops deploy did in its manifests repo: the commit (a link when the repo has a web
 * page), the files it changed or that nothing changed, its failed attempts, Argo CD's sync
 * and health, and the commit that rolled it back.
 */
export function GitOpsDeployInfo(props: { gitops: GitOpsApply; env?: Environment }) {
  const app = useApp();
  const link = (sha: string | undefined) => manifestsCommitUrl(props.env, app.fleet.repos(), sha);
  const commitLine = (label: string, sha: string | undefined, testId: string) => (
    <Show when={sha}>
      {(s) => (
        <span data-testid={testId}>
          {label}{' '}
          <Show when={link(s())} fallback={<span class="font-mono-ide" title={s()}>{shortSha(s())}</span>}>
            {(url) => (
              <a class="font-mono-ide text-[var(--sy-blue)] hover:underline" href={url()} target="_blank" rel="noopener noreferrer" title={s()}>
                {shortSha(s())}
              </a>
            )}
          </Show>
        </span>
      )}
    </Show>
  );
  return (
    <div class="flex flex-col gap-0.5 fs-11.5 text-[var(--sy-text-secondary)] min-w-0" data-testid="gitops-deploy">
      <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
        {commitLine('Commit', props.gitops.commit, 'gitops-commit')}
        <Show when={props.gitops.unchanged}>
          <ToneChip tone="muted" testId="gitops-unchanged">
            unchanged: the manifests pinned it already
          </ToneChip>
        </Show>
        <Show when={props.gitops.argo}>
          {(a) => (
            <>
              <ToneChip tone={argoSyncTone(a().sync)} testId="gitops-argo-sync" title={a().revision ? `At ${a().revision}` : undefined}>
                {`Argo ${a().sync}`}
              </ToneChip>
              <ToneChip tone={argoHealthTone(a().health)} testId="gitops-argo-health">
                {a().health}
              </ToneChip>
            </>
          )}
        </Show>
        {commitLine('Rolled back by', props.gitops.rollback_commit, 'gitops-rollback')}
      </div>
      <Show when={props.gitops.argo?.message}>{(m) => <span class="break-words">{m()}</span>}</Show>
      <Show when={props.gitops.files?.length}>
        <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] break-all">{(props.gitops.files ?? []).join(', ')}</span>
      </Show>
      <Show when={(props.gitops.attempts ?? 0) > 0 || props.gitops.error}>
        <span class="text-[var(--sy-red)] break-words" data-testid="gitops-error">
          {props.gitops.attempts ? `${props.gitops.attempts} failed ${props.gitops.attempts === 1 ? 'try' : 'tries'}` : ''}
          {props.gitops.error ? `: ${props.gitops.error}` : ''}
        </span>
      </Show>
    </div>
  );
}
