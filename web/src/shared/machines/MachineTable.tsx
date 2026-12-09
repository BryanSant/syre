import { For, Show, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Worker } from '../../core/models/syre.models';
import { LabelChips } from './LabelChips';
import {
  type MachineSortColumn,
  cpuLiveText,
  cpuText,
  diskText,
  machineMatches,
  machineSortKey,
  osText,
  ramText,
} from './machine-specs';
import { errorText } from '../error-text';

interface Column {
  id: MachineSortColumn;
  label: string;
  /** Tailwind visibility: narrow screens keep the machine and its one-line spec. */
  cls: string;
}

const COLUMNS: readonly Column[] = [
  { id: 'name', label: 'Machine', cls: '' },
  { id: 'os', label: 'OS', cls: 'hidden lg:table-cell' },
  { id: 'cpu', label: 'CPU', cls: 'hidden md:table-cell' },
  { id: 'ram', label: 'RAM', cls: 'hidden md:table-cell' },
  { id: 'disk', label: 'Disk', cls: 'hidden lg:table-cell' },
  { id: 'load', label: 'Load', cls: 'hidden sm:table-cell' },
  { id: 'tasks', label: 'Tasks', cls: 'hidden sm:table-cell' },
];

export interface MachineTableProps {
  selectable?: boolean;
  /** Selected machine IDs (select mode). */
  selection?: ReadonlySet<string>;
  onSelectionChange?: (next: ReadonlySet<string>) => void;
  /** Browse mode edits labels inline. Default: true. */
  editableLabels?: boolean;
  onOpen?: (worker: Worker) => void;
  class?: string;
}

/**
 * Every machine with its specs side by side: one component for the Machines dialog's
 * browse mode (click a row for details, edit labels inline) and select mode
 * (`selectable`: checkboxes, Select all / Select none over the filtered rows).
 */
