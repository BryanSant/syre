import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { DiscoveredRepoProposal } from '../../core/models/discovery.models';
import {
  QUESTION_AUTONOMY_OPTIONS,
  type QuestionAutonomyLevel,
} from '../../core/models/question.models';
import { DELIVERY_MODE_OPTIONS, MERGE_STYLE_OPTIONS } from '../../core/models/review.models';
import {
  type Project,
  type Repo,
  isSharedRepo,
  repoBelongsToProject,
} from '../../core/models/syre.models';
import { ApiError } from '../../core/services/api-client.service';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { Tooltip } from '../../shared/Tooltip';
import {
  BRANCH_VARS,
  branchTemplateError,
  renderBranch,
} from '../../shared/work-context/branch-template';
import { PipelineRunsDialog } from '../pipeline/PipelineRunsDialog';
import { credentialHelperCommand, deliveryChoicesFor, isHostedRepo, repoLocation } from '../githost/githost';
import { RepoGit } from '../githost/RepoGit';
import { RegistryDialog } from '../registry/RegistryDialog';
import { TrackersDialog } from '../tracker/TrackersDialog';
import { AlertSourcesDialog } from '../alert/AlertSourcesDialog';
import { ReleaseGatePanel } from '../deploy/DeployOpsParts';

/** An example hub-stored pipeline (the .syre/pipeline.toml format). */
export const PIPELINE_PLACEHOLDER = '[[step]]\nname = "test"\nrun = "go test ./..."';

const DELIVERY_MODE_CHOICES = DELIVERY_MODE_OPTIONS.filter((o) => o.value !== '');
const VARS_HINT = BRANCH_VARS.map((v) => `{${v}}`).join(' ');

/** Formats project/repo API errors, turning 409 duplicate-name conflicts into clear messages. */
export function formatProjectError(err: unknown, fallback: string, conflictName?: string): string {
  if (err instanceof ApiError && err.status === 409) {
    const cleaned = err.message.replace(/^duplicate(?:\s+record)?:\s*/i, '').trim();
    if (cleaned && !/^HTTP\s+409$/i.test(cleaned)) {
      return cleaned.charAt(0).toUpperCase() + cleaned.slice(1);
    }
    return conflictName
      ? `A project named "${conflictName}" already exists.`
      : 'A project with that name already exists.';
  }
  return err instanceof Error && err.message ? err.message : fallback;
}

function slugifyProject(s: string): string {
  return s
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '');
}

interface BranchTemplateFieldProps {
  value?: string;
  placeholder?: string;
  label?: string;
  testId?: string;
  user?: string;
  projectName?: string;
  onValueChange: (value: string) => void;
}

function BranchTemplateField(props: BranchTemplateFieldProps) {
  const [draft, setDraft] = createSignal('');
  const placeholder = () => props.placeholder || '{type}/{ref}-{slug}';
  const testId = () => props.testId || 'branch-template';

  // Through a memo: the project is replaced on every fleet update, and an effect reruns its
  // apply with its compute, which would wipe a template the person is still typing.
  const value = createMemo(() => props.value ?? '');
  createEffect(
    value,
    (v) => {
      setDraft(v);
    },
  );

  const error = createMemo(() => branchTemplateError(draft().trim()));
  const preview = createMemo(() =>
    renderBranch(draft().trim() || placeholder(), {
      type: 'feat',
      ref: 'SYR-A1B23',
      sid: 'ia1b2c',
      slug: 'fix-login-redirect',
      user: props.user || '',
      project: props.projectName ? slugifyProject(props.projectName) : 'web',
      date: new Date().toISOString().slice(0, 10),
    }),
  );

  function commit(): void {
    const v = draft().trim();
    if (error() || v === (props.value ?? '')) return;
    props.onValueChange(v);
  }

  return (
    <div class="space-y-1">
      <input
        type="text"
        class="sy-field sy-field-sm font-mono-ide w-full"
        spellcheck="false"
        autocomplete="off"
        placeholder={placeholder()}
        aria-label={props.label || 'Branch name template'}
        aria-invalid={error() ? 'true' : undefined}
        data-testid={testId()}
        value={draft()}
        onInput={(e) => setDraft(e.currentTarget.value)}
        onChange={commit}
        onKeyDown={(e) => {
          if (e.key === 'Enter') commit();
        }}
      />
      <Show
        when={error()}
        fallback={
          <Show when={preview()}>
            {(p) => (
              <p class="m-0 fs-11 text-[var(--sy-text-muted)]" data-testid={`${testId()}-preview`}>
                e.g. <code class="font-mono-ide text-[var(--sy-text-secondary)]">{p()}</code>
              </p>
            )}
          </Show>
        }
      >
        {(e) => (
          <p class="m-0 fs-11 text-[var(--sy-red)]" role="alert" data-testid={`${testId()}-error`}>
            {e()}
          </p>
        )}
      </Show>
      <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">{VARS_HINT}</p>
    </div>
  );
}

