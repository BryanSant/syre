import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../../core/app-context';
import type { Worker } from '../../core/models/syre.models';
import type { MachinesDialogState, MachinesMode } from '../../views/view-ui.store';
import { Icon } from '../Icon';
import { ModalDialog } from '../ModalDialog';
import type { MachineGroup } from './machine-target';
import { MachineTable } from './MachineTable';
import { errorText } from '../error-text';

export type { MachinesDialogState, MachinesMode };

export interface MachinesDialogProps {
  state: MachinesDialogState;
  /** The hub's first run: the add pane says "Add your first machine". */
  firstRun?: boolean;
  /** Closed; `sawAdd` when the add pane was shown (first run is then dismissed). */
  onClosed?: (ev: { sawAdd: boolean }) => void;
  onInspectMachine?: (id: string) => void;
  /** Optional custom Add Machine panel renderer (supplied by the app shell layout). */
  renderAddPanel?: (opts: {
    firstRun: boolean;
    onInspectMachine: (id: string) => void;
  }) => JSX.Element;
}

/**
 * One dialog for the fleet: browse every machine with its specs and labels,
 * select machines (save them as a group, or use them for a chat's scope), or add a machine.
 */
export function MachinesDialog(props: MachinesDialogProps) {
  const app = useApp();
  const fleet = app.fleet;

  const [modeOverride, setModeOverride] = createSignal<MachinesMode | null>(null);
  const [cameFromBrowse, setCameFromBrowse] = createSignal(false);
  const [selection, setSelection] = createSignal<ReadonlySet<string>>(new Set());
  const [editing, setEditing] = createSignal<MachineGroup | null>(null);
  const [naming, setNaming] = createSignal(false);
  const [groupName, setGroupName] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  let sawAdd = false;

  // Sync initial selection and sawAdd when dialog state changes.
  createEffect(
    () => props.state,
    (st) => {
      setModeOverride(null);
      setCameFromBrowse(false);
      setEditing(null);
      setNaming(false);
      setGroupName('');
      setError('');
      sawAdd = st.mode === 'add';
      setSelection(new Set(st.preselect ?? []));
    },
  );

  const mode = createMemo<MachinesMode>(() => modeOverride() ?? props.state.mode);

  const title = createMemo(() => {
    switch (mode()) {
      case 'select':
        return 'Select machines';
      default:
        return 'Machines';
    }
  });

  const memberNames = (g: MachineGroup): string => {
    const byId = fleet.workersById();
    const names = g.worker_ids.map((id) => byId[id]?.name).filter(Boolean);
    return names.length ? names.join(', ') : 'no machines';
  };

  const orderedSelection = (): string[] => {
    const sel = selection();
    return fleet
      .workers()
      .map((w) => w.id)
      .filter((id) => sel.has(id));
  };

  const close = () => {
    props.onClosed?.({ sawAdd });
  };

  const toBrowse = () => {
    setError('');
    setModeOverride('browse');
  };

  const toAdd = () => {
    sawAdd = true;
    setModeOverride('add');
  };

  const newGroup = () => {
    setEditing(null);
    setSelection(new Set<string>());
    setCameFromBrowse(true);
    setModeOverride('select');
  };

  const editGroup = (g: MachineGroup) => {
    setEditing(g);
    setSelection(new Set(g.worker_ids));
    setCameFromBrowse(true);
    setModeOverride('select');
  };

  const startNaming = () => {
    setGroupName(editing()?.name ?? '');
    setNaming(true);
  };

  const saveGroup = async () => {
    const name = groupName().trim();
    if (!name || selection().size === 0) return;
    setBusy(true);
    setError('');
    try {
      const ids = orderedSelection();
      await fleet.saveGroup({ id: editing()?.id, name, worker_ids: ids });
      setNaming(false);
      if (props.state.onApply) return;
      setEditing(null);
      toBrowse();
    } catch (err) {
      setError(errorText(err, 'Could not save the group'));
    } finally {
      setBusy(false);
    }
  };

  const deleteGroup = async (g: MachineGroup) => {
    setBusy(true);
    setError('');
    try {
      await fleet.deleteGroup(g.id);
    } catch (err) {
      setError(errorText(err, 'Could not delete the group'));
    } finally {
      setBusy(false);
    }
  };

  const cancelSelect = () => {
    if (cameFromBrowse()) {
      setCameFromBrowse(false);
      setEditing(null);
      setNaming(false);
      toBrowse();
      return;
    }
    close();
  };

  const useSelection = () => {
    const apply = props.state.onApply;
    if (!apply || selection().size === 0) return;
    apply(orderedSelection());
    close();
  };

  const inspect = (w: Worker) => {
    props.onInspectMachine?.(w.id);
  };

  const inspectId = (id: string) => {
    props.onInspectMachine?.(id);
  };

  return (
    <ModalDialog
      open={true}
      onOpenChange={(next) => {
        if (!next) close();
      }}
      labelledBy="machines-title"
      panelClass={`${mode() === 'add' ? 'max-w-[600px]' : 'max-w-[980px]'} w-full rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 sm:p-6 max-h-[88vh] overflow-y-auto flex flex-col gap-4`}
    >
      <div data-dialog-header="" class="flex items-start justify-between gap-3">
        <div class="min-w-0">
          <Show when={mode() === 'add'}>
            <button
              type="button"
              class="fs-11.5 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] inline-flex items-center gap-1 mb-1 cursor-pointer"
              data-testid="machines-back"
              onClick={toBrowse}
            >
              <span aria-hidden="true">←</span> All machines
            </button>
          </Show>
          <h3
            id="machines-title"
            class={['fs-15 font-semibold text-[var(--sy-text)] m-0', { 'sy-sr-only': mode() === 'add' }]}
          >
            {title()}
          </h3>
          <Show when={mode() === 'select'}>
            <p class="m-0 mt-1 fs-12 text-[var(--sy-text-muted)]">
              {props.state.onApply
                ? 'Choose where this chat may send work.'
                : editing()
                  ? `Change the machines in ${editing()!.name}.`
                  : 'Pick machines to save as a group.'}
            </p>
          </Show>
        </div>

        <div class="flex items-center gap-1.5 shrink-0">
          <Show when={mode() === 'browse'}>
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="machines-new-group"
              onClick={newGroup}
            >
              New group
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              data-testid="machines-add"
              onClick={toAdd}
            >
              <Icon name="plus" size={12} />
              Add machine
            </button>
          </Show>
          <button
            type="button"
            onClick={close}
            aria-label="Close dialog"
            class="sy-icon-btn shrink-0"
          >
            <Icon name="close" size={13} />
          </button>
        </div>
      </div>

      <Switch
        fallback={
          <>
            <MachineTable onOpen={inspect} />
            <section
              class="flex flex-col gap-1.5"
              aria-labelledby="machines-groups-title"
              data-testid="machine-groups"
            >
              <h4
                id="machines-groups-title"
                class="m-0 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
              >
                Groups
              </h4>
              <Show
                when={fleet.machineGroups().length > 0}
                fallback={
                  <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
                    No groups yet. New group saves a set of machines to choose in an Orchestrator chat.
                  </p>
                }
              >
                <For each={fleet.machineGroups()} keyed={(g) => g.id}>
                  {(g) => (
                    <div
                      class="flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-1.5 fs-12"
                      data-group={g().name}
                    >
                      <span class="min-w-0">
                        <span class="font-medium text-[var(--sy-text)]">{g().name}</span>
                        <span class="text-[var(--sy-text-muted)]"> · {memberNames(g())}</span>
                      </span>
                      <span class="flex items-center gap-1">
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          data-testid={`edit-group-${g().name}`}
                          onClick={() => editGroup(g())}
                        >
                          Edit
                        </button>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-danger"
                          data-testid={`delete-group-${g().name}`}
                          disabled={busy()}
                          onClick={() => void deleteGroup(g())}
                        >
                          Delete
                        </button>
                      </span>
                    </div>
                  )}
                </For>
              </Show>
            </section>
          </>
        }
      >
        <Match when={mode() === 'add'}>
          <Show
            when={props.renderAddPanel}
            fallback={
              <div class="space-y-2">
                <h3 class="fs-15 font-semibold text-[var(--sy-text)] m-0" id="add-machine-title">
                  {props.firstRun ? 'Add your first machine' : 'Add a machine'}
                </h3>
                <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
                  Connect this machine, add hosts from ~/.ssh/config, or join with a one-time code.
                </p>
              </div>
            }
          >
            {(renderPanel) =>
              renderPanel()({
                firstRun: !!props.firstRun,
                onInspectMachine: inspectId,
              })
            }
          </Show>
        </Match>

        <Match when={mode() === 'select'}>
          <MachineTable
            selectable={true}
            selection={selection()}
            onSelectionChange={setSelection}
          />
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2">
              <Show
                when={naming()}
                fallback={
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    data-testid="save-as-group"
                    disabled={selection().size === 0}
                    onClick={startNaming}
                  >
                    {editing() ? 'Save group…' : 'Save as group…'}
                  </button>
                }
              >
                <form
                  class="flex items-center gap-1.5"
                  onSubmit={(ev) => {
                    ev.preventDefault();
                    void saveGroup();
                  }}
                >
                  <input
                    type="text"
                    class="sy-field sy-field-sm w-[200px]"
                    aria-label="Group name"
                    placeholder="Group name"
                    data-testid="group-name"
                    maxlength={60}
                    value={groupName()}
                    onInput={(ev) => setGroupName(ev.currentTarget.value)}
                    onKeyDown={(ev) => {
                      if (ev.key === 'Escape') {
                        ev.stopPropagation();
                        setNaming(false);
                      }
                    }}
                  />
                  <button
                    type="submit"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    data-testid="group-save"
                    disabled={busy() || !groupName().trim() || selection().size === 0}
                  >
                    Save
                  </button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    onClick={() => setNaming(false)}
                  >
                    Cancel
                  </button>
                </form>
              </Show>
            </div>

            <div class="flex items-center gap-1.5">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="select-cancel"
                onClick={cancelSelect}
              >
                {cameFromBrowse() ? 'Back' : 'Cancel'}
              </button>
              <Show when={props.state.onApply}>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="use-selection"
                  disabled={selection().size === 0}
                  onClick={useSelection}
                >
                  Use {selection().size === 1 ? 'this machine' : `${selection().size} machines`}
                </button>
              </Show>
            </div>
          </div>
        </Match>
      </Switch>

      <Show when={error()}>
        {(msg) => (
          <p role="alert" class="m-0 fs-12 text-[var(--sy-red)]" data-testid="machines-error">
            {msg()}
          </p>
        )}
      </Show>
    </ModalDialog>
  );
}

export default MachinesDialog;
