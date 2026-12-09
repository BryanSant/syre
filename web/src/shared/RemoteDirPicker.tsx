import { For, Match, Show, Switch, createEffect, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { FSEntry } from '../core/models/syre.models';
import { Icon } from './Icon';
import { Tooltip } from './Tooltip';
import { errorText } from './error-text';

let nextPickerId = 0;

export interface RemoteDirPickerProps {
  workerId?: string;
  placeholder?: string;
  inputName?: string;
  /** id for the text input, so a parent `<label for>` can name it. */
  inputId?: string;
  /** Controlled directory path value. */
  value: string;
  /** Called whenever the user types or selects a directory path. */
  onValueChange: (next: string) => void;
  class?: string;
}

/**
 * Type-ahead remote directory combobox paired with an inline remote folder browser.
 */
export function RemoteDirPicker(props: RemoteDirPickerProps) {
  const app = useApp();
  const listboxId = `sy-dir-suggest-${nextPickerId++}`;

  const [suggestions, setSuggestions] = createSignal<FSEntry[]>([]);
  const [suggestionsOpen, setSuggestionsOpen] = createSignal(false);
  const [loadingSuggestions, setLoadingSuggestions] = createSignal(false);
  const [activeIdx, setActiveIdx] = createSignal(0);

  const [browseOpen, setBrowseOpen] = createSignal(false);
  const [browseCurrentDir, setBrowseCurrentDir] = createSignal('');
  const [browseParent, setBrowseParent] = createSignal('');
  const [browseEntries, setBrowseEntries] = createSignal<FSEntry[]>([]);
  const [loadingBrowse, setLoadingBrowse] = createSignal(false);
  const [browseError, setBrowseError] = createSignal('');

  let debounceTimer: ReturnType<typeof setTimeout> | null = null;
  let blurTimer: ReturnType<typeof setTimeout> | null = null;
  let suggestSeq = 0;
  let browseSeq = 0;
  let lastWorkerId: string | undefined;

  const fetchSuggestions = async (rawPath: string) => {
    const seq = ++suggestSeq;
    setLoadingSuggestions(true);
    try {
      const res = await app.api.listRemoteFS({
        workerId: props.workerId || undefined,
        path: rawPath.trim() || '~',
        dirsOnly: true,
      });
      if (seq !== suggestSeq) return;
      if (res.error) {
        setSuggestions([]);
      } else {
        setSuggestions((res.entries ?? []).slice(0, 12));
        setActiveIdx(0);
      }
    } catch {
      if (seq === suggestSeq) {
        setSuggestions([]);
      }
    } finally {
      if (seq === suggestSeq) {
        setLoadingSuggestions(false);
      }
    }
  };

  const scheduleSuggestions = (rawPath: string) => {
    if (debounceTimer !== null) clearTimeout(debounceTimer);
    debounceTimer = setTimeout(() => {
      debounceTimer = null;
      void fetchSuggestions(rawPath);
    }, 150);
  };

  const loadBrowse = async (path: string, workerId: string) => {
    const seq = ++browseSeq;
    setLoadingBrowse(true);
    setBrowseError('');
    try {
      const res = await app.api.listRemoteFS({
        workerId: workerId || undefined,
        path: path || '~',
        dirsOnly: true,
      });
      if (seq !== browseSeq) return;
      if (res.error) {
        setBrowseError(res.error);
        setBrowseEntries([]);
      } else {
        setBrowseCurrentDir(res.current_dir || path);
        setBrowseParent(res.parent_dir || '');
        setBrowseEntries(res.entries ?? []);
      }
    } catch (err) {
      if (seq !== browseSeq) return;
      setBrowseError(errorText(err, 'Unable to browse remote host'));
      setBrowseEntries([]);
    } finally {
      if (seq === browseSeq) setLoadingBrowse(false);
    }
  };

  // Re-fetch browse view only when the target machine changes while the browser is open.
  createEffect(
    () => props.workerId ?? '',
    (wid) => {
      const changed = lastWorkerId !== undefined && lastWorkerId !== wid;
      lastWorkerId = wid;
      if (!changed) return;
      suggestSeq++;
      setLoadingSuggestions(false);
      if (browseOpen()) {
        void loadBrowse(props.value || '~', wid);
      }
    },
  );

  onSettled(() => () => {
    if (debounceTimer !== null) {
      clearTimeout(debounceTimer);
      debounceTimer = null;
    }
    if (blurTimer !== null) {
      clearTimeout(blurTimer);
      blurTimer = null;
    }
  });

  const onInputChange = (next: string) => {
    props.onValueChange(next);
    setSuggestionsOpen(true);
    scheduleSuggestions(next);
  };

  const onFocus = () => {
    if (blurTimer !== null) {
      clearTimeout(blurTimer);
      blurTimer = null;
    }
    if (!browseOpen()) {
      setSuggestionsOpen(true);
      scheduleSuggestions(props.value || '~');
    }
  };

  const onBlur = () => {
    blurTimer = setTimeout(() => {
      blurTimer = null;
      setSuggestionsOpen(false);
    }, 150);
  };

  const pickSuggestion = (entry: FSEntry) => {
    props.onValueChange(entry.path);
    setSuggestionsOpen(false);
  };

  const onKeydown = (ev: KeyboardEvent) => {
    const list = suggestions();
    if (!suggestionsOpen() || list.length === 0) return;

    if (ev.key === 'ArrowDown') {
      ev.preventDefault();
      setActiveIdx((i) => (i + 1) % list.length);
    } else if (ev.key === 'ArrowUp') {
      ev.preventDefault();
      setActiveIdx((i) => (i - 1 + list.length) % list.length);
    } else if (ev.key === 'Tab') {
      ev.preventDefault();
      const target = list[activeIdx()] ?? list[0];
      if (target) {
        const nextPath = target.path.endsWith('/') ? target.path : `${target.path}/`;
        props.onValueChange(nextPath);
        scheduleSuggestions(nextPath);
      }
    } else if (ev.key === 'Enter') {
      const target = list[activeIdx()];
      if (target && target.path !== props.value) {
        ev.preventDefault();
        pickSuggestion(target);
      }
    } else if (ev.key === 'Escape') {
      ev.preventDefault();
      ev.stopPropagation();
      setSuggestionsOpen(false);
    }
  };

  const toggleBrowse = () => {
    const next = !browseOpen();
    setBrowseOpen(next);
    if (next) {
      setSuggestionsOpen(false);
      void loadBrowse(props.value.trim() || '~', props.workerId ?? '');
    }
  };

  const navigateBrowse = (path: string) => {
    props.onValueChange(path);
    void loadBrowse(path, props.workerId ?? '');
  };

  const selectCurrentBrowseDir = () => {
    const cur = browseCurrentDir();
    if (cur) props.onValueChange(cur);
    setBrowseOpen(false);
  };

  const selectAndClose = (path: string) => {
    props.onValueChange(path);
    setBrowseOpen(false);
  };

  return (
    <div class={['relative', props.class]}>
      <div class="flex items-center gap-1.5">
        <div class="relative flex-1 min-w-0">
          <input
            type="text"
            name={props.inputName ?? 'remoteDir'}
            id={props.inputId || undefined}
            aria-label={props.inputId ? undefined : 'Directory path'}
            role="combobox"
            aria-autocomplete="list"
            aria-expanded={suggestionsOpen() && !browseOpen() && suggestions().length > 0 ? 'true' : 'false'}
            aria-controls={listboxId}
            aria-activedescendant={
              suggestionsOpen() && suggestions().length > 0 ? `${listboxId}-${activeIdx()}` : undefined
            }
            value={props.value}
            onInput={(ev) => onInputChange(ev.currentTarget.value)}
            onFocus={onFocus}
            onBlur={onBlur}
            onKeyDown={onKeydown}
            placeholder={props.placeholder ?? '~ or /path/to/repo'}
            autocomplete="off"
            spellcheck="false"
            class="w-full rounded-md border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-2.5 py-2 font-mono-ide fs-12 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] focus:bg-[var(--sy-field-bg-focus)] focus:outline-none"
          />
        </div>

        <Tooltip text="Browse remote machine folders">
          <button
            type="button"
            onClick={toggleBrowse}
            class={[
              'sy-btn shrink-0',
              {
                'bg-[var(--sy-raised-strong)] text-[var(--sy-text)]': browseOpen(),
              },
            ]}
          >
            <Icon name="folder" size={13} />
            <span>Browse</span>
          </button>
        </Tooltip>
      </div>

      {/* Type-ahead Suggestions Dropdown */}
      <Show when={suggestionsOpen() && !browseOpen() && (suggestions().length > 0 || loadingSuggestions())}>
        <div
          class="absolute left-0 right-0 top-full mt-1 z-30 rounded-lg bg-[var(--sy-surface-1)] shadow-lg overflow-hidden"
          onMouseDown={(ev) => ev.preventDefault()}
        >
          <Show
            when={!(loadingSuggestions() && suggestions().length === 0)}
            fallback={<div class="px-3 py-2 fs-11 text-[var(--sy-text-muted)]">Searching remote host...</div>}
          >
            <div class="max-h-48 overflow-y-auto py-1" role="listbox" id={listboxId} aria-label="Matching folders">
              <For each={suggestions()}>
                {(entry, i) => (
                  <button
                    type="button"
                    role="option"
                    tabindex={-1}
                    id={`${listboxId}-${i()}`}
                    aria-selected={activeIdx() === i() ? 'true' : 'false'}
                    onMouseEnter={() => setActiveIdx(i())}
                    onClick={() => pickSuggestion(entry)}
                    class={[
                      'w-full flex items-center justify-between gap-2 px-2.5 py-1.5 text-left fs-12 transition cursor-pointer',
                      {
                        'bg-[#272a33] text-[var(--sy-text)]': activeIdx() === i(),
                        'text-[var(--sy-text-secondary)]': activeIdx() !== i(),
                      },
                    ]}
                  >
                    <div class="flex items-center gap-2 min-w-0">
                      <Icon
                        name={entry.is_git_repo ? 'git-branch' : 'folder'}
                        size={12}
                        class={entry.is_git_repo ? 'text-[var(--sy-green)]' : 'text-[var(--sy-text-muted)]'}
                      />
                      <span class="font-mono-ide truncate">{entry.path}</span>
                    </div>
                    <Show when={entry.is_git_repo}>
                      <span class="rounded bg-[var(--sy-green-soft)] px-1.5 py-0.5 fs-9 font-mono-ide text-[var(--sy-green)] shrink-0">
                        git
                      </span>
                    </Show>
                  </button>
                )}
              </For>
            </div>
          </Show>
        </div>
      </Show>

      {/* Inline Remote Host Folder Browser */}
      <Show when={browseOpen()}>
        <div class="mt-2 rounded-lg bg-[#131418] overflow-hidden">
          <div class="flex items-center justify-between gap-2 px-2.5 py-1.5 border-b border-[var(--sy-border-subtle)] bg-[#17181d]">
            <div class="flex items-center gap-1.5 min-w-0">
              <Show when={browseParent()}>
                {(parent) => (
                  <Tooltip text="Parent directory">
                    <button
                      type="button"
                      onClick={() => navigateBrowse(parent())}
                      aria-label="Parent directory"
                      class="sy-btn sy-btn-sm sy-btn-soft font-mono-ide shrink-0"
                    >
                      ..
                    </button>
                  </Tooltip>
                )}
              </Show>
              <Tooltip text={browseCurrentDir()}>
                <span class="font-mono-ide fs-11 text-[var(--sy-text-secondary)] truncate">
                  {browseCurrentDir() || props.value || '~'}
                </span>
              </Tooltip>
            </div>
            <div class="flex items-center gap-1.5 shrink-0">
              <button
                type="button"
                onClick={selectCurrentBrowseDir}
                class="rounded bg-[#262933] hover:bg-[#313542] px-2 py-0.5 fs-10 font-medium text-[var(--sy-text)] transition cursor-pointer"
              >
                Use folder
              </button>
              <button
                type="button"
                onClick={() => setBrowseOpen(false)}
                aria-label="Close folder browser"
                class="sy-icon-btn sy-icon-btn-sm"
              >
                <Icon name="close" size={13} />
              </button>
            </div>
          </div>

          <Switch
            fallback={
              <div class="max-h-44 overflow-y-auto py-1">
                <For each={browseEntries()}>
                  {(entry) => (
                    <div class="group flex items-center justify-between gap-2 px-2.5 py-1 hover:bg-[#1e2027] transition">
                      <button
                        type="button"
                        onClick={() => navigateBrowse(entry.path)}
                        class="flex items-center gap-2 min-w-0 flex-1 text-left cursor-pointer"
                      >
                        <Icon
                          name={entry.is_git_repo ? 'git-branch' : 'folder'}
                          size={12}
                          class={entry.is_git_repo ? 'text-[var(--sy-green)]' : 'text-[var(--sy-text-muted)]'}
                        />
                        <span class="font-mono-ide fs-11 text-[var(--sy-text)] group-hover:text-[#f4f4f5] truncate">
                          {entry.name}
                        </span>
                        <Show when={entry.is_git_repo}>
                          <span class="rounded bg-[var(--sy-green-soft)] px-1 py-0.5 fs-9 font-mono-ide text-[var(--sy-green)] shrink-0">
                            git
                          </span>
                        </Show>
                      </button>
                      <button
                        type="button"
                        onClick={() => selectAndClose(entry.path)}
                        class="sy-btn sy-btn-sm sy-btn-soft opacity-0 group-hover:opacity-100 shrink-0"
                      >
                        Select
                      </button>
                    </div>
                  )}
                </For>
              </div>
            }
          >
            <Match when={browseError()}>
              {(err) => <div class="px-3 py-2.5 fs-11 text-[var(--sy-red)]">{err()}</div>}
            </Match>
            <Match when={loadingBrowse()}>
              <div class="px-3 py-3 fs-11 text-[var(--sy-text-muted)]">Listing remote directories...</div>
            </Match>
            <Match when={browseEntries().length === 0}>
              <div class="px-3 py-3 fs-11 text-[var(--sy-text-muted)]">No subdirectories here.</div>
            </Match>
          </Switch>
        </div>
      </Show>
    </div>
  );
}

export default RemoteDirPicker;