export interface ProjectsDialogProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  onClose: () => void;
  /** Start a chat for a registered repo (the caller opens the session dialog). */
  onChat?: (req: { repo: Repo; projectId?: string }) => void;
}

/**
 * Projects and repos: each project owns a repo registry keyed by `remote_url` and delivery
 * defaults. Start a chat for any registered repo from here.
 */
export function ProjectsDialog(props: ProjectsDialogProps) {
  const app = useApp();

  const [form, setForm] = createSignal<'project' | 'repo' | null>(null);
  const [parentId, setParentId] = createSignal('');
  const [name, setName] = createSignal('');
  const [remoteUrl, setRemoteUrl] = createSignal('');
  const [defaultBranch, setDefaultBranch] = createSignal('');
  const [attachRepoId, setAttachRepoId] = createSignal('');
  /** The new repo is hosted by Syre (no remote URL; optionally imported). */
  const [hosted, setHosted] = createSignal(false);
  const [importUrl, setImportUrl] = createSignal('');
  const canSubmitRepo = () => {
    if (attachRepoId()) return true;
    return hosted() ? !!name().trim() : !!remoteUrl().trim();
  };
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  /** The repo whose pipeline runs are open (over this dialog). */
  const [runsOf, setRunsOf] = createSignal<{ project: Project; repo: Repo } | null>(null);
  /** The project whose registry images are open (over this dialog). */
  const [registryOf, setRegistryOf] = createSignal<Project | null>(null);
  /** The project whose trackers or alert sources dialog is open. */
  const [opsOf, setOpsOf] = createSignal<{ project: Project; what: 'trackers' | 'alerts' } | null>(null);
  const [selectedTargets, setSelectedTargets] = createSignal<Record<string, string>>({});
  /** Unsaved pipeline edits by repo id. */
  const [pipelineDrafts, setPipelineDrafts] = createSignal<Record<string, string>>({});

  const nonDefaultProjects = createMemo(() => app.fleet.projects().filter((p) => !p.is_default));
  const fleetBranchTemplate = createMemo(() => app.fleet.settings().branch_template || '');

  onSettled(() => {
    void app.projectDiscovery.refresh();
  });

  function openDiscoveryWizard(step: 1 | 2): void {
    props.onClose();
    app.projectDiscovery.openWizard(step);
  }

  function targetProjectFor(key: string): string {
    const picked = selectedTargets()[key];
    if (picked && nonDefaultProjects().some((p) => p.id === picked)) return picked;
    return nonDefaultProjects()[0]?.id ?? '';
  }

  function setTargetProject(key: string, projectId: string): void {
    setSelectedTargets((cur) => ({ ...cur, [key]: projectId }));
  }

  async function run(fn: () => Promise<void>, conflictName?: string): Promise<void> {
    setError('');
    try {
      await fn();
    } catch (err) {
      setError(formatProjectError(err, 'Could not save changes', conflictName));
    }
  }

  async function addDiscoveredToProject(prop: DiscoveredRepoProposal): Promise<void> {
    const projectId = targetProjectFor(prop.key);
    if (!projectId || !prop.remote_url) return;
    await run(async () => {
      await app.projectDiscovery.apply({
        items: [
          {
            project_id: projectId,
            repo_name: prop.suggested_name,
            remote_url: prop.remote_url,
            default_branch: prop.default_branch,
            path: prop.paths[0],
          },
        ],
      });
    });
  }

  async function createProjectFromDiscovered(prop: DiscoveredRepoProposal): Promise<void> {
    if (!prop.remote_url) return;
    await run(async () => {
      await app.projectDiscovery.apply({
        items: [
          {
            project_name: prop.suggested_name || prop.key,
            repo_name: prop.suggested_name,
            remote_url: prop.remote_url,
            default_branch: prop.default_branch,
            path: prop.paths[0],
          },
        ],
      });
    }, prop.suggested_name);
  }

  async function ignoreDiscovered(prop: DiscoveredRepoProposal): Promise<void> {
    await run(async () => {
      await app.projectDiscovery.ignoreRepo({
        key: prop.key,
        remote_url: prop.remote_url,
        path: prop.paths[0],
      });
    });
  }

  async function unignoreRepo(key: string): Promise<void> {
    await run(async () => {
      await app.projectDiscovery.unignoreRepo(key);
    });
  }

  function reposOf(projectId: string): Repo[] {
    return app.fleet.repos().filter((r) => repoBelongsToProject(r, projectId));
  }

  function attachableRepos(projectId: string): Repo[] {
    return app.fleet.repos().filter((r) => !repoBelongsToProject(r, projectId));
  }

  function startForm(kind: 'project' | 'repo', parent: string): void {
    setError('');
    if (form() === kind && parentId() === parent) {
      setForm(null);
      return;
    }
    setForm(kind);
    setParentId(parent);
    setName('');
    setRemoteUrl('');
    setDefaultBranch('');
    setAttachRepoId('');
    setHosted(false);
    setImportUrl('');
  }

  async function submit(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    const kind = form();
    if (!kind || busy()) return;
    setBusy(true);
    setError('');
    try {
      const trimmedName = name().trim();
      if (kind === 'project') {
        app.fleet.upsertProject(await app.api.createProject({ name: trimmedName }));
      } else if (attachRepoId()) {
        app.fleet.upsertRepo(
          await app.api.createRepo(parentId(), { repo_id: attachRepoId() }),
        );
      } else if (hosted()) {
        app.fleet.upsertRepo(
          await app.api.createRepo(parentId(), {
            hosted: true,
            name: trimmedName,
            default_branch: defaultBranch().trim() || undefined,
            import_url: importUrl().trim() || undefined,
          }),
        );
      } else {
        app.fleet.upsertRepo(
          await app.api.createRepo(parentId(), {
            remote_url: remoteUrl().trim(),
            name: trimmedName || undefined,
            default_branch: defaultBranch().trim() || undefined,
          }),
        );
      }
      setForm(null);
    } catch (err) {
      setError(
        formatProjectError(
          err,
          'Could not save',
          kind === 'project' ? name().trim() : undefined,
        ),
      );
    } finally {
      setBusy(false);
    }
  }

  async function deleteProject(p: Project): Promise<void> {
    if (p.is_default) return;
    const confirmed = await app.confirmDialog.confirm({
      title: 'Delete project?',
      message: `Delete project “${p.name}”? Shared repos remain in their other projects.`,
      confirmLabel: 'Delete project',
      danger: true,
    });
    if (!confirmed) return;
    await run(async () => {
      await app.api.deleteProject(p.id);
      app.fleet.removeProject(p.id);
    });
  }

  async function updateProjectDelivery(
    p: Project,
    delivery_mode: string,
    merge_style: string,
  ): Promise<void> {
    await run(async () => {
      app.fleet.upsertProject(
        await app.api.updateProject(p.id, { delivery_mode, merge_style }),
      );
    });
  }

  async function updateProjectQuestionAutonomy(p: Project, raw: string): Promise<void> {
    const question_autonomy = (raw || '') as '' | QuestionAutonomyLevel;
    await run(async () => {
      app.fleet.upsertProject(
        await app.api.updateProject(p.id, {
          autonomy: { ...(p.autonomy ?? {}), question_autonomy },
        }),
      );
    });
  }

  /** At most this many of the project's work at once; empty or 0 lifts the cap (SYR-WZGZ6). */
  async function updateProjectCap(p: Project, raw: string): Promise<void> {
    const n = raw.trim() === '' ? 0 : Number(raw);
    if (!Number.isInteger(n) || n < 0) return;
    await run(async () => {
      app.fleet.upsertProject(await app.api.updateProject(p.id, { max_concurrent: n }));
    });
  }

  /**
   * hermetic_container (SYR-4HJ5Q): a path ending in Containerfile or Dockerfile is built
   * from the repo; anything else is an image reference. Empty turns it off.
   */
  async function updateProjectContainer(p: Project, raw: string): Promise<void> {
    const v = raw.trim();
    const isFile = /(^|\/)(Containerfile|Dockerfile)([.\w-]*)$/i.test(v);
    await run(async () => {
      app.fleet.upsertProject(
        await app.api.updateProject(p.id, {
          container_image: isFile ? '' : v,
          containerfile: isFile ? v : '',
        }),
      );
    });
  }

  async function updateProjectBranchTemplate(p: Project, v: string): Promise<void> {
    await run(async () => {
      app.fleet.upsertProject(await app.api.updateProject(p.id, { branch_template: v }));
    });
  }

  async function updateRepoDelivery(
    p: Project,
    r: Repo,
    delivery_mode: string,
    merge_style: string,
  ): Promise<void> {
    await run(async () => {
      app.fleet.upsertRepo(
        await app.api.updateRepo(p.id, r.id, { delivery_mode, merge_style }),
      );
    });
  }

  function pipelineDraft(r: Repo): string {
    return pipelineDrafts()[r.id] ?? r.pipeline ?? '';
  }

  function setPipelineDraft(r: Repo, text: string): void {
    setPipelineDrafts((cur) => ({ ...cur, [r.id]: text }));
  }

  function pipelineDirty(r: Repo): boolean {
    const draft = pipelineDrafts()[r.id];
    return draft !== undefined && draft !== (r.pipeline ?? '');
  }

  /** Stores the repo's pipeline in Syre (the hub checks it with the gate's parser); empty clears it. */
  async function saveRepoPipeline(p: Project, r: Repo): Promise<void> {
    const pipeline = pipelineDraft(r);
    await run(async () => {
      app.fleet.upsertRepo(await app.api.updateRepo(p.id, r.id, { pipeline }));
      setPipelineDrafts((cur) => {
        const next = { ...cur };
        delete next[r.id];
        return next;
      });
    });
  }

  async function deleteRepo(p: Project, r: Repo): Promise<void> {
    await run(async () => {
      const res = await app.api.deleteRepo(p.id, r.id);
      if (res.deleted === false && res.repo) {
        app.fleet.upsertRepo(res.repo);
      } else {
        app.fleet.removeRepo(r.id);
      }
    });
  }

  function startChat(p: Project, repo: Repo): void {
    props.onChat?.({ repo, projectId: p.id });
  }

  return (
    <>
      <ModalDialog
        open={(props.open ?? true) && !runsOf() && !registryOf() && !opsOf()}
        onOpenChange={(next) => {
          if (!next && !runsOf() && !registryOf() && !opsOf()) props.onClose();
        }}
        labelledBy="sy-projects-title"
        panelClass="w-full max-w-2xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto"
      >
        <div data-dialog-header="" class="flex items-start gap-3 mb-4">
          <div class="flex-1">
            <h2 id="sy-projects-title" class="m-0 fs-15 font-semibold">
              Projects and repos
            </h2>
            <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
              Organize work by project and link repositories across one or more projects.
            </p>
          </div>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="projects-discover"
            onClick={() => openDiscoveryWizard(1)}
          >
            Discover
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            data-testid="projects-new"
            onClick={() => startForm('project', '')}
          >
            <Icon name="plus" size={12} />
            Project
          </button>
          <button type="button" class="sy-icon-btn" aria-label="Close" onClick={() => props.onClose()}>
            <Icon name="close" size={15} />
          </button>
        </div>

        <Show when={error()}>
          {(err) => (
            <p
              role="alert"
              class="m-0 mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
            >
              {err()}
            </p>
          )}
        </Show>

        <Show when={app.projectDiscovery.proposals().length > 0}>
          <section
            class="mb-3 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] p-3"
            data-testid="discovered-repos-section"
          >
            <div class="flex flex-wrap items-center gap-2 mb-2">
              <h3 class="m-0 fs-12.5 font-semibold flex-1">
                Discovered repositories ({app.projectDiscovery.proposals().length})
              </h3>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="projects-smart-group-ai"
                onClick={() => openDiscoveryWizard(2)}
              >
                ✦ Smart-group with AI
              </button>
            </div>
            <ul class="m-0 p-0 list-none flex flex-col gap-1.5">
              <For each={app.projectDiscovery.proposals()} keyed={(p) => p.key}>
                {(prop) => (
                  <li
                    class="flex flex-wrap items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-2.5 py-2"
                    data-discovered-key={prop().key}
                  >
                    <div class="flex-1 min-w-[180px]">
                      <div class="fs-12 font-medium truncate">{prop().suggested_name}</div>
                      <div class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] truncate">
                        {prop().remote_url || prop().paths[0]}
                      </div>
                      <Show when={prop().summary}>
                        {(s) => (
                          <div class="fs-11 text-[var(--sy-text-secondary)] truncate">{s()}</div>
                        )}
                      </Show>
                    </div>
                    <Show when={nonDefaultProjects().length > 0}>
                      <select
                        class="sy-field sy-field-sm fs-11 py-0.5 max-w-[150px]"
                        aria-label={`Target project for ${prop().suggested_name}`}
                        value={targetProjectFor(prop().key)}
                        onChange={(e) => setTargetProject(prop().key, e.currentTarget.value)}
                      >
                        <For each={nonDefaultProjects()} keyed={(p) => p.id}>
                          {(p) => <option value={p().id}>{p().name}</option>}
                        </For>
                      </select>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        disabled={busy()}
                        data-testid="discovered-add-existing"
                        onClick={() => void addDiscoveredToProject(prop())}
                      >
                        Add
                      </button>
                    </Show>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-soft"
                      disabled={busy()}
                      data-testid="discovered-new-project"
                      onClick={() => void createProjectFromDiscovered(prop())}
                    >
                      New project
                    </button>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      disabled={busy()}
                      data-testid="discovered-ignore"
                      onClick={() => void ignoreDiscovered(prop())}
                    >
                      Ignore
                    </button>
                  </li>
                )}
              </For>
            </ul>
          </section>
        </Show>

        <Show when={form() === 'project'}>
          <form
            class="mb-3 flex gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-3"
            onSubmit={(e) => void submit(e)}
          >
            <label class="sy-sr-only" for="sy-proj-name">
              Project name
            </label>
            <input
              id="sy-proj-name"
              name="name"
              class="sy-field sy-field-sm flex-1"
              autofocus
              placeholder="Project name"
              value={name()}
              onInput={(e) => setName(e.currentTarget.value)}
            />
            <button type="button" class="sy-btn sy-btn-sm" onClick={() => setForm(null)}>
              Cancel
            </button>
            <button
              type="submit"
              class="sy-btn sy-btn-sm sy-btn-primary"
              disabled={!name().trim() || busy()}
            >
              Add
            </button>
          </form>
        </Show>

        <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="projects-list">
          <For
            each={app.fleet.projects()}
            keyed={(p) => p.id}
            fallback={<li class="fs-12.5 text-[var(--sy-text-muted)]">No projects yet.</li>}
          >
            {(p) => {
              const attachable = createMemo(() => attachableRepos(p().id));
              const projectRepos = createMemo(() => reposOf(p().id));
              return (
                <li
                  class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-3"
                  data-project={p().name}
                >
                  <div class="flex items-center gap-2">
                    <Icon name="project" size={13} />
                    <h3 class="m-0 flex-1 fs-13 font-semibold truncate">
                      {p().name}
                      <Show when={p().is_default}>
                        <span class="ml-1.5 fs-11 font-normal text-[var(--sy-text-muted)]">
                          built-in
                        </span>
                      </Show>
                    </h3>
                    <Tooltip text="The project's images in the hub's registry">
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        data-testid={`project-registry-${p().sid}`}
                        aria-label={`Container images of ${p().name}`}
                        onClick={() => setRegistryOf(p())}
                      >
                        Images
                      </button>
                    </Tooltip>
                    <Tooltip text="Sync the project's issues with GitHub Issues, Linear, Jira or ka">
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        data-testid={`project-trackers-${p().sid}`}
                        aria-label={`Trackers of ${p().name}`}
                        onClick={() => setOpsOf({ project: p(), what: 'trackers' })}
                      >
                        Trackers
                      </button>
                    </Tooltip>
                    <Tooltip text="Alertmanager, Datadog or Grafana alerts that become incidents">
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        data-testid={`project-alerts-${p().sid}`}
                        aria-label={`Alert sources of ${p().name}`}
                        onClick={() => setOpsOf({ project: p(), what: 'alerts' })}
                      >
                        Alerts
                      </button>
                    </Tooltip>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      onClick={() => startForm('repo', p().id)}
                      aria-label={`Add a repo to ${p().name}`}
                    >
                      <Icon name="plus" size={12} />
                      Repo
                    </button>
                    <Show when={!p().is_default}>
                      <Tooltip text="Delete the project (shared repos stay in other projects)">
                        <button
                          type="button"
                          class="sy-icon-btn sy-icon-btn-sm"
                          aria-label={`Delete project ${p().name}`}
                          onClick={() => void deleteProject(p())}
                        >
                          <Icon name="trash" size={13} />
                        </button>
                      </Tooltip>
                    </Show>
                  </div>

                  <Show when={p().headline}>
                    {(headline) => (
                      <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
                        {headline()}{' '}
                        <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                          ✦
                        </span>
                        <span class="sy-sr-only">(written by the orchestrator)</span>
                      </p>
                    )}
                  </Show>

                  <div class="mt-2 flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                    <span>Delivery:</span>
                    <select
                      class="sy-field sy-field-sm fs-11 py-0.5"
                      aria-label={`Delivery mode for project ${p().name}`}
                      value={p().delivery_mode || ''}
                      onChange={(e) =>
                        void updateProjectDelivery(p(), e.currentTarget.value, p().merge_style || '')
                      }
                    >
                      <option value="">Inherit global</option>
                      <For each={DELIVERY_MODE_CHOICES}>
                        {(opt) => <option value={opt.value}>{opt.label}</option>}
                      </For>
                    </select>

                    <select
                      class="sy-field sy-field-sm fs-11 py-0.5"
                      aria-label={`Merge style for project ${p().name}`}
                      value={p().merge_style || ''}
                      onChange={(e) =>
                        void updateProjectDelivery(
                          p(),
                          p().delivery_mode || '',
                          e.currentTarget.value,
                        )
                      }
                    >
                      <option value="">Inherit style</option>
                      <For each={MERGE_STYLE_OPTIONS}>
                        {(opt) => <option value={opt.value}>{opt.label}</option>}
                      </For>
                    </select>

                    <span>Questions:</span>
                    <select
                      class="sy-field sy-field-sm fs-11 py-0.5"
                      aria-label={`Question autonomy for project ${p().name}`}
                      data-testid={`project-question-autonomy-${p().sid}`}
                      value={p().autonomy?.question_autonomy || ''}
                      onChange={(e) =>
                        void updateProjectQuestionAutonomy(p(), e.currentTarget.value)
                      }
                    >
                      <option value="">Inherit global</option>
                      <For each={QUESTION_AUTONOMY_OPTIONS}>
                        {(opt) => <option value={opt.value}>{opt.shortLabel}</option>}
                      </For>
                    </select>

                    <label
                      class="inline-flex items-center gap-1"
                      title="At most this many of the project's tasks and issue runs at once; more wait in the queue. Empty: no limit."
                    >
                      <span>At once:</span>
                      <input
                        type="number"
                        min="0"
                        max="1000"
                        class="sy-field sy-field-sm fs-11 py-0.5 w-16"
                        placeholder="any"
                        aria-label={`Most at once for project ${p().name}`}
                        data-testid={`project-max-concurrent-${p().sid}`}
                        value={p().max_concurrent || ''}
                        onChange={(e) => void updateProjectCap(p(), e.currentTarget.value)}
                      />
                    </label>

                    <label
                      class="inline-flex items-center gap-1"
                      title="Run this project's agent sessions in a container (Linux machines with Podman or Docker): an image such as fedora:45, or a Containerfile or Dockerfile path in the repo. The host's agent and its login are mounted in. Empty: off."
                    >
                      <span>Container:</span>
                      <input
                        type="text"
                        class="sy-field sy-field-sm text-[11px] py-0.5 w-40"
                        placeholder="off"
                        aria-label={`Container image or Containerfile for project ${p().name}`}
                        data-testid={`project-container-${p().sid}`}
                        value={p().containerfile || p().container_image || ''}
                        onChange={(e) => void updateProjectContainer(p(), e.currentTarget.value)}
                      />
                    </label>

                    <div
                      class="basis-full"
                      title="The branch Syre suggests for this project's work, and the one Autopilot works on (SYR-3XZER). Empty: the fleet's, from Settings."
                    >
                      <span class="block mb-0.5">Branch names:</span>
                      <BranchTemplateField
                        testId={`project-branch-template-${p().sid}`}
                        label={`Branch name template for project ${p().name}`}
                        placeholder={fleetBranchTemplate() || '{type}/{ref}-{slug}'}
                        value={p().branch_template || ''}
                        user={app.fleet.settings().branch_user || ''}
                        projectName={p().name}
                        onValueChange={(v) => void updateProjectBranchTemplate(p(), v)}
                      />
                    </div>
                  </div>

                  <Show when={form() === 'repo' && parentId() === p().id}>
                    <form
                      class="mt-2 grid grid-cols-[minmax(0,2fr)_minmax(0,1fr)] gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-3"
                      onSubmit={(e) => void submit(e)}
                    >
                      <Show when={attachable().length > 0}>
                        <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)] col-span-2">
                          Attach existing repo
                          <select
                            name="attach_repo_id"
                            class="sy-field sy-field-sm"
                            data-testid={`attach-repo-select-${p().sid}`}
                            value={attachRepoId()}
                            onChange={(e) => setAttachRepoId(e.currentTarget.value)}
                          >
                            <option value="">Register a new repository URL…</option>
                            <For each={attachable()} keyed={(r) => r.id}>
                              {(existing) => (
                                <option value={existing().id}>
                                  {existing().name} ({repoLocation(existing())})
                                </option>
                              )}
                            </For>
                          </select>
                        </label>
                      </Show>

                      <Show when={!attachRepoId()}>
                        <label class="col-span-2 flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                          <input
                            type="checkbox"
                            name="hosted"
                            data-testid="repo-hosted-toggle"
                            checked={hosted()}
                            onChange={(e) => setHosted(e.currentTarget.checked)}
                          />
                          Hosted by Syre: the hub keeps the repo, with no other remote
                        </label>
                        <Show
                          when={hosted()}
                          fallback={
                            <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)] col-span-2">
                              Remote URL
                              <input
                                name="remote_url"
                                class="sy-field sy-field-sm font-mono-ide"
                                autofocus
                                placeholder="https://github.com/org/repo.git"
                                value={remoteUrl()}
                                onInput={(e) => setRemoteUrl(e.currentTarget.value)}
                              />
                            </label>
                          }
                        >
                          <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)] col-span-2">
                            Import from (optional)
                            <input
                              name="import_url"
                              class="sy-field sy-field-sm font-mono-ide"
                              placeholder="A repository URL or a path on the hub; empty starts empty"
                              value={importUrl()}
                              onInput={(e) => setImportUrl(e.currentTarget.value)}
                            />
                          </label>
                        </Show>
                        <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)]">
                          {hosted() ? 'Name' : 'Name (optional)'}
                          <input
                            name="name"
                            class="sy-field sy-field-sm"
                            placeholder={hosted() ? 'Letters, digits, . _ -' : 'Defaults to repo name'}
                            value={name()}
                            onInput={(e) => setName(e.currentTarget.value)}
                          />
                        </label>
                        <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)]">
                          Default branch (optional)
                          <input
                            name="default_branch"
                            class="sy-field sy-field-sm font-mono-ide"
                            placeholder="main"
                            value={defaultBranch()}
                            onInput={(e) => setDefaultBranch(e.currentTarget.value)}
                          />
                        </label>
                      </Show>

                      <div class="col-span-2 flex justify-end gap-2">
                        <button type="button" class="sy-btn sy-btn-sm" onClick={() => setForm(null)}>
                          Cancel
                        </button>
                        <button
                          type="submit"
                          class="sy-btn sy-btn-sm sy-btn-primary"
                          disabled={!canSubmitRepo() || busy()}
                        >
                          {attachRepoId() ? 'Attach repo' : 'Add repo'}
                        </button>
                      </div>
                    </form>
                  </Show>

                  <ul class="m-0 mt-2 p-0 list-none flex flex-col gap-0.5">
                    <For
                      each={projectRepos()}
                      keyed={(r) => r.id}
                      fallback={
                        <li class="px-2 fs-12 text-[var(--sy-text-muted)]">No repos yet.</li>
                      }
                    >
                      {(r) => {
                        const shared = createMemo(() => isSharedRepo(r()));
                        return (
                          <li>
                            <div class="group flex items-center gap-2 rounded-[var(--sy-radius-md)] px-2 py-1 hover:bg-[var(--sy-raised)]">
                              <Icon name="repo" size={12} />
                              <span class="fs-12.5 truncate">{r().name}</span>
                              <Show when={shared()}>
                                <Tooltip text={`Shared across ${r().project_ids.length} projects`}>
                                  <span
                                    class="rounded px-1.5 py-0.5 fs-10 bg-[var(--sy-raised)] text-[var(--sy-text-muted)]"
                                    data-testid="repo-shared-badge"
                                  >
                                    shared
                                  </span>
                                </Tooltip>
                              </Show>
                              <Show when={isHostedRepo(r())}>
                                <Tooltip text="Hosted by Syre: clone it from the hub">
                                  <span
                                    class="rounded px-1.5 py-0.5 fs-10 bg-[var(--sy-raised)] text-[var(--sy-text-muted)]"
                                    data-testid={`repo-hosted-badge-${r().sid}`}
                                  >
                                    hosted
                                  </span>
                                </Tooltip>
                              </Show>
                              <span
                                class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate"
                                data-testid={`repo-location-${r().sid}`}
                              >
                                {repoLocation(r())}
                              </span>
                              <Show when={r().default_branch}>
                                {(branch) => (
                                  <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">
                                    ({branch()})
                                  </span>
                                )}
                              </Show>
                              <span class="flex-1" />
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm"
                                data-testid={`repo-pipeline-runs-${r().sid}`}
                                onClick={() => setRunsOf({ project: p(), repo: r() })}
                                aria-label={`Pipeline runs of ${r().name}`}
                              >
                                Runs
                              </button>
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm"
                                onClick={() => startChat(p(), r())}
                                aria-label={`Start a chat in ${r().name}`}
                              >
                                Chat here
                              </button>
                              <Tooltip
                                text={
                                  shared()
                                    ? 'Detach from this project (kept in other projects)'
                                    : 'Remove the repo from the project'
                                }
                              >
                                <button
                                  type="button"
                                  class="sy-icon-btn sy-icon-btn-sm"
                                  aria-label={`Remove repo ${r().name}`}
                                  onClick={() => void deleteRepo(p(), r())}
                                >
                                  <Icon name="close" size={12} />
                                </button>
                              </Tooltip>
                            </div>

                            <div class="ml-5 mb-1 flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                              <select
                                class="sy-field sy-field-sm fs-11 py-0.5"
                                aria-label={`Delivery mode for repo ${r().name}`}
                                value={r().delivery_mode || ''}
                                onChange={(e) =>
                                  void updateRepoDelivery(
                                    p(),
                                    r(),
                                    e.currentTarget.value,
                                    r().merge_style || '',
                                  )
                                }
                              >
                                <option value="">
                                  {isHostedRepo(r())
                                    ? 'Inherit project (direct if it opens PRs)'
                                    : 'Inherit project'}
                                </option>
                                <For each={deliveryChoicesFor(r())}>
                                  {(opt) => <option value={opt.value}>{opt.label}</option>}
                                </For>
                              </select>
                              <select
                                class="sy-field sy-field-sm fs-11 py-0.5"
                                aria-label={`Merge style for repo ${r().name}`}
                                value={r().merge_style || ''}
                                onChange={(e) =>
                                  void updateRepoDelivery(
                                    p(),
                                    r(),
                                    r().delivery_mode || '',
                                    e.currentTarget.value,
                                  )
                                }
                              >
                                <option value="">Inherit style</option>
                                <For each={MERGE_STYLE_OPTIONS}>
                                  {(opt) => <option value={opt.value}>{opt.label}</option>}
                                </For>
                              </select>
                            </div>

                            <div class="ml-5 mb-1">
                              <ReleaseGatePanel projectId={p().id} repo={r()} />
                            </div>
                            <Show when={isHostedRepo(r()) && r().clone_url}>
                              {(cloneUrl) => (
                                <p
                                  class="ml-5 mb-1 mt-0 fs-11 text-[var(--sy-text-muted)]"
                                  data-testid={`repo-clone-help-${r().sid}`}
                                >
                                  Clone:{' '}
                                  <span class="font-mono-ide select-all">git clone {cloneUrl()}</span>.
                                  Sign git in with your Syre login once:{' '}
                                  <span class="font-mono-ide select-all">
                                    {credentialHelperCommand(cloneUrl())}
                                  </span>
                                </p>
                              )}
                            </Show>
                            <Show when={isHostedRepo(r())}>
                              <RepoGit class="block ml-5 mb-1" repo={r()} />
                            </Show>
                            <details
                              class="ml-5 mb-1 fs-11 text-[var(--sy-text-muted)]"
                              data-testid={`repo-pipeline-${r().sid}`}
                              open={!!r().pipeline}
                            >
                              <summary class="cursor-pointer">
                                Pipeline:{' '}
                                {r().pipeline
                                  ? 'stored in Syre'
                                  : 'the repo’s .syre/pipeline.toml'}
                              </summary>
                              <p class="m-0 mt-1">
                                For a repo that cannot carry{' '}
                                <span class="font-mono-ide">.syre/pipeline.toml</span> (someone
                                else’s repo), store the same TOML here. When set, it is the repo’s
                                pipeline and the file is not read. Leave it empty to use the file.
                              </p>
                              <label class="sy-sr-only" for={`sy-repo-pipeline-${r().sid}`}>
                                Pipeline for repo {r().name}
                              </label>
                              <textarea
                                id={`sy-repo-pipeline-${r().sid}`}
                                class="sy-field sy-field-sm font-mono-ide fs-11 mt-1 w-full"
                                rows={7}
                                spellcheck="false"
                                data-testid={`repo-pipeline-text-${r().sid}`}
                                placeholder={PIPELINE_PLACEHOLDER}
                                value={pipelineDraft(r())}
                                onInput={(e) => setPipelineDraft(r(), e.currentTarget.value)}
                              />
                              <div class="mt-1 flex justify-end gap-2">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm"
                                  data-testid={`repo-pipeline-save-${r().sid}`}
                                  disabled={busy() || !pipelineDirty(r())}
                                  onClick={() => void saveRepoPipeline(p(), r())}
                                >
                                  Save pipeline
                                </button>
                              </div>
                            </details>
                          </li>
                        );
                      }}
                    </For>
                  </ul>
                </li>
              );
            }}
          </For>
        </ul>

        <Show when={app.projectDiscovery.ignored().length > 0}>
          <details
            class="mt-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2"
            data-testid="ignored-repos-section"
          >
            <summary class="cursor-pointer fs-12 text-[var(--sy-text-secondary)]">
              Ignored repositories ({app.projectDiscovery.ignored().length})
            </summary>
            <ul class="m-0 mt-2 p-0 list-none flex flex-col gap-1">
              <For each={app.projectDiscovery.ignored()} keyed={(ig) => ig.key}>
                {(ig) => (
                  <li class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]">
                    <span class="font-mono-ide flex-1 truncate">{ig().remote_url || ig().key}</span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      disabled={busy()}
                      data-testid="unignore-repo"
                      onClick={() => void unignoreRepo(ig().key)}
                    >
                      Restore
                    </button>
                  </li>
                )}
              </For>
            </ul>
          </details>
        </Show>
      </ModalDialog>

      <Show when={runsOf()}>
        {(o) => (
          <PipelineRunsDialog
            project={o().project}
            repo={o().repo}
            onClose={() => setRunsOf(null)}
          />
        )}
      </Show>
      <Show when={registryOf()}>
        {(p) => <RegistryDialog project={p()} onClose={() => setRegistryOf(null)} />}
      </Show>
      <Show when={opsOf()}>
        {(o) => (
          <Show
            when={o().what === 'trackers'}
            fallback={<AlertSourcesDialog project={o().project} onClose={() => setOpsOf(null)} />}
          >
            <TrackersDialog project={o().project} onClose={() => setOpsOf(null)} />
          </Show>
        )}
      </Show>
    </>
  );
}

export default ProjectsDialog;
