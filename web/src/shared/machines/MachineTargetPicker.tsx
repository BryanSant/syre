import { For, Show, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Icon } from '../Icon';
import { Popover } from '../Popover';
import { Tooltip } from '../Tooltip';
import { MachineSummary } from './MachineSummary';
import {
  ALL_MACHINES,
  type MachineTarget,
  isAllMachines,
  resolveTarget,
  sameTarget,
  targetChipText,
} from './machine-target';

export interface MachineTargetPickerProps {
  mode?: 'scope' | 'host';
  /** Scope mode: where work may go. */
  value?: MachineTarget;
  /** Host mode: the machine the agent runs on. */
  workerId?: string;
  /** Host mode: fixed for an existing chat. */
  locked?: boolean;
  /** Host mode: what no machine means (e.g. "The hub's machine" or "localhost"). */
  emptyLabel?: string;
  /** Scope mode: what the chip limits (tooltip and accessible name). */
  hint?: string;
  onValueChange?: (target: MachineTarget) => void;
  onWorkerChange?: (workerId: string) => void;
}

/**
 * The machine chip under a chat's composer, one component with two meanings:
 * - `scope` (Orchestrator chats / issue Run on): all machines, a saved group, a label,
 *   one machine, or a hand-picked set from the Machines dialog.
 * - `host` (direct agent chats / work context): the single machine the agent runs on.
 */
