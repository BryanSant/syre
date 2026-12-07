import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import {
  type WorkspaceFolders,
  coverageText,
  displayFolder,
  normalizeFolder,
  osSpecificWarning,
} from './workspace-folder';

let nextId = 0;

export interface WorkspaceFolderInputProps {
  /** The committed folder (`"src"`; `""` shows the fleet's effective default). */
  value?: string;
  label?: string;
  onValueChange?: (folder: string) => void;
  class?: string;
}

/**
 * A home-relative folder for every machine: a combobox, not a file browser.
 * Suggestions come from the machines' home surveys with how many have each; paths
 * that leave home are refused; an OS-specific folder asks for confirmation.
 */
export function WorkspaceFolderInput(props: WorkspaceFolderInputProps) {
  const app = useApp();
  const listId = `sy-wsf-${nextId++}`;

  const [folders, setFolders] = createSignal<WorkspaceFolders | null>(null);
  const [draft, setDraft] = createSignal('');
  const [confirmed, setConfirmed] = createSignal(false);

  const parsed = createMemo(() => normalizeFolder(draft()));
  const problem = createMemo(() => parsed().error ?? '');
  const warning = createMemo(() => osSpecificWarning(parsed().path));
  const coverage = createMemo(() => {
    const names = Object.fromEntries(app.fleet.workers().map((w) => [w.id, w.name]));
    return coverageText(parsed().path, folders(), names);
  });

  const effectiveValue = createMemo(() => (props.value ?? '') || folders()?.effective || '');

  // Sync draft when committed value or fleet effective default updates.
  createEffect(
    () => effectiveValue(),
    (v) => {
      setDraft(v ? displayFolder(v) : '');
      setConfirmed(!!v);
    },
  );

  onSettled(() => {
    let active = true;
    void app.api
      .getWorkspaceFolders()
      .then((res) => {
        if (active) setFolders(res);
      })
      .catch(() => {
        // No suggestions; the field still takes a folder.
      });
    return () => {
      active = false;
    };
  });

  const commit = (allowWarning = false) => {
    const p = parsed();
    if (p.error || !p.path) return;
    if (warning() && !confirmed() && !allowWarning) return;
    const current = (props.value ?? '') || folders()?.effective || '';
    if (p.path !== current) props.onValueChange?.(p.path);
  };

  return (
    <div class={['flex flex-col gap-1 min-w-0', props.class]}>
      <input
        type="text"
        class="sy-field sy-field-sm w-full font-mono-ide"
        list={listId}
        aria-label={props.label ?? 'Workspace folder'}
        aria-invalid={problem() ? 'true' : undefined}
        data-testid="workspace-folder-input"
        placeholder="~/src"
        spellcheck="false"
        autocomplete="off"
        value={draft()}
        onInput={(ev) => {
          setDraft(ev.currentTarget.value);
          setConfirmed(false);
        }}
        onKeyDown={(ev) => {
          if (ev.key === 'Enter') {
            ev.preventDefault();
            commit();
          }
        }}
        onBlur={() => commit()}
      />
      <datalist id={listId}>
        <For each={folders()?.suggestions ?? []}>
          {(s) => (
            <option value={displayFolder(s.path)}>
              on {s.count} of {s.total} machines{s.repos ? ` · ${s.repos} repos` : ''}
            </option>
          )}
        </For>
      </datalist>

      <Show
        when={problem()}
        fallback={
          <>
            <Show when={coverage()}>
              {(cov) => (
                <p
                  class="m-0 fs-11.5 text-[var(--sy-text-muted)]"
                  data-testid="workspace-folder-coverage"
                >
                  {cov()}
                </p>
              )}
            </Show>
            <Show when={warning()}>
              {(w) => (
                <div
                  class="flex flex-wrap items-center gap-2 fs-11.5 text-[var(--sy-amber)]"
                  data-testid="workspace-folder-warning"
                >
                  <span>{w()}</span>
                  <Show when={!confirmed()}>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      data-testid="workspace-folder-confirm"
                      onClick={() => {
                        setConfirmed(true);
                        commit(true);
                      }}
                    >
                      Use it anyway
                    </button>
                  </Show>
                </div>
              )}
            </Show>
          </>
        }
      >
        {(err) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert" data-testid="workspace-folder-error">
            {err()}
          </p>
        )}
      </Show>
    </div>
  );
}

export default WorkspaceFolderInput;