export function MachineTable(props: MachineTableProps) {
  const app = useApp();
  const fleet = app.fleet;

  const [query, setQuery] = createSignal('');
  const [sortCol, setSortCol] = createSignal<MachineSortColumn>('status');
  const [sortAsc, setSortAsc] = createSignal(true);
  const [busy, setBusy] = createSignal('');
  const [error, setError] = createSignal('');

  const selection = createMemo<ReadonlySet<string>>(() => props.selection ?? new Set());
  const editableLabels = createMemo(() => props.editableLabels ?? true);

  const rows = createMemo(() => {
    const q = query();
    const col = sortCol();
    const dir = sortAsc() ? 1 : -1;
    const key = machineSortKey[col];
    return fleet
      .workers()
      .filter((w) => machineMatches(w, w.labels ?? [], q))
      .sort((a, b) => {
        const ka = key(a);
        const kb = key(b);
        const c =
          typeof ka === 'number' && typeof kb === 'number'
            ? ka - kb
            : String(ka).localeCompare(String(kb));
        return c * dir || a.name.localeCompare(b.name);
      });
  });

  const sortBy = (col: MachineSortColumn) => {
    if (sortCol() === col) {
      setSortAsc((v) => !v);
    } else {
      setSortCol(col);
      setSortAsc(col === 'name' || col === 'os' || col === 'status');
    }
  };

  const toggle = (id: string) => {
    const next = new Set(selection());
    if (next.has(id)) next.delete(id);
    else next.add(id);
    props.onSelectionChange?.(next);
  };

  const rowClick = (w: Worker) => {
    if (props.selectable) toggle(w.id);
    else props.onOpen?.(w);
  };

  const selectAll = () => {
    const next = new Set(selection());
    for (const w of rows()) next.add(w.id);
    props.onSelectionChange?.(next);
  };

  const selectNone = () => {
    const shown = new Set(rows().map((w) => w.id));
    props.onSelectionChange?.(new Set([...selection()].filter((id) => !shown.has(id))));
  };

  const loadLabel = (w: Worker): string => {
    if (w.status !== 'online') return 'offline';
    const cpu = w.metrics ? Math.round(w.metrics.cpu_percent) : null;
    const load = fleet.loadByWorker()[w.id];
    if (load) return `${Math.round(load.score * 100)}%`;
    return cpu == null ? '—' : `${cpu}%`;
  };

  const loadColor = (w: Worker): string => {
    const load = fleet.loadByWorker()[w.id];
    if (w.status !== 'online' || !load) return 'var(--sy-text-muted)';
    return load.score > 0.75
      ? 'var(--sy-red)'
      : load.score >= 0.4
        ? 'var(--sy-amber)'
        : 'var(--sy-text-secondary)';
  };

  const runLabelMutation = async (id: string, fn: () => Promise<void>) => {
    setBusy(id);
    setError('');
    try {
      await fn();
    } catch (err) {
      setError(errorText(err, 'Could not change the label'));
    } finally {
      setBusy('');
    }
  };

  return (
    <div class={['flex flex-col gap-2 min-h-0', props.class]}>
      <div class="flex flex-wrap items-center gap-2">
        <input
          type="search"
          class="sy-field sy-field-sm flex-1 min-w-[160px]"
          placeholder="Filter by name, OS or label"
          aria-label="Filter machines"
          data-testid="machine-filter"
          value={query()}
          onInput={(ev) => setQuery(ev.currentTarget.value)}
        />
        <Show when={props.selectable}>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="select-all"
            disabled={rows().length === 0}
            onClick={selectAll}
          >
            Select all
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="select-none"
            disabled={selection().size === 0}
            onClick={selectNone}
          >
            Select none
          </button>
          <span
            class="fs-11.5 text-[var(--sy-text-muted)]"
            data-testid="selected-count"
            aria-live="polite"
          >
            {selection().size} selected
          </span>
        </Show>
      </div>

      <div class="overflow-auto rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] min-h-0">
        <table class="w-full text-left fs-12 border-collapse" data-testid="machine-table">
          <thead class="sticky top-0 bg-[var(--sy-surface-2)] z-[1]">
            <tr class="fs-10.5 uppercase tracking-wider text-[var(--sy-text-muted)]">
              <Show when={props.selectable}>
                <th class="w-8 px-2 py-1.5" scope="col">
                  <span class="sy-sr-only">Selected</span>
                </th>
              </Show>
              <For each={COLUMNS}>
                {(c) => (
                  <th
                    scope="col"
                    class={['px-2 py-1.5 font-medium', c.cls]}
                    aria-sort={
                      sortCol() === c.id ? (sortAsc() ? 'ascending' : 'descending') : undefined
                    }
                  >
                    <button
                      type="button"
                      class="inline-flex items-center gap-1 uppercase tracking-wider hover:text-[var(--sy-text)] cursor-pointer"
                      data-testid={`sort-${c.id}`}
                      onClick={() => sortBy(c.id)}
                    >
                      {c.label}
                      <Show when={sortCol() === c.id}>
                        <span aria-hidden="true">{sortAsc() ? '↑' : '↓'}</span>
                      </Show>
                    </button>
                  </th>
                )}
              </For>
            </tr>
          </thead>
          <tbody>
            <Show
              when={rows().length > 0}
              fallback={
                <tr>
                  <td
                    colspan={COLUMNS.length + (props.selectable ? 1 : 0)}
                    class="px-3 py-4 text-center text-[var(--sy-text-muted)]"
                    data-testid="machine-table-empty"
                  >
                    {fleet.workers().length ? 'No machine matches the filter.' : 'No machines yet.'}
                  </td>
                </tr>
              }
            >
              <For each={rows()} keyed={(w) => w.id}>
                {(w) => (
                  // A click anywhere on the row is a pointer shortcut for the row's own control,
                  // which is the keyboard path: the checkbox when selecting, else the name button.
                  // The row shows where focus is inside it.
                  <tr
                    class={[
                      'border-t border-[var(--sy-hairline)] align-top hover:bg-white/[0.03] focus-within:bg-white/[0.03] cursor-pointer',
                      { 'bg-[var(--sy-blue-soft)]': !!props.selectable && selection().has(w().id) },
                    ]}
                    data-machine-row={w().sid || w().id}
                    onClick={() => rowClick(w())}
                  >
                    <Show when={props.selectable}>
                      <td class="px-2 py-2">
                        <input
                          type="checkbox"
                          class="accent-[var(--sy-blue)] cursor-pointer"
                          aria-label={`Select ${w().name}`}
                          data-testid={`select-${w().sid || w().id}`}
                          checked={selection().has(w().id)}
                          onClick={(ev) => ev.stopPropagation()}
                          onChange={() => toggle(w().id)}
                        />
                      </td>
                    </Show>
                    <td class="px-2 py-2 min-w-[180px]">
                      <div class="flex items-start gap-2 min-w-0">
                        <span
                          class={[
                            'mt-[5px] h-1.5 w-1.5 rounded-full shrink-0',
                            {
                              'bg-[var(--sy-green)]': w().status === 'online',
                              'bg-[var(--sy-text-muted)]': w().status !== 'online',
                            },
                          ]}
                          role="img"
                          aria-label={w().status === 'online' ? 'Online' : 'Offline'}
                        />
                        <div class="min-w-0 flex flex-col gap-1">
                          <Show
                            when={props.selectable}
                            fallback={
                              <button
                                type="button"
                                class="font-medium text-left text-[var(--sy-text)] truncate hover:underline sy-focusable rounded-sm cursor-pointer"
                                data-testid={`open-machine-${w().sid || w().id}`}
                                onClick={(ev) => {
                                  ev.stopPropagation();
                                  props.onOpen?.(w());
                                }}
                              >
                                {w().name}
                              </button>
                            }
                          >
                            <span class="font-medium text-[var(--sy-text)] truncate">{w().name}</span>
                          </Show>
                          <span class="fs-11 text-[var(--sy-text-muted)] lg:hidden truncate">
                            {osText(w())}
                          </span>
                          <div onClick={(ev) => ev.stopPropagation()}>
                            <LabelChips
                              labels={w().labels ?? []}
                              editable={editableLabels() && !props.selectable}
                              suggestions={fleet.allLabels()}
                              busy={busy() === w().id}
                              onAdd={(label) => {
                                const id = w().id;
                                void runLabelMutation(id, () => fleet.addLabel(id, label));
                              }}
                              onRemove={(label) => {
                                const id = w().id;
                                void runLabelMutation(id, () => fleet.removeLabel(id, label));
                              }}
                            />
                          </div>
                        </div>
                      </div>
                    </td>
                    <td class="px-2 py-2 text-[var(--sy-text-secondary)] hidden lg:table-cell">
                      {osText(w()) || '—'}
                    </td>
                    <td class="px-2 py-2 text-[var(--sy-text-secondary)] hidden md:table-cell">
                      <div class="truncate max-w-[200px]">{cpuText(w()) || '—'}</div>
                      <Show when={cpuLiveText(w())}>
                        {(live) => (
                          <div class="fs-11 text-[var(--sy-text-muted)]">{live()} in use</div>
                        )}
                      </Show>
                    </td>
                    <td class="px-2 py-2 text-[var(--sy-text-secondary)] font-mono-ide fs-11 hidden md:table-cell whitespace-nowrap">
                      {ramText(w()) || '—'}
                    </td>
                    <td class="px-2 py-2 text-[var(--sy-text-secondary)] font-mono-ide fs-11 hidden lg:table-cell whitespace-nowrap">
                      {diskText(w()) || '—'}
                    </td>
                    <td
                      class="px-2 py-2 hidden sm:table-cell whitespace-nowrap"
                      style={{ color: loadColor(w()) }}
                    >
                      {loadLabel(w())}
                    </td>
                    <td class="px-2 py-2 text-[var(--sy-text-secondary)] hidden sm:table-cell">
                      {w().active_tasks ?? 0}
                    </td>
                  </tr>
                )}
              </For>
            </Show>
          </tbody>
        </table>
      </div>

      <Show when={error()}>
        {(msg) => (
          <p role="alert" class="m-0 fs-11.5 text-[var(--sy-red)]">
            {msg()}
          </p>
        )}
      </Show>
    </div>
  );
}

export default MachineTable;
