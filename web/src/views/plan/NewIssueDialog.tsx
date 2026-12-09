import { For, Show, createMemo, createSignal } from 'solid-js';
import { deriveSlugPreview, issueLabel } from '../../core/models/issue-label';
import {
  type Issue,
  type IssueKind,
  type IssuePriority,
  repoBelongsToProject,
} from '../../core/models/syre.models';
import { useApp } from '../../core/app-context';
import { IssueId } from '../../shared/IssueId';
import { ModalDialog } from '../../shared/ModalDialog';
import {
  ALL_MACHINES,
  type MachineTarget,
  isAllMachines,
} from '../../shared/machines/machine-target';
import { MachineTargetPicker } from '../../shared/machines/MachineTargetPicker';
import { isContainerKind } from './board-logic';

const KINDS: readonly IssueKind[] = ['feature', 'bug', 'chore', 'spike', 'epic', 'initiative'];
const PRIORITIES: readonly IssuePriority[] = ['P0', 'P1', 'P2', 'P3'];

function errText(err: unknown): string {
  return err instanceof Error ? err.message : 'Could not create the issue';
}

export interface NewIssueDialogProps {
  open?: boolean;
  onClose: () => void;
}

/**
 * Creates an issue (or an initiative / epic container) on the hub, then its repo
 * bindings and blocked_by edges.
 */
