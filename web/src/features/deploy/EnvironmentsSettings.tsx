import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Worker } from '../../core/models/syre.models';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { allowedWork } from '../policy/machine-policy';
import {
  type Deployer,
  type Environment,
  type EnvironmentKind,
  type GitOps,
  SECRET_KEY_RE,
  deployStateLabel,
  gitopsSummary,
  productionTargetRefusal,
} from './deploy.models';
import { GitOpsEditor } from './GitOpsEditor';

/** A machine as a target picker offers it: whether it may be a target here, and why not. */
export interface TargetOption {
  id: string;
  name: string;
  role: string;
  /** Why it cannot be a target of this environment ('' when it can). */
  refusal: string;
}

/** The machines that may be targets of `env` (those already targets are left out). */
export function targetOptions(
  env: Pick<Environment, 'kind' | 'targets'>,
  workers: readonly Worker[],
): TargetOption[] {
  const taken = new Set(env.targets.map((t) => t.id));
  return workers
    .filter((w) => !taken.has(w.id))
    .map((w) => {
      const role = w.policy?.role || 'dedicated';
      let refusal = '';
      if (env.kind === 'production') refusal = productionTargetRefusal(role);
      if (!refusal && !allowedWork(w.policy).includes('deploy')) {
        refusal = 'Its policy does not allow deploy work.';
      }
      return { id: w.id, name: w.name, role, refusal };
    })
    .sort((a, b) => Number(!!a.refusal) - Number(!!b.refusal) || a.name.localeCompare(b.name));
}

/**
 * Settings → Environments (docs/design/factory.md, "Deploys"): a project's environments in
 * promotion order, each with its kind, whether a deploy there waits for approval, its
 * target machines and its secret sets. Machines, environments and approval live here, never
 * in a repo's deploy file. A production environment takes only serving machines (the hub
 * refuses any other and says why). Secret values are write-only: once saved, only their
 * keys show.
 */
