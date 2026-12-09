import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type {
  DiscoveredRepoProposal,
  DiscoveryApplyItem,
  DiscoveryIgnoreItem,
  ProjectDiscoveryResponse,
} from '../../core/models/discovery.models';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { errorText } from '../../shared/error-text';

export interface ProposalDraftRow {
  proposal: DiscoveredRepoProposal;
  included: boolean;
  projectName: string;
  rationale: string;
}

export interface RootDraftRow {
  path: string;
  repos: number;
  selected: boolean;
  custom: boolean;
}

export interface ProjectOnboardingModalProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  initialStep?: 1 | 2;
  onClose?: () => void;
}

/**
 * Two-step workspace discovery and first-run onboarding modal (Projects Backbone Phases 3 & 4):
 * - Step 1: Confirm, add, or remove home-relative workspace roots.
 * - Step 2: Review proposed Projects (inline rename, merge multiple repos into one project,
 *   uncheck/ignore scratch repos, and optional opt-in "Smart-group with AI").
 */
export function ProjectOnboardingModal(props: ProjectOnboardingModalProps) {
  const app = useApp();

  const [step, setStep] = createSignal<1 | 2>(1);
  const [roots, setRoots] = createSignal<RootDraftRow[]>([]);
  const [customRootInput, setCustomRootInput] = createSignal('');
  const [rows, setRows] = createSignal<ProposalDraftRow[]>([]);
  const [ignoreUnchecked, setIgnoreUnchecked] = createSignal(true);
  const [busy, setBusy] = createSignal(false);
  const [classifying, setClassifying] = createSignal(false);
  const [error, setError] = createSignal('');
  const [aiNotice, setAiNotice] = createSignal('');

  let initializedFromData = false;

  const selectedRoots = createMemo(() =>
    roots()
      .filter((r) => r.selected)
      .map((r) => r.path),
  );

  const includedCount = createMemo(
    () => rows().filter((r) => r.included && r.projectName.trim()).length,
  );
  const uncheckedCount = createMemo(() => rows().filter((r) => !r.included).length);

  const uniqueProjectCount = createMemo(() => {
    const names = new Set<string>();
    for (const r of rows()) {
      const n = r.projectName.trim().toLowerCase();
      if (r.included && n) names.add(n);
    }
    return names.size;
  });

  const allProjectNameSuggestions = createMemo(() => {
    const byLower = new Map<string, string>();
    for (const p of app.fleet.projects()) {
      if (!p.is_default && p.name.trim()) {
        byLower.set(p.name.trim().toLowerCase(), p.name.trim());
      }
    }
    for (const r of rows()) {
      const n = r.projectName.trim();
      if (n && !byLower.has(n.toLowerCase())) {
        byLower.set(n.toLowerCase(), n);
      }
    }
    return Array.from(byLower.values()).sort((a, b) => a.localeCompare(b));
  });

  const rootSummaryLine = createMemo(() => {
    const withRepos = roots().filter((r) => r.repos > 0);
    if (withRepos.length === 0) {
      return 'Confirm where you keep your git repositories so Syre can discover projects across your machines.';
    }
    const top = withRepos
      .slice(0, 2)
      .map((r) => `~/${r.path} (${r.repos} ${r.repos === 1 ? 'repo' : 'repos'})`)
      .join(' and ');
    return `It looks like you keep your projects in ${top}. Confirm, add, or remove folders below.`;
  });

  function hydrateFromDiscovery(data: ProjectDiscoveryResponse): void {
    initializedFromData = true;

    const seenRoots = new Set<string>();
    const draftRoots: RootDraftRow[] = [];
    for (const r of data.workspace_roots) {
      const k = r.path.toLowerCase();
      if (seenRoots.has(k)) continue;
      seenRoots.add(k);
      draftRoots.push({
        path: r.path,
        repos: r.repos,
        selected: Boolean(r.configured) || r.repos > 0,
        custom: false,
      });
    }
    for (const saved of data.saved_workspace_roots) {
      const k = saved.toLowerCase();
      if (seenRoots.has(k)) continue;
      seenRoots.add(k);
      draftRoots.push({
        path: saved,
        repos: 0,
        selected: true,
        custom: true,
      });
    }
    setRoots(draftRoots);

    setRows(
      data.proposals.map((p) => ({
        proposal: p,
        included: true,
        projectName: p.suggested_name || p.key,
        rationale: '',
      })),
    );
  }

  createEffect(
    () => props.initialStep ?? 1,
    (initial) => {
      setStep(initial);
    },
  );

  createEffect(
    () => app.projectDiscovery.data(),
    (data) => {
      if (data && !initializedFromData) {
        hydrateFromDiscovery(data);
      }
    },
  );

  onSettled(() => {
    if (!app.projectDiscovery.data()) {
      void app.projectDiscovery.refresh();
    }
  });

  function toggleRoot(path: string, selected: boolean): void {
    setRoots((list) => list.map((r) => (r.path === path ? { ...r, selected } : r)));
  }

  function removeRoot(path: string): void {
    setRoots((list) => list.filter((r) => r.path !== path));
  }

  function addCustomRoot(event: SubmitEvent): void {
    event.preventDefault();
    let clean = customRootInput().trim().replace(/\\/g, '/');
    if (clean.startsWith('~/')) clean = clean.slice(2);
    clean = clean.replace(/^\/+|\/+$/g, '');
    if (!clean) return;
    const lower = clean.toLowerCase();
    const existing = roots().find((r) => r.path.toLowerCase() === lower);
    if (existing) {
      toggleRoot(existing.path, true);
    } else {
      setRoots((list) => [...list, { path: clean, repos: 0, selected: true, custom: true }]);
    }
    setCustomRootInput('');
  }

  function setRowIncluded(idx: number, included: boolean): void {
    setRows((list) => list.map((r, i) => (i === idx ? { ...r, included } : r)));
  }

  function setRowProjectName(idx: number, projectName: string): void {
    setRows((list) => list.map((r, i) => (i === idx ? { ...r, projectName } : r)));
  }

  function mergedCountFor(projectName: string): number {
    const key = projectName.trim().toLowerCase();
    if (!key) return 0;
    let count = 0;
    for (const r of rows()) {
      if (r.included && r.projectName.trim().toLowerCase() === key) count++;
    }
    return count;
  }

  async function smartGroupWithAI(): Promise<void> {
    if (classifying() || rows().length === 0) return;
    setClassifying(true);
    setError('');
    setAiNotice('');
    try {
      const proposals = rows().map((r) => r.proposal);
      const res = await app.projectDiscovery.classify(proposals);
      if (res.mode === 'ai' && res.groups.length > 0) {
        const assignment = new Map<string, { projectName: string; rationale: string }>();
        for (const g of res.groups) {
          for (const repo of g.repos) {
            assignment.set(repo.key, {
              projectName: g.project_name,
              rationale: g.rationale || '',
            });
          }
        }
        setRows((list) =>
          list.map((row) => {
            const match = assignment.get(row.proposal.key);
            if (!match) return row;
            return {
              ...row,
              projectName: match.projectName,
              rationale: match.rationale,
            };
          }),
        );
        const modelInfo = [res.model, res.effort].filter(Boolean).join(' · ');
        setAiNotice(
          modelInfo
            ? `Grouped by AI (${modelInfo}). Review the proposed names and groupings before confirming.`
            : 'Grouped by AI. Review the proposed names and groupings before confirming.',
        );
      } else {
        setAiNotice(
          res.fallback_reason
            ? `AI grouping unavailable (${res.fallback_reason}) — keeping deterministic names.`
            : 'AI grouping unavailable — keeping deterministic names.',
        );
      }
    } catch (e) {
      setAiNotice(
        `AI grouping failed (${errorText(e, 'unavailable')}) — keeping deterministic names.`,
      );
    } finally {
      setClassifying(false);
    }
  }

  async function confirm(): Promise<void> {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      const items: DiscoveryApplyItem[] = [];
      const ignore: DiscoveryIgnoreItem[] = [];
      const existingByLower = new Map(
        app.fleet.projects().map((p) => [p.name.trim().toLowerCase(), p]),
      );

      for (const row of rows()) {
        if (row.included) {
          const pName = row.projectName.trim();
          if (!pName || !row.proposal.remote_url) continue;
          const existing = existingByLower.get(pName.toLowerCase());
          items.push({
            project_id: existing?.id,
            project_name: existing ? undefined : pName,
            repo_name: row.proposal.suggested_name,
            remote_url: row.proposal.remote_url,
            default_branch: row.proposal.default_branch,
            path: row.proposal.paths[0],
          });
        } else if (ignoreUnchecked()) {
          ignore.push({
            key: row.proposal.key,
            remote_url: row.proposal.remote_url,
            path: row.proposal.paths[0],
          });
        }
      }

      await app.projectDiscovery.apply({
        workspace_roots: selectedRoots(),
        items,
        ignore,
      });
      app.projectDiscovery.closeWizard(false);
      props.onClose?.();
    } catch (e) {
      setError(errorText(e, 'Failed to save discovered projects'));
    } finally {
      setBusy(false);
    }
  }

  function cancel(): void {
    app.projectDiscovery.closeWizard(true);
    props.onClose?.();
  }

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) cancel();
      }}
      labelledBy="sy-onboarding-title"
      panelClass="w-full max-w-2xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto"
    >
      <div data-dialog-header="" class="flex items-start gap-3 mb-4">
        <div class="flex-1">
          <div class="fs-11 font-medium text-[var(--sy-text-muted)] uppercase tracking-wide">
            Step {step()} of 2
          </div>
          <h2 id="sy-onboarding-title" class="m-0 mt-0.5 fs-15 font-semibold">
            {step() === 1 ? 'Confirm workspace folders' : 'Review discovered projects'}
          </h2>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
            {step() === 1
              ? rootSummaryLine()
              : 'Rename or merge repositories into the same project, or uncheck any you want Syre to ignore. Nothing is saved until you confirm.'}
          </p>
        </div>
        <button type="button" class="sy-icon-btn" aria-label="Close" onClick={cancel}>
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

      <Show
        when={step() === 1}
        fallback={
          <div class="flex flex-col gap-3" data-testid="onboarding-step-2">
            <div class="flex flex-wrap items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2">
              <span class="fs-12 text-[var(--sy-text-secondary)] flex-1">
                {includedCount()} of {rows().length} {rows().length === 1 ? 'repo' : 'repos'}{' '}
                selected → <strong>{uniqueProjectCount()}</strong>{' '}
                {uniqueProjectCount() === 1 ? 'project' : 'projects'}
              </span>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="smart-group-ai"
                disabled={classifying() || rows().length === 0 || busy()}
                onClick={() => void smartGroupWithAI()}
              >
                {classifying() ? 'Grouping…' : '✦ Smart-group with AI'}
              </button>
            </div>

            <Show when={aiNotice()}>
              {(notice) => (
                <div
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3 py-2 fs-11.5 text-[var(--sy-text-secondary)]"
                  data-testid="ai-classify-notice"
                  role="status"
                >
                  {notice()}
                </div>
              )}
            </Show>

            <datalist id="sy-onboarding-project-names">
              <For each={allProjectNameSuggestions()}>
                {(suggestion) => <option value={suggestion} />}
              </For>
            </datalist>

            <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="proposals-list">
              <For
                each={rows()}
                keyed={(r) => r.proposal.key}
                fallback={
                  <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
                    All discovered repositories are already registered or ignored.
                  </li>
                }
              >
                {(row, idx) => (
                  <li
                    class={[
                      'rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-2.5 flex flex-col gap-1.5',
                      { 'opacity-55': !row().included },
                    ]}
                    data-proposal-key={row().proposal.key}
                  >
                    <div class="flex flex-wrap items-center gap-2">
                      <input
                        type="checkbox"
                        class="accent-[var(--sy-accent)]"
                        checked={row().included}
                        aria-label={`Include ${row().proposal.suggested_name}`}
                        onChange={(e) => setRowIncluded(idx(), e.currentTarget.checked)}
                      />
                      <label class="sy-sr-only" for={`sy-prop-name-${idx()}`}>
                        Project name
                      </label>
                      <input
                        id={`sy-prop-name-${idx()}`}
                        type="text"
                        list="sy-onboarding-project-names"
                        class="sy-field sy-field-sm flex-1 min-w-[160px]"
                        placeholder="Project name"
                        disabled={!row().included}
                        value={row().projectName}
                        onInput={(e) => setRowProjectName(idx(), e.currentTarget.value)}
                      />
                      <Show when={row().included && mergedCountFor(row().projectName) > 1}>
                        <span
                          class="rounded px-1.5 py-0.5 fs-10.5 bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]"
                          data-testid="merged-project-badge"
                        >
                          Merged · {mergedCountFor(row().projectName)} repos
                        </span>
                      </Show>
                    </div>
                    <div class="pl-6 flex flex-col gap-0.5">
                      <div class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate">
                        {row().proposal.remote_url || row().proposal.paths[0]}
                      </div>
                      <Show when={row().proposal.summary}>
                        {(s) => (
                          <div class="fs-11.5 text-[var(--sy-text-secondary)] truncate">{s()}</div>
                        )}
                      </Show>
                      <Show when={row().rationale}>
                        {(rat) => (
                          <div class="fs-11 text-[var(--sy-text-muted)]" data-testid="ai-rationale">
                            ✦ {rat()}
                          </div>
                        )}
                      </Show>
                    </div>
                  </li>
                )}
              </For>
            </ul>

            <Show when={uncheckedCount() > 0}>
              <label class="inline-flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
                <input
                  type="checkbox"
                  class="accent-[var(--sy-accent)]"
                  checked={ignoreUnchecked()}
                  onChange={(e) => setIgnoreUnchecked(e.currentTarget.checked)}
                />
                Remember {uncheckedCount()} unchecked {uncheckedCount() === 1 ? 'repo' : 'repos'}{' '}
                as ignored (don&apos;t suggest again)
              </label>
            </Show>

            <div class="mt-2 flex items-center gap-2">
              <button type="button" class="sy-btn sy-btn-sm" onClick={() => setStep(1)}>
                Back
              </button>
              <span class="flex-1" />
              <button type="button" class="sy-btn sy-btn-sm" onClick={cancel}>
                Cancel
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-primary"
                data-testid="confirm-onboarding"
                disabled={
                  busy() ||
                  (includedCount() === 0 &&
                    !(ignoreUnchecked() && uncheckedCount() > 0) &&
                    selectedRoots().length === 0)
                }
                onClick={() => void confirm()}
              >
                {busy()
                  ? 'Saving…'
                  : includedCount() > 0
                    ? `Confirm & create (${uniqueProjectCount()})`
                    : 'Save choices'}
              </button>
            </div>
          </div>
        }
      >
        <div class="flex flex-col gap-3" data-testid="onboarding-step-1">
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="workspace-roots-list">
            <For
              each={roots()}
              keyed={(r) => r.path}
              fallback={
                <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2.5 fs-12 text-[var(--sy-text-muted)]">
                  No common workspace folders detected yet. Add a folder below (for example{' '}
                  <code class="font-mono-ide">~/src</code>).
                </li>
              }
            >
              {(r) => (
                <li class="flex items-center gap-2.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2">
                  <input
                    type="checkbox"
                    class="accent-[var(--sy-accent)]"
                    checked={r().selected}
                    aria-label={`Use workspace folder ~/${r().path}`}
                    onChange={(e) => toggleRoot(r().path, e.currentTarget.checked)}
                  />
                  <span class="font-mono-ide fs-12.5 flex-1 truncate">~/{r().path}</span>
                  <Show
                    when={!r().custom}
                    fallback={
                      <>
                        <span class="fs-11 text-[var(--sy-text-muted)]">custom</span>
                        <button
                          type="button"
                          class="sy-icon-btn sy-icon-btn-sm"
                          aria-label={`Remove workspace folder ${r().path}`}
                          onClick={() => removeRoot(r().path)}
                        >
                          <Icon name="close" size={12} />
                        </button>
                      </>
                    }
                  >
                    <span class="fs-11 text-[var(--sy-text-muted)]">
                      {r().repos} {r().repos === 1 ? 'repo' : 'repos'}
                    </span>
                  </Show>
                </li>
              )}
            </For>
          </ul>

          <form class="flex items-center gap-2" onSubmit={addCustomRoot}>
            <label class="sy-sr-only" for="sy-custom-root">
              Add workspace folder
            </label>
            <input
              id="sy-custom-root"
              name="customRoot"
              class="sy-field sy-field-sm font-mono-ide flex-1"
              placeholder="~/code or Documents/GitHub"
              value={customRootInput()}
              onInput={(e) => setCustomRootInput(e.currentTarget.value)}
            />
            <button
              type="submit"
              class="sy-btn sy-btn-sm sy-btn-soft"
              disabled={!customRootInput().trim()}
              data-testid="add-workspace-root"
            >
              <Icon name="plus" size={12} />
              Add folder
            </button>
          </form>

          <div class="mt-2 flex items-center justify-end gap-2">
            <button type="button" class="sy-btn sy-btn-sm" onClick={cancel}>
              Skip for now
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-primary"
              data-testid="onboarding-next"
              onClick={() => setStep(2)}
            >
              Next: Review projects ({rows().length})
            </button>
          </div>
        </div>
      </Show>
    </ModalDialog>
  );
}

export default ProjectOnboardingModal;