export function NewIssueDialog(props: NewIssueDialogProps) {
  const app = useApp();

  const [projectPick, setProjectPick] = createSignal('');
  const [kind, setKind] = createSignal<IssueKind>('feature');
  const [priority, setPriority] = createSignal<IssuePriority>('P2');
  const [parentId, setParentId] = createSignal('');
  const [title, setTitle] = createSignal('');
  const [slug, setSlug] = createSignal('');
  const [externalId, setExternalId] = createSignal('');
  const [body, setBody] = createSignal('');
  const [acceptance, setAcceptance] = createSignal('');
  const [repoIds, setRepoIds] = createSignal<string[]>([]);
  const [blockerIds, setBlockerIds] = createSignal<string[]>([]);
  const [hintAgent, setHintAgent] = createSignal('');
  const [hintModel, setHintModel] = createSignal('');
  const [hintMachine, setHintMachine] = createSignal('');
  /** Where the issue's work may run (SYR-0M4QQ). */
  const [runOn, setRunOn] = createSignal<MachineTarget>(ALL_MACHINES);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  /** Set when the issue was created but a link after it failed: never create it twice. */
  const [created, setCreated] = createSignal(false);

  const projectId = createMemo(() => {
    const picked = projectPick();
    if (picked) return picked;
    const projects = app.fleet.projects();
    if (projects.length === 0) return '';
    return (projects.find((p) => p.is_default) ?? projects[0]).id;
  });

  const container = createMemo(() => isContainerKind(kind()));
  const slugPlaceholder = createMemo(() => deriveSlugPreview(title(), kind()));

  const parents = createMemo(() => {
    const project = projectId();
    const k = kind();
    return app.issues.issues().filter((t) => {
      if (t.project_id !== project) return false;
      if (k === 'epic') return t.kind === 'initiative';
      return t.kind === 'initiative' || t.kind === 'epic';
    });
  });

  const repos = createMemo(() =>
    app.fleet.repos().filter((r) => repoBelongsToProject(r, projectId())),
  );

  const blockerChoices = createMemo(() =>
    app.issues
      .issues()
      .filter((t) => t.project_id === projectId() && !isContainerKind(t.kind)),
  );

  const handleKindChange = (next: IssueKind) => {
    setKind(next);
    if (next === 'initiative') {
      setParentId('');
      return;
    }
    const project = projectId();
    const currentParent = parentId();
    const stillValid = app.issues.issues().some((t) => {
      if (t.id !== currentParent || t.project_id !== project) return false;
      if (next === 'epic') return t.kind === 'initiative';
      return t.kind === 'initiative' || t.kind === 'epic';
    });
    if (!stillValid) setParentId('');
  };

  /** Parent, repos and blockers belong to a project; another project starts them empty. */
  const changeProject = (id: string) => {
    if (id === projectId()) return;
    setProjectPick(id);
    setParentId('');
    setRepoIds([]);
    setBlockerIds([]);
  };

  const toggleId = (
    setter: (fn: (cur: string[]) => string[]) => void,
    id: string,
    on: boolean,
  ) => {
    setter((cur) => (on ? (cur.includes(id) ? cur : [...cur, id]) : cur.filter((x) => x !== id)));
  };

  const submit = async (ev: SubmitEvent) => {
    ev.preventDefault();
    const trimmedTitle = title().trim();
    if (!trimmedTitle || busy() || created()) return;
    setBusy(true);
    setError('');
    const acceptanceItems = acceptance()
      .split('\n')
      .map((line) => line.trim())
      .filter(Boolean)
      .map((text) => ({ text, done: false }));
    const hints: Issue['hints'] = {};
    if (hintAgent().trim()) hints.agent = hintAgent().trim();
    if (hintModel().trim()) hints.model = hintModel().trim();
    if (hintMachine().trim()) hints.machine = hintMachine().trim();
    // A ready issue with no repo is a decomposition pulse. When the user picked
    // repos, create it in the backlog, bind those repos, then move it to ready.
    const selectedRepos = container() ? [] : repoIds();
    const promote = selectedRepos.length > 0;
    try {
      const issue = await app.api.createIssue({
        project_id: projectId(),
        parent_id: kind() === 'initiative' ? '' : parentId(),
        kind: kind(),
        title: trimmedTitle,
        slug: slug().trim() || undefined,
        external_id: externalId().trim() || undefined,
        body: body().trim(),
        acceptance: acceptanceItems,
        priority: priority(),
        status: container() || promote ? 'backlog' : 'ready',
        hints,
      });
      app.issues.upsert(issue);
      try {
        // Before it can be ready with repos, so it never runs outside its Run on.
        if (!isAllMachines(runOn())) await app.api.setIssueScope(issue.id, runOn());
        for (const repoId of selectedRepos) {
          await app.api.putIssueRepo(issue.id, repoId);
        }
        for (const blockerId of blockerIds()) {
          const edge = await app.api.addIssueEdge(issue.id, blockerId);
          app.issues.upsertEdge(edge);
        }
        if (promote) {
          const ready = await app.api.updateIssue(issue.id, { status: 'ready' });
          app.issues.upsert(ready);
        }
      } catch (err) {
        setCreated(true);
        setError(`${issueLabel(issue)} was created, but a link failed: ${errText(err)}`);
        setBusy(false);
        return;
      }
      props.onClose();
    } catch (err) {
      setError(errText(err));
      setBusy(false);
    }
  };

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="sy-new-issue-title"
      panelClass="w-full max-w-lg max-h-[88vh] overflow-y-auto rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-4"
      align="top"
    >
      <h2 id="sy-new-issue-title" class="m-0 fs-15 font-semibold">
        New issue
      </h2>
      <form
        class="mt-3 flex flex-col gap-2.5 fs-12.5"
        data-testid="new-issue-dialog"
        onSubmit={(ev) => void submit(ev)}
      >
        <label class="block">
          Project
          <select
            class="sy-field sy-field-sm w-full mt-0.5"
            data-testid="nt-project"
            value={projectId()}
            onChange={(ev) => changeProject(ev.currentTarget.value)}
          >
            <For each={app.fleet.projects()}>
              {(p) => (
                <option value={p.id} selected={projectId() === p.id}>
                  {p.name}
                </option>
              )}
            </For>
          </select>
        </label>

        <div class="grid grid-cols-2 gap-2">
          <label class="block">
            Kind
            <select
              class="sy-field sy-field-sm w-full mt-0.5"
              data-testid="nt-kind"
              value={kind()}
              onChange={(ev) => handleKindChange(ev.currentTarget.value as IssueKind)}
            >
              <For each={KINDS}>
                {(k) => (
                  <option value={k} selected={kind() === k}>
                    {k}
                  </option>
                )}
              </For>
            </select>
          </label>
          <label class="block">
            Priority
            <select
              class="sy-field sy-field-sm w-full mt-0.5"
              data-testid="nt-priority"
              value={priority()}
              onChange={(ev) => setPriority(ev.currentTarget.value as IssuePriority)}
            >
              <For each={PRIORITIES}>
                {(p) => (
                  <option value={p} selected={priority() === p}>
                    {p}
                  </option>
                )}
              </For>
            </select>
          </label>
        </div>

        <Show when={kind() !== 'initiative'}>
          <label class="block">
            Parent
            <select
              class="sy-field sy-field-sm w-full mt-0.5"
              data-testid="nt-parent"
              value={parentId()}
              onChange={(ev) => setParentId(ev.currentTarget.value)}
            >
              <option value="" selected={parentId() === ''}>
                None
              </option>
              <For each={parents()}>
                {(t) => (
                  <option value={t.id} selected={parentId() === t.id}>
                    {issueLabel(t)} {t.title}
                  </option>
                )}
              </For>
            </select>
          </label>
        </Show>

        <label class="block">
          Title
          <input
            class="sy-field sy-field-sm w-full mt-0.5"
            data-testid="nt-title"
            data-dialog-focus=""
            required
            value={title()}
            onInput={(ev) => setTitle(ev.currentTarget.value)}
          />
        </label>

        <div class="grid grid-cols-2 gap-2">
          <label class="block">
            Slug
            <input
              class="sy-field sy-field-sm w-full mt-0.5 font-mono-ide"
              data-testid="nt-slug"
              maxlength={24}
              placeholder={slugPlaceholder()}
              value={slug()}
              onInput={(ev) => setSlug(ev.currentTarget.value)}
            />
          </label>
          <label class="block">
            External ID
            <input
              class="sy-field sy-field-sm w-full mt-0.5 font-mono-ide"
              data-testid="nt-external-id"
              placeholder="e.g. PLAT-1043"
              value={externalId()}
              onInput={(ev) => setExternalId(ev.currentTarget.value)}
            />
          </label>
        </div>

        <label class="block">
          Body
          <textarea
            class="sy-field w-full mt-0.5 resize-y fs-12.5"
            rows={3}
            data-testid="nt-body"
            value={body()}
            onInput={(ev) => setBody(ev.currentTarget.value)}
          />
        </label>

        <label class="block">
          Acceptance
          <textarea
            class="sy-field w-full mt-0.5 resize-y fs-12.5"
            rows={3}
            data-testid="nt-acceptance"
            placeholder="One line per item"
            value={acceptance()}
            onInput={(ev) => setAcceptance(ev.currentTarget.value)}
          />
        </label>

        <Show when={!container()}>
          <fieldset class="border-0 p-0 m-0">
            <legend class="fs-12 text-[var(--sy-text-secondary)] mb-1">Repos</legend>
            <div class="max-h-28 overflow-auto flex flex-col gap-1" data-testid="nt-repos">
              <For
                each={repos()}
                fallback={
                  <span class="text-[var(--sy-text-muted)]">This project has no repos yet.</span>
                }
              >
                {(r) => (
                  <label class="flex items-center gap-2">
                    <input
                      type="checkbox"
                      checked={repoIds().includes(r.id)}
                      onChange={(ev) => toggleId(setRepoIds, r.id, ev.currentTarget.checked)}
                    />
                    {r.name}
                  </label>
                )}
              </For>
            </div>
          </fieldset>

          <fieldset class="border-0 p-0 m-0">
            <legend class="fs-12 text-[var(--sy-text-secondary)] mb-1">Blocked by</legend>
            <div class="max-h-28 overflow-auto flex flex-col gap-1" data-testid="nt-blockers">
              <For
                each={blockerChoices()}
                fallback={
                  <span class="text-[var(--sy-text-muted)]">No other issues in this project.</span>
                }
              >
                {(t) => (
                  <label class="flex items-center gap-2">
                    <input
                      type="checkbox"
                      checked={blockerIds().includes(t.id)}
                      onChange={(ev) => toggleId(setBlockerIds, t.id, ev.currentTarget.checked)}
                    />
                    <IssueId issue={t} /> {t.title}
                  </label>
                )}
              </For>
            </div>
          </fieldset>
        </Show>

        <div class="grid grid-cols-3 gap-2" data-testid="nt-hints">
          <label class="block fs-11 text-[var(--sy-text-muted)]">
            Agent
            <input
              class="sy-field sy-field-sm w-full mt-0.5"
              data-testid="nt-hint-agent"
              value={hintAgent()}
              onInput={(ev) => setHintAgent(ev.currentTarget.value)}
            />
          </label>
          <label class="block fs-11 text-[var(--sy-text-muted)]">
            Model
            <input
              class="sy-field sy-field-sm w-full mt-0.5"
              data-testid="nt-hint-model"
              value={hintModel()}
              onInput={(ev) => setHintModel(ev.currentTarget.value)}
            />
          </label>
          <label class="block fs-11 text-[var(--sy-text-muted)]">
            Machine
            <input
              class="sy-field sy-field-sm w-full mt-0.5"
              data-testid="nt-hint-machine"
              value={hintMachine()}
              onInput={(ev) => setHintMachine(ev.currentTarget.value)}
            />
          </label>
        </div>

        <div class="flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]" data-testid="nt-run-on">
          <span>Run on</span>
          <MachineTargetPicker
            mode="scope"
            hint="Where this issue's work may run"
            value={runOn()}
            onValueChange={setRunOn}
          />
        </div>

        <Show when={error()}>
          {(err) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="new-issue-error">
              {err()}
            </p>
          )}
        </Show>

        <div class="flex justify-end gap-1.5 pt-1">
          <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onClose()}>
            {created() ? 'Close' : 'Cancel'}
          </button>
          <button
            type="submit"
            class="sy-btn sy-btn-sm sy-btn-primary"
            data-testid="nt-submit"
            disabled={busy() || created() || !title().trim()}
          >
            Create
          </button>
        </div>
      </form>
    </ModalDialog>
  );
}

export default NewIssueDialog;