export function EnvironmentsSettings() {
  const app = useApp();

  const [picked, setPicked] = createSignal('');
  const [newName, setNewName] = createSignal('');
  const [newKind, setNewKind] = createSignal<EnvironmentKind>('staging');
  const [newDeployer, setNewDeployer] = createSignal<Deployer>('syred');
  /** The environment whose gitops settings are open ('new': the create form's). */
  const [gitopsOpen, setGitopsOpen] = createSignal<string | null>(null);
  /** The gitops settings the open editor started from (a snapshot: live updates do not reset it). */
  const [gitopsInit, setGitopsInit] = createSignal<GitOps | undefined>(undefined);
  const [saving, setSaving] = createSignal(false);

  function toggleGitOps(env: Environment): void {
    if (gitopsOpen() === env.id) {
      setGitopsOpen(null);
      return;
    }
    setGitopsInit(env.gitops ? structuredClone(env.gitops) : undefined);
    setGitopsOpen(env.id);
  }
  const [drafts, setDrafts] = createSignal<
    Record<string, { set: string; key: string; value: string }>
  >({});

  /** The project shown: the one picked, else the first non-default one, else the first. */
  const projectId = createMemo(() => {
    const projects = app.fleet.projects();
    if (projects.some((p) => p.id === picked())) return picked();
    return (projects.find((p) => !p.is_default) ?? projects[0])?.id ?? '';
  });

  const environments = createMemo(() => app.deploys.environmentsFor(projectId()));

  createEffect(
    () => projectId(),
    (id) => {
      if (id) void app.deploys.loadEnvironments(id);
    },
  );

  function options(env: Environment): TargetOption[] {
    return targetOptions(env, app.fleet.workers());
  }

  async function create(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    const pid = projectId();
    if (!pid || !newName().trim()) return;
    if (newDeployer() === 'gitops') {
      setGitopsInit(undefined);
      setGitopsOpen('new');
      return;
    }
    if (
      await app.deploys.createEnvironment(pid, {
        name: newName().trim(),
        kind: newKind(),
      })
    ) {
      setNewName('');
    }
  }

  async function createGitOps(gitops: GitOps): Promise<void> {
    const pid = projectId();
    if (!pid || !newName().trim()) return;
    setSaving(true);
    const ok = await app.deploys.createEnvironment(pid, {
      name: newName().trim(),
      kind: newKind(),
      deployer: 'gitops',
      gitops,
    });
    setSaving(false);
    if (ok) {
      setNewName('');
      setNewDeployer('syred');
      setGitopsOpen(null);
    }
  }

  async function saveGitOps(env: Environment, gitops: GitOps): Promise<void> {
    setSaving(true);
    const ok = await app.deploys.updateEnvironment(env.id, { deployer: 'gitops', gitops });
    setSaving(false);
    if (ok) setGitopsOpen(null);
  }

  function useMachines(env: Environment): void {
    void app.deploys.updateEnvironment(env.id, { deployer: 'syred' });
  }

  function setApproval(env: Environment, on: boolean): void {
    void app.deploys.updateEnvironment(env.id, { requires_approval: on });
  }

  /** Swaps `env` with its neighbour in promotion order. */
  async function move(env: Environment, delta: number): Promise<void> {
    const list = environments();
    const i = list.findIndex((e) => e.id === env.id);
    const other = list[i + delta];
    if (!other) return;
    const a = env.position === other.position ? i : env.position;
    const b = env.position === other.position ? i + delta : other.position;
    if (await app.deploys.updateEnvironment(env.id, { position: b })) {
      await app.deploys.updateEnvironment(other.id, { position: a });
    }
  }

  function remove(env: Environment): void {
    if (
      typeof confirm === 'function' &&
      !confirm(`Delete ${env.name}, its secret sets and its deploys?`)
    ) {
      return;
    }
    void app.deploys.deleteEnvironment(env);
  }

  function addTarget(env: Environment, select: HTMLSelectElement): void {
    const id = select.value;
    select.value = '';
    if (id) void app.deploys.addTarget(env.id, id);
  }

  function removeTarget(env: Environment, machine: string): void {
    void app.deploys.removeTarget(env.id, machine);
  }

  function draft(env: Environment): { set: string; key: string; value: string } {
    return drafts()[env.id] ?? { set: env.secret_sets[0]?.name ?? '', key: '', value: '' };
  }

  function setDraft(env: Environment, field: 'set' | 'key' | 'value', v: string): void {
    setDrafts((d) => ({ ...d, [env.id]: { ...draft(env), [field]: v } }));
  }

  function canSave(env: Environment): boolean {
    const d = draft(env);
    return !!d.set.trim() && SECRET_KEY_RE.test(d.key.trim()) && d.value !== '';
  }

  /** Saves one value; the form forgets it at once (it is never shown again). */
  async function saveSecret(event: SubmitEvent, env: Environment): Promise<void> {
    event.preventDefault();
    const d = draft(env);
    if (!canSave(env)) return;
    if (await app.deploys.putSecretSet(env, d.set.trim(), { [d.key.trim()]: d.value })) {
      setDrafts((m) => ({ ...m, [env.id]: { set: d.set.trim(), key: '', value: '' } }));
    }
  }

  function removeKey(env: Environment, setName: string, key: string): void {
    void app.deploys.putSecretSet(env, setName, {}, [key]);
  }

  function deleteSet(env: Environment, setName: string): void {
    void app.deploys.deleteSecretSet(env, setName);
  }

  return (
    <section
      id="settings-environments"
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-environments"
      aria-labelledby="sy-env-title"
    >
      <div
        id="sy-env-title"
        class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
      >
        Environments
      </div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        Where a project&apos;s releases run. A new release goes to the first environment by itself,
        then on to the next once it succeeds. Production waits for your approval in Decisions unless
        you turn that off, and takes only machines with the serving role. A gitops environment has no
        machines: the hub commits each release&apos;s image digests to its manifests repo, and Argo CD or
        Flux applies them.
      </p>

      <div class="flex items-center gap-2">
        <label for="sy-env-project" class="text-[var(--sy-text)]">
          Project
        </label>
        <select
          id="sy-env-project"
          class="sy-field sy-field-sm w-64"
          data-testid="env-project"
          value={projectId()}
          onChange={(e) => setPicked(e.currentTarget.value)}
        >
          <For each={app.fleet.projects()} keyed={(p) => p.id}>
            {(p) => (
              <option value={p().id} selected={p().id === projectId()}>
                {p().name}
              </option>
            )}
          </For>
        </select>
      </div>

      <For
        each={environments()}
        keyed={(e) => e.id}
        fallback={
          <p class="m-0 text-[var(--sy-text-muted)]" data-testid="env-none">
            This project has no environments yet.
          </p>
        }
      >
        {(env, idx) => (
          <div
            class="rounded-[var(--sy-radius)] bg-[var(--sy-surface-2)] p-3 space-y-2"
            data-testid="env"
            data-env={env().name}
          >
            <div class="flex flex-wrap items-center gap-2">
              <span class="fs-13 font-semibold text-[var(--sy-text)]">{env().name}</span>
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
              </span>
              <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">
                {displayId(env().sid)}
              </span>
              <span class="flex-1" />
              <button
                type="button"
                class="sy-icon-btn sy-icon-btn-sm"
                disabled={idx() === 0}
                aria-label="Move earlier"
                onClick={() => void move(env(), -1)}
              >
                <Icon name="arrow-up" size={12} />
              </button>
              <button
                type="button"
                class="sy-icon-btn sy-icon-btn-sm"
                disabled={idx() === environments().length - 1}
                aria-label="Move later"
                onClick={() => void move(env(), 1)}
              >
                <Icon name="arrow-down" size={12} />
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm text-[var(--sy-red)]"
                data-testid="env-delete"
                onClick={() => remove(env())}
              >
                Delete
              </button>
            </div>

            <div class="fs-11.5 text-[var(--sy-text-secondary)]" data-testid="env-status">
              Runs {env().current_release_sid ? displayId(env().current_release_sid) : 'nothing yet'}
              <Show when={env().last_deploy}>
                {(d) => (
                  <>
                    {' '}
                    · last deploy {displayId(d().sid)}: {deployStateLabel(d().state)}
                  </>
                )}
              </Show>
            </div>

            <label class="flex items-center gap-2 text-[var(--sy-text)]">
              <input
                type="checkbox"
                data-testid="env-approval"
                checked={env().requires_approval}
                onChange={(e) => setApproval(env(), e.currentTarget.checked)}
              />
              A deploy here waits for a person&apos;s approval
            </label>

            <div class="flex flex-wrap items-center gap-2" data-testid="env-deployer" data-deployer={env().deployer}>
              <span class="fs-11 font-semibold text-[var(--sy-text-muted)]">Deploys by</span>
              <Show
                when={env().deployer === 'gitops'}
                fallback={<span class="text-[var(--sy-text)]">its machines&apos; syred</span>}
              >
                <span class="font-mono-ide text-[var(--sy-text)]" data-testid="env-gitops-summary">
                  {gitopsSummary(env().gitops)}
                </span>
                <Show when={env().gitops?.argocd}>
                  {(a) => <span class="text-[var(--sy-text-muted)]">· Argo CD {a().application}</span>}
                </Show>
              </Show>
              <span class="flex-1" />
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="env-gitops-edit"
                aria-expanded={gitopsOpen() === env().id ? 'true' : 'false'}
                onClick={() => toggleGitOps(env())}
              >
                {env().deployer === 'gitops' ? 'Edit gitops' : 'Deploy through gitops'}
              </button>
              <Show when={env().deployer === 'gitops'}>
                <button type="button" class="sy-btn sy-btn-sm" onClick={() => useMachines(env())}>
                  Deploy with machines
                </button>
              </Show>
            </div>
            <Show when={gitopsOpen() === env().id}>
              <Show when={env().deployer !== 'gitops' && env().targets.length > 0}>
                <p class="m-0 fs-11.5 text-[var(--sy-amber)]">
                  A gitops environment has no machines: remove {env().name}&apos;s first.
                </p>
              </Show>
              <GitOpsEditor
                projectId={projectId()}
                initial={gitopsInit()}
                secretSets={env().secret_sets}
                submitLabel="Save gitops"
                busy={saving()}
                onSave={(g) => void saveGitOps(env(), g)}
                onCancel={() => setGitopsOpen(null)}
              />
            </Show>

            <Show when={env().deployer !== 'gitops'}>
            <div class="space-y-1">
              <div class="fs-11 font-semibold text-[var(--sy-text-muted)]">Machines</div>
              <div class="flex flex-wrap gap-1.5" data-testid="env-targets">
                <For
                  each={env().targets}
                  keyed={(t) => t.id}
                  fallback={
                    <span class="text-[var(--sy-text-muted)]">
                      None yet: a deploy here fails until you add one.
                    </span>
                  }
                >
                  {(t) => (
                    <span
                      class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-raised)] h-6 pl-2.5 pr-0.5"
                      data-target={t().name}
                    >
                      {t().name}{' '}
                      <span class="text-[var(--sy-text-muted)]">{t().role || 'dedicated'}</span>
                      <button
                        type="button"
                        class="sy-icon-btn sy-icon-btn-sm"
                        aria-label={`Remove ${t().name}`}
                        onClick={() => removeTarget(env(), t().id)}
                      >
                        <Icon name="x" size={10} />
                      </button>
                    </span>
                  )}
                </For>
              </div>

              <select
                class="sy-field sy-field-sm w-64"
                data-testid="env-add-target"
                aria-label={`Add a machine to ${env().name}`}
                onChange={(e) => addTarget(env(), e.currentTarget)}
              >
                <option value="">Add a machine…</option>
                <For each={options(env())} keyed={(o) => o.id}>
                  {(o) => (
                    <option value={o().id} disabled={!!o().refusal} title={o().refusal}>
                      {o().name} ({o().role})
                      {o().refusal ? ` — ${o().refusal}` : ''}
                    </option>
                  )}
                </For>
              </select>
            </div>
            </Show>

            <div class="space-y-1">
              <div class="fs-11 font-semibold text-[var(--sy-text-muted)]">Secret sets</div>
              <For
                each={env().secret_sets}
                keyed={(s) => s.id}
                fallback={
                  <div class="text-[var(--sy-text-muted)]">
                    None. A service&apos;s deploy file names the set it reads (secrets = &quot;…&quot;).
                  </div>
                }
              >
                {(set) => (
                  <div
                    class="flex flex-wrap items-center gap-1.5"
                    data-testid="env-secret-set"
                    data-set={set().name}
                  >
                    <span class="font-semibold text-[var(--sy-text)]">{set().name}</span>
                    <For each={set().keys}>
                      {(k) => (
                        <span
                          class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-raised)] h-6 pl-2.5 pr-0.5 font-mono-ide"
                          data-key={k}
                        >
                          {k}
                          <button
                            type="button"
                            class="sy-icon-btn sy-icon-btn-sm"
                            aria-label={`Remove ${k}`}
                            onClick={() => removeKey(env(), set().name, k)}
                          >
                            <Icon name="x" size={10} />
                          </button>
                        </span>
                      )}
                    </For>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      onClick={() => deleteSet(env(), set().name)}
                    >
                      Delete set
                    </button>
                  </div>
                )}
              </For>

              <form
                class="flex flex-wrap items-center gap-1.5"
                data-testid="env-secret-form"
                onSubmit={(e) => void saveSecret(e, env())}
              >
                <input
                  class="sy-field sy-field-sm w-28"
                  placeholder="set"
                  aria-label="Secret set"
                  data-testid="secret-set"
                  value={draft(env()).set}
                  onInput={(e) => setDraft(env(), 'set', e.currentTarget.value)}
                />
                <input
                  class="sy-field sy-field-sm w-40 font-mono-ide"
                  placeholder="KEY"
                  aria-label="Key"
                  data-testid="secret-key"
                  value={draft(env()).key}
                  onInput={(e) => setDraft(env(), 'key', e.currentTarget.value)}
                />
                <input
                  class="sy-field sy-field-sm w-48"
                  type="password"
                  autocomplete="off"
                  placeholder="value"
                  aria-label="Value"
                  data-testid="secret-value"
                  value={draft(env()).value}
                  onInput={(e) => setDraft(env(), 'value', e.currentTarget.value)}
                />
                <button
                  type="submit"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="secret-save"
                  disabled={!canSave(env())}
                >
                  Save value
                </button>
              </form>

              <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                Values are sealed and never shown again; they reach only the target machines, when
                they apply a release.
              </p>
            </div>
          </div>
        )}
      </For>

      <form
        class="flex flex-wrap items-center gap-2"
        data-testid="env-create"
        onSubmit={(e) => void create(e)}
      >
        <input
          class="sy-field sy-field-sm w-40"
          placeholder="staging"
          aria-label="New environment name"
          data-testid="env-name"
          value={newName()}
          onInput={(e) => setNewName(e.currentTarget.value)}
        />
        <select
          class="sy-field sy-field-sm"
          aria-label="Kind"
          data-testid="env-kind"
          value={newKind()}
          onChange={(e) => setNewKind(e.currentTarget.value as EnvironmentKind)}
        >
          <option value="staging">Staging</option>
          <option value="production">Production</option>
        </select>
        <select
          class="sy-field sy-field-sm"
          aria-label="Deploys by"
          data-testid="env-deployer-new"
          value={newDeployer()}
          onChange={(e) => {
            setNewDeployer(e.currentTarget.value as Deployer);
            if (e.currentTarget.value !== 'gitops' && gitopsOpen() === 'new') setGitopsOpen(null);
          }}
        >
          <option value="syred">Deploys by its machines</option>
          <option value="gitops">Deploys through gitops</option>
        </select>
        <button
          type="submit"
          class="sy-btn sy-btn-sm sy-btn-soft"
          data-testid="env-add"
          disabled={!newName().trim() || !projectId()}
        >
          {newDeployer() === 'gitops' ? 'Next: manifests repo' : 'Add environment'}
        </button>
      </form>
      <Show when={gitopsOpen() === 'new' && newDeployer() === 'gitops'}>
        <GitOpsEditor
          projectId={projectId()}
          submitLabel={`Add ${newName().trim() || 'environment'}`}
          busy={saving()}
          onSave={(g) => void createGitOps(g)}
          onCancel={() => setGitopsOpen(null)}
        />
      </Show>

      <Show when={app.deploys.error()}>
        {(err) => (
          <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="env-error">
            {err()}
          </p>
        )}
      </Show>
    </section>
  );
}

export default EnvironmentsSettings;