export function MachineTargetPicker(props: MachineTargetPickerProps) {
  const app = useApp();
  const fleet = app.fleet;

  const [open, setOpen] = createSignal(false);

  const mode = createMemo(() => props.mode ?? 'host');
  const value = createMemo<MachineTarget>(() => props.value ?? ALL_MACHINES);
  const workerId = createMemo(() => props.workerId ?? '');
  const emptyLabel = createMemo(() => props.emptyLabel ?? 'localhost');
  const hint = createMemo(() => props.hint ?? 'Where the Orchestrator may send work');

  const workers = createMemo(() =>
    [...fleet.workers()].sort(
      (a, b) =>
        Number(b.status === 'online') - Number(a.status === 'online') ||
        a.name.localeCompare(b.name),
    ),
  );

  const hostName = createMemo(
    () =>
      fleet.workersById()[workerId()]?.name ||
      (workerId() ? workerId() : emptyLabel()),
  );

  const isAll = createMemo(() => isAllMachines(value()));

  const groupMap = createMemo(() =>
    Object.fromEntries(fleet.machineGroups().map((g) => [g.id, g.worker_ids])),
  );

  const resolved = createMemo(() =>
    resolveTarget(
      value(),
      fleet.workers().map((w) => w.id),
      fleet.labelsById(),
      groupMap(),
    ),
  );

  const chipText = createMemo(() => {
    const names = Object.fromEntries(fleet.workers().map((w) => [w.id, w.name]));
    const online = new Set(
      fleet
        .workers()
        .filter((w) => w.status === 'online')
        .map((w) => w.id),
    );
    return targetChipText(value(), names, fleet.machineGroups(), resolved(), online);
  });

  const labelCounts = createMemo(() =>
    fleet.allLabels().map((label) => ({
      label,
      count: fleet
        .workers()
        .filter((w) => (w.labels ?? []).some((l) => l.toLowerCase() === label.toLowerCase()))
        .length,
    })),
  );

  const isPicked = (t: MachineTarget): boolean => sameTarget(value(), t);

  const pick = (t: MachineTarget) => {
    setOpen(false);
    if (!isPicked(t)) props.onValueChange?.(t);
  };

  const pickMachine = (id: string) => {
    if (mode() === 'host') {
      setOpen(false);
      if (id !== workerId()) props.onWorkerChange?.(id);
      return;
    }
    pick({ kind: 'machine', id });
  };

  const selectMachines = () => {
    setOpen(false);
    app.ui.openMachines('select', {
      preselect: isAll() ? [] : resolved(),
      onApply: (ids) =>
        props.onValueChange?.(
          ids.length === 1 ? { kind: 'machine', id: ids[0] } : { kind: 'machines', ids },
        ),
    });
  };

  return (
    <Show
      when={mode() === 'host' && props.locked}
      fallback={
        <Tooltip text={mode() === 'scope' ? hint() : 'Change machine'}>
          <Popover
            open={open()}
            onOpenChange={setOpen}
            label={mode() === 'scope' ? 'Machines' : 'Machine'}
            role="menu"
            placement="top-start"
            closeOnSelect={false}
            panelClass="w-[300px] max-h-[380px] overflow-y-auto"
            triggerClass="sy-btn sy-btn-sm gap-1.5"
            triggerTestId={mode() === 'scope' ? 'context-scope' : 'context-machine'}
            triggerAriaLabel={
              mode() === 'scope' ? `${hint()}: ${chipText()}` : `Machine: ${hostName()}`
            }
            trigger={
              <>
                <Icon name={mode() === 'scope' ? 'globe' : 'server'} size={12} />
                <span class="max-w-[200px] truncate">
                  {mode() === 'scope' ? chipText() : hostName()}
                </span>
              </>
            }
          >
            <Show when={mode() === 'scope'}>
              <button
                type="button"
                role="menuitemradio"
                class="sy-menu-item items-center"
                data-testid="scope-all"
                aria-checked={isAll() ? 'true' : 'false'}
                onClick={() => pick(ALL_MACHINES)}
              >
                <Icon name="globe" size={13} />
                <span class="flex-1 min-w-0">
                  <span class="sy-menu-label block">All machines</span>
                  <span class="sy-menu-desc block">Syre picks, now and as machines join</span>
                </span>
                <Show when={isAll()}>
                  <Icon name="check" size={13} />
                </Show>
              </button>

              <Show when={fleet.machineGroups().length > 0}>
                <div class="sy-menu-heading">Groups</div>
                <For each={fleet.machineGroups()} keyed={(g) => g.id}>
                  {(g) => (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      data-testid={`scope-group-${g().name}`}
                      aria-checked={isPicked({ kind: 'group', id: g().id }) ? 'true' : 'false'}
                      onClick={() => pick({ kind: 'group', id: g().id })}
                    >
                      <span class="flex-1 min-w-0">
                        <span class="sy-menu-label block truncate">{g().name}</span>
                        <span class="sy-menu-desc block">
                          {g().worker_ids.length}{' '}
                          {g().worker_ids.length === 1 ? 'machine' : 'machines'}
                        </span>
                      </span>
                      <Show when={isPicked({ kind: 'group', id: g().id })}>
                        <Icon name="check" size={13} />
                      </Show>
                    </button>
                  )}
                </For>
              </Show>

              <Show when={labelCounts().length > 0}>
                <div class="sy-menu-heading">Labels</div>
                <For each={labelCounts()}>
                  {(l) => (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      data-testid={`scope-label-${l.label}`}
                      aria-checked={isPicked({ kind: 'label', label: l.label }) ? 'true' : 'false'}
                      onClick={() => pick({ kind: 'label', label: l.label })}
                    >
                      <span class="flex-1 min-w-0">
                        <span class="sy-menu-label block truncate">Label: {l.label}</span>
                        <span class="sy-menu-desc block">
                          Every machine with it, now and later · {l.count} now
                        </span>
                      </span>
                      <Show when={isPicked({ kind: 'label', label: l.label })}>
                        <Icon name="check" size={13} />
                      </Show>
                    </button>
                  )}
                </For>
              </Show>

              <div class="sy-menu-heading">Machines</div>
            </Show>

            <Show
              when={workers().length > 0}
              fallback={
                <div class="px-3 py-2 fs-12 text-[var(--sy-text-muted)]">No machines connected</div>
              }
            >
              <For each={workers()} keyed={(w) => w.id}>
                {(w) => {
                  const checked = () =>
                    mode() === 'scope'
                      ? isPicked({ kind: 'machine', id: w().id })
                      : w().id === workerId();
                  return (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      data-testid={`pick-machine-${w().sid || w().id}`}
                      aria-checked={checked() ? 'true' : 'false'}
                      onClick={() => pickMachine(w().id)}
                    >
                      <MachineSummary class="flex-1" worker={w()} />
                      <Show when={checked()}>
                        <Icon name="check" size={13} />
                      </Show>
                    </button>
                  );
                }}
              </For>
            </Show>

            <Show when={mode() === 'scope'}>
              <div class="border-t border-[var(--sy-hairline)] mt-1 pt-1">
                <button
                  type="button"
                  class="sy-menu-item items-center"
                  data-testid="scope-select"
                  onClick={selectMachines}
                >
                  <span class="sy-menu-label">
                    {value().kind === 'machines' ? 'Change machines…' : 'Select machines…'}
                  </span>
                </button>
              </div>
            </Show>
          </Popover>
        </Tooltip>
      }
    >
      <Tooltip text="Machine (fixed for this chat)">
        <span
          class="inline-flex items-center gap-1.5"
          data-testid="context-machine-locked"
        >
          <Icon name="server" size={12} />
          <span class="max-w-[160px] truncate">{hostName()}</span>
        </span>
      </Tooltip>
    </Show>
  );
}

export default MachineTargetPicker;
