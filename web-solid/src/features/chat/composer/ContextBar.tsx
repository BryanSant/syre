import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { FSEntry } from '../../../core/models/syre.models';
import { basenamePath } from '../../../core/state/fleet.store';
import { Icon } from '../../../shared/Icon';
import {
  ALL_MACHINES,
  type MachineTarget,
  resolveTarget,
  sameTarget,
  targetChipText,
} from '../../../shared/machines/machine-target';
import {
  displayFolder,
  normalizeFolder,
  osSpecificWarning,
} from '../../../shared/machines/workspace-folder';
import { KPopover } from '../../../shared/Popover';
import { Tooltip } from '../../../shared/Tooltip';

/** One place the chat can run: a repo checkout (worktree) or a Space on the machine. */
export interface CheckoutOption {
  key: string;
  path: string;
  name: string;
  detail: string;
  branch: string;
  repoId?: string;
}

export interface ContextChange {
  workerId?: string;
  cwd?: string;
  branch?: string;
}

function MachinePickerChip(props: {
  mode: 'scope' | 'host';
  workerId?: string;
  locked?: boolean;
  value?: MachineTarget;
  onWorkerChange?: (workerId: string) => void;
  onValueChange?: (target: MachineTarget) => void;
}) {
  const app = useApp();
  const [open, setOpen] = createSignal(false);

  const workers = () => app.fleet.workers();
  const workersById = () => app.fleet.workersById();
  const groups = () => app.fleet.machineGroups();

  const target = (): MachineTarget => props.value ?? ALL_MACHINES;

  const namesMap = createMemo(() => {
    const out: Record<string, string> = {};
    for (const w of workers()) out[w.id] = w.name;
    return out;
  });

  const onlineSet = createMemo(
    () => new Set(workers().filter((w) => w.status === 'online').map((w) => w.id)),
  );

  const labelsMap = createMemo(() => {
    const out: Record<string, string[]> = {};
    for (const w of workers()) out[w.id] = w.labels ?? [];
    return out;
  });

  const groupsMap = createMemo(() => {
    const out: Record<string, string[]> = {};
    for (const g of groups()) out[g.id] = g.worker_ids ?? [];
    return out;
  });

  const resolvedIds = createMemo(() =>
    resolveTarget(
      target(),
      workers().map((w) => w.id),
      labelsMap(),
      groupsMap(),
    ),
  );

  const scopeLabel = createMemo(() =>
    targetChipText(target(), namesMap(), groups(), resolvedIds(), onlineSet()),
  );

  const hostLabel = createMemo(() => {
    const id = props.workerId || '';
    return workersById()[id]?.name || (id ? id : 'localhost');
  });

  const label = createMemo(() => (props.mode === 'scope' ? scopeLabel() : hostLabel()));

  const allLabels = createMemo(() => {
    const set = new Set<string>();
    for (const w of workers()) {
      for (const l of w.labels ?? []) if (l) set.add(l);
    }
    return Array.from(set).sort((a, b) => a.localeCompare(b));
  });

  const pickTarget = (next: MachineTarget) => {
    props.onValueChange?.(next);
    setOpen(false);
  };

  const pickWorker = (id: string) => {
    props.onWorkerChange?.(id);
    setOpen(false);
  };

  return (
    <Show
      when={!props.locked}
      fallback={
        <span class="inline-flex items-center gap-1.5" data-testid="context-machine-locked">
          <Icon name="server" size={12} />
          <span class="max-w-[200px] truncate">{label()}</span>
        </span>
      }
    >
      <KPopover
        open={open()}
        onOpenChange={(next) => setOpen(next)}
        placement="top-start"
        gutter={8}
      >
        <Tooltip
          text={
            props.mode === 'scope'
              ? 'Where this Orchestrator chat may dispatch work'
              : 'Machine where this chat runs'
          }
        >
          <KPopover.Trigger
            as="button"
            type="button"
            class="sy-btn sy-btn-sm gap-1.5"
            data-testid={props.mode === 'scope' ? 'context-scope' : 'context-machine'}
            aria-label={`Machine: ${label()}`}
          >
            <Icon name="server" size={12} />
            <span class="max-w-[200px] truncate">{label()}</span>
          </KPopover.Trigger>
        </Tooltip>

        <KPopover.Portal>
          <KPopover.Content
            role="menu"
            aria-label={props.mode === 'scope' ? 'Machine scope' : 'Machine'}
            class="sy-menu sy-menu-up sy-popover-panel z-50 outline-none w-[280px] max-h-[320px] overflow-y-auto"
          >
            <Show
              when={props.mode === 'scope'}
              fallback={
                <For
                  each={workers()}
                  keyed={(w) => w.id}
                  fallback={
                    <div class="px-3 py-2 fs-12 text-[var(--sy-text-muted)]">
                      No machines connected
                    </div>
                  }
                >
                  {(w) => (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      aria-checked={w().id === props.workerId ? 'true' : 'false'}
                      onClick={() => pickWorker(w().id)}
                    >
                      <Icon name="server" size={13} />
                      <span class="flex-1 min-w-0">
                        <span class="sy-menu-label block truncate">{w().name}</span>
                        <span class="sy-menu-desc block truncate">
                          {w().status === 'online' ? w().os || 'online' : 'offline'}
                        </span>
                      </span>
                      <Show when={w().id === props.workerId}>
                        <Icon name="check" size={13} />
                      </Show>
                    </button>
                  )}
                </For>
              }
            >
              <button
                type="button"
                role="menuitemradio"
                class="sy-menu-item items-center"
                aria-checked={sameTarget(target(), ALL_MACHINES) ? 'true' : 'false'}
                onClick={() => pickTarget(ALL_MACHINES)}
              >
                <Icon name="server" size={13} />
                <span class="flex-1 min-w-0">
                  <span class="sy-menu-label block truncate">All machines</span>
                  <span class="sy-menu-desc block truncate">Dispatch work across the fleet</span>
                </span>
                <Show when={sameTarget(target(), ALL_MACHINES)}>
                  <Icon name="check" size={13} />
                </Show>
              </button>

              <Show when={groups().length > 0}>
                <div class="sy-menu-heading">Groups</div>
                <For each={groups()} keyed={(g) => g.id}>
                  {(g) => (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      aria-checked={
                        sameTarget(target(), { kind: 'group', id: g().id }) ? 'true' : 'false'
                      }
                      onClick={() => pickTarget({ kind: 'group', id: g().id })}
                    >
                      <Icon name="workspace" size={13} />
                      <span class="flex-1 min-w-0">
                        <span class="sy-menu-label block truncate">{g().name}</span>
                        <span class="sy-menu-desc block truncate">
                          {g().worker_ids.length} machines
                        </span>
                      </span>
                      <Show when={sameTarget(target(), { kind: 'group', id: g().id })}>
                        <Icon name="check" size={13} />
                      </Show>
                    </button>
                  )}
                </For>
              </Show>

              <Show when={allLabels().length > 0}>
                <div class="sy-menu-heading">Labels</div>
                <For each={allLabels()}>
                  {(lbl) => (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      aria-checked={
                        sameTarget(target(), { kind: 'label', label: lbl }) ? 'true' : 'false'
                      }
                      onClick={() => pickTarget({ kind: 'label', label: lbl })}
                    >
                      <Icon name="sparkle" size={13} />
                      <span class="flex-1 min-w-0 sy-menu-label truncate">{lbl}</span>
                      <Show when={sameTarget(target(), { kind: 'label', label: lbl })}>
                        <Icon name="check" size={13} />
                      </Show>
                    </button>
                  )}
                </For>
              </Show>

              <Show when={workers().length > 0}>
                <div class="sy-menu-heading">Machines</div>
                <For each={workers()} keyed={(w) => w.id}>
                  {(w) => (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      aria-checked={
                        sameTarget(target(), { kind: 'machine', id: w().id }) ? 'true' : 'false'
                      }
                      onClick={() => pickTarget({ kind: 'machine', id: w().id })}
                    >
                      <Icon name="server" size={13} />
                      <span class="flex-1 min-w-0">
                        <span class="sy-menu-label block truncate">{w().name}</span>
                        <span class="sy-menu-desc block truncate">
                          {w().status === 'online' ? w().os || 'online' : 'offline'}
                        </span>
                      </span>
                      <Show when={sameTarget(target(), { kind: 'machine', id: w().id })}>
                        <Icon name="check" size={13} />
                      </Show>
                    </button>
                  )}
                </For>
              </Show>
            </Show>
          </KPopover.Content>
        </KPopover.Portal>
      </KPopover>
    </Show>
  );
}

function WorkspaceFolderChip(props: {
  workFolder: string;
  onWorkFolderChange?: (folder: string) => void;
}) {
  const [open, setOpen] = createSignal(false);
  const [draft, setDraft] = createSignal('');

  const folderLabel = createMemo(() =>
    props.workFolder ? displayFolder(props.workFolder) : 'Workspace folder',
  );
  const normalized = createMemo(() => normalizeFolder(draft()));
  const warning = createMemo(() =>
    normalized().error ? '' : osSpecificWarning(normalized().path),
  );

  createEffect(
    () => open(),
    (isOpen) => {
      if (isOpen) setDraft(props.workFolder ? displayFolder(props.workFolder) : '');
    },
  );

  const apply = () => {
    const res = normalized();
    if (res.error) return;
    setOpen(false);
    props.onWorkFolderChange?.(res.path);
  };

  return (
    <KPopover
      open={open()}
      onOpenChange={(next) => setOpen(next)}
      placement="top-start"
      gutter={8}
    >
      <Tooltip text="The folder in each machine's home where this chat's work starts">
        <KPopover.Trigger
          as="button"
          type="button"
          class="sy-btn sy-btn-sm gap-1.5"
          data-testid="context-workspace-folder"
          aria-label={`Workspace folder: ${folderLabel()}`}
        >
          <Icon name="folder" size={12} />
          <span class="max-w-[200px] truncate font-mono-ide">{folderLabel()}</span>
        </KPopover.Trigger>
      </Tooltip>

      <KPopover.Portal>
        <KPopover.Content
          role="dialog"
          aria-label="Workspace folder"
          class="sy-menu sy-menu-up sy-popover-panel z-50 outline-none w-[320px] p-2.5 space-y-2"
        >
          <form
            class="space-y-2"
            onSubmit={(ev) => {
              ev.preventDefault();
              apply();
            }}
          >
            <div class="fs-11.5 font-medium text-[var(--sy-text-secondary)]">
              Workspace folder for this chat
            </div>
            <input
              type="text"
              class="sy-field sy-field-sm w-full font-mono-ide"
              placeholder="~/src"
              value={draft()}
              onInput={(ev) => setDraft(ev.currentTarget.value)}
            />
            <Show when={normalized().error}>
              {(err) => (
                <p class="m-0 fs-11 text-[var(--sy-red)]" role="alert">
                  {err()}
                </p>
              )}
            </Show>
            <Show when={warning()}>
              {(w) => <p class="m-0 fs-11 text-[var(--sy-amber)]">{w()}</p>}
            </Show>
            <div class="flex justify-end gap-1.5">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                onClick={() => setOpen(false)}
              >
                Cancel
              </button>
              <button
                type="submit"
                class="sy-btn sy-btn-sm sy-btn-soft"
                disabled={!!normalized().error}
              >
                Save
              </button>
            </div>
          </form>
        </KPopover.Content>
      </KPopover.Portal>
    </KPopover>
  );
}

export interface ContextBarProps {
  workerId?: string;
  cwd?: string;
  branch?: string;
  /** Existing chats keep their machine and folder. */
  locked?: boolean;
  /** An Orchestrator chat: the machine chip says where its work may go (SYR-FJA2T). */
  scopeMode?: boolean;
  scope?: MachineTarget;
  /** Several machines in scope: the folder in each home where work starts ("src"). */
  workFolder?: string;
  onChange?: (change: ContextChange) => void;
  onScopeChange?: (scope: MachineTarget) => void;
  onWorkFolderChange?: (folder: string) => void;
}

/** Quiet line under the composer: machine (or Orchestrator machines) · checkout · branch. */
export function ContextBar(props: ContextBarProps) {
  const app = useApp();

  const [checkoutOpen, setCheckoutOpen] = createSignal(false);
  const [branchOpen, setBranchOpen] = createSignal(false);
  const [draftPath, setDraftPath] = createSignal('');
  const [dirSuggestions, setDirSuggestions] = createSignal<FSEntry[]>([]);

  const workerId = () => props.workerId ?? '';
  const cwd = () => props.cwd || '~';
  const scope = (): MachineTarget => props.scope ?? ALL_MACHINES;
  const homeOnly = createMemo(() => !!props.scopeMode && scope().kind !== 'machine');
  const machineName = createMemo(
    () => app.fleet.workersById()[workerId()]?.name || (workerId() ? workerId() : 'localhost'),
  );

  const checkouts = createMemo<CheckoutOption[]>(() => []);
  const currentCheckout = createMemo(
    () => checkouts().find((c) => c.path === cwd()) ?? null,
  );

  const checkoutLabel = createMemo(() => {
    const c = currentCheckout();
    if (c) {
      const detail = c.detail.startsWith('Main checkout')
        ? 'Main checkout'
        : c.branch || basenamePath(c.path);
      return `${c.name} · ${detail}`;
    }
    const p = cwd();
    return p === '~' ? 'Home folder' : basenamePath(p);
  });

  const displayBranch = createMemo(() => props.branch || currentCheckout()?.branch || '');
  const branchOptions = createMemo(() => {
    const c = currentCheckout();
    if (!c?.repoId) return [];
    return checkouts().filter((o) => o.repoId === c.repoId && o.branch);
  });

  // Live directory suggestions while the folder popover is open
  createEffect(
    () => ({ open: checkoutOpen(), wid: workerId(), q: draftPath().trim() }),
    ({ open, wid, q }) => {
      if (!open || !wid) {
        setDirSuggestions([]);
        return;
      }
      let cancelled = false;
      const timer = setTimeout(() => {
        app.api
          .listRemoteFS({ workerId: wid, path: q || '~', dirsOnly: true })
          .then((res) => {
            if (!cancelled) setDirSuggestions((res.entries ?? []).slice(0, 12));
          })
          .catch(() => {
            if (!cancelled) setDirSuggestions([]);
          });
      }, 120);
      return () => {
        cancelled = true;
        clearTimeout(timer);
      };
    },
  );

  const pickCheckout = (c: CheckoutOption) => {
    props.onChange?.({ cwd: c.path, branch: c.branch });
    setCheckoutOpen(false);
    setBranchOpen(false);
  };

  const useDraftPath = () => {
    const p = draftPath().trim();
    if (!p) return;
    props.onChange?.({ cwd: p, branch: '' });
    setCheckoutOpen(false);
  };

  return (
    <Show
      when={!props.locked}
      fallback={
        <div
          class="flex flex-wrap items-center gap-3 px-3 pt-2 fs-11.5 text-[var(--sy-text-muted)]"
          data-testid="context-locked"
        >
          <Show
            when={props.scopeMode}
            fallback={<MachinePickerChip mode="host" workerId={workerId()} locked={true} />}
          >
            <MachinePickerChip
              mode="scope"
              value={scope()}
              onValueChange={(next) => props.onScopeChange?.(next)}
            />
          </Show>
          <Show
            when={homeOnly()}
            fallback={
              <Tooltip text={cwd()}>
                <span class="inline-flex items-center gap-1.5">
                  <Icon name="folder" size={12} />
                  <span class="max-w-[240px] truncate">{checkoutLabel()}</span>
                </span>
              </Tooltip>
            }
          >
            <WorkspaceFolderChip
              workFolder={props.workFolder ?? ''}
              onWorkFolderChange={(f) => props.onWorkFolderChange?.(f)}
            />
          </Show>
          <Show when={displayBranch()}>
            {(br) => (
              <span class="inline-flex items-center gap-1.5">
                <Icon name="git-branch" size={12} />
                <span class="max-w-[160px] truncate">{br()}</span>
              </span>
            )}
          </Show>
        </div>
      }
    >
      <div class="flex flex-wrap items-center gap-0.5 px-1 pt-1.5 fs-11.5">
        <Show
          when={props.scopeMode}
          fallback={
            <MachinePickerChip
              mode="host"
              workerId={workerId()}
              onWorkerChange={(wid) => props.onChange?.({ workerId: wid, cwd: '~', branch: '' })}
            />
          }
        >
          <MachinePickerChip
            mode="scope"
            value={scope()}
            onValueChange={(next) => props.onScopeChange?.(next)}
          />
        </Show>

        <Show
          when={homeOnly()}
          fallback={
            <KPopover
              open={checkoutOpen()}
              onOpenChange={(next) => {
                setCheckoutOpen(next);
                if (next) setDraftPath(cwd());
              }}
              placement="top-start"
              gutter={8}
            >
              <Tooltip text={props.locked ? `${cwd()} (fixed for this chat)` : cwd()}>
                <KPopover.Trigger
                  as="button"
                  type="button"
                  class="sy-btn sy-btn-sm gap-1.5"
                  data-testid="context-checkout"
                  disabled={props.locked}
                  aria-label={`Working folder: ${checkoutLabel()}`}
                >
                  <Icon name="folder" size={12} />
                  <span class="max-w-[220px] truncate">{checkoutLabel()}</span>
                </KPopover.Trigger>
              </Tooltip>

              <KPopover.Portal>
                <KPopover.Content
                  role="dialog"
                  aria-label="Checkout"
                  class="sy-menu sy-menu-up sy-popover-panel z-50 outline-none w-[340px]"
                >
                  <div class="max-h-[220px] overflow-y-auto">
                    <Show when={checkouts().length > 0}>
                      <div class="sy-menu-heading">Checkouts on {machineName()}</div>
                    </Show>
                    <For each={checkouts()} keyed={(c) => c.key}>
                      {(c) => (
                        <button
                          type="button"
                          class="sy-menu-item items-center"
                          aria-current={c().path === cwd() ? 'true' : undefined}
                          onClick={() => pickCheckout(c())}
                        >
                          <Icon name="folder" size={13} />
                          <span class="flex-1 min-w-0">
                            <span class="sy-menu-label block truncate">{c().name}</span>
                            <span class="sy-menu-desc block truncate">{c().detail}</span>
                          </span>
                          <Show when={c().path === cwd()}>
                            <Icon name="check" size={13} />
                          </Show>
                        </button>
                      )}
                    </For>
                  </div>

                  <div class="sy-menu-heading">Any folder</div>
                  <div class="px-2 pb-2 space-y-1.5">
                    <input
                      type="text"
                      name="chatCwd"
                      class="sy-field sy-field-sm w-full font-mono-ide"
                      placeholder="~/project"
                      value={draftPath()}
                      onInput={(ev) => setDraftPath(ev.currentTarget.value)}
                      onKeyDown={(ev) => {
                        if (ev.key === 'Enter') {
                          ev.preventDefault();
                          useDraftPath();
                        }
                      }}
                    />
                    <Show when={dirSuggestions().length > 0}>
                      <div class="max-h-36 overflow-y-auto space-y-0.5">
                        <For each={dirSuggestions()} keyed={(e) => e.path}>
                          {(entry) => (
                            <button
                              type="button"
                              class="sy-menu-item items-center !py-1"
                              onClick={() => setDraftPath(entry().path)}
                            >
                              <Icon name="folder" size={12} />
                              <span class="truncate font-mono-ide fs-11.5">{entry().name}</span>
                            </button>
                          )}
                        </For>
                      </div>
                    </Show>
                    <div class="flex justify-end pt-1">
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft"
                        disabled={!draftPath().trim()}
                        onClick={useDraftPath}
                      >
                        Use folder
                      </button>
                    </div>
                  </div>
                </KPopover.Content>
              </KPopover.Portal>
            </KPopover>
          }
        >
          <WorkspaceFolderChip
            workFolder={props.workFolder ?? ''}
            onWorkFolderChange={(f) => props.onWorkFolderChange?.(f)}
          />
        </Show>

        <Show when={displayBranch() || branchOptions().length > 0}>
          <KPopover
            open={branchOpen()}
            onOpenChange={(next) => setBranchOpen(next)}
            placement="top-start"
            gutter={8}
          >
            <Tooltip
              text={
                props.locked
                  ? 'Fixed for this chat'
                  : 'Switch to another checkout of this repo'
              }
            >
              <KPopover.Trigger
                as="button"
                type="button"
                class="sy-btn sy-btn-sm gap-1.5"
                data-testid="context-branch"
                disabled={props.locked || branchOptions().length === 0}
                aria-label={`Branch: ${displayBranch() || 'none'}`}
              >
                <Icon name="git-branch" size={12} />
                <span class="max-w-[160px] truncate">{displayBranch() || 'no branch'}</span>
              </KPopover.Trigger>
            </Tooltip>

            <KPopover.Portal>
              <KPopover.Content
                role="menu"
                aria-label="Branch"
                class="sy-menu sy-menu-up sy-popover-panel z-50 outline-none w-[260px] max-h-[300px] overflow-y-auto"
              >
                <For each={branchOptions()} keyed={(c) => c.key}>
                  {(c) => (
                    <button
                      type="button"
                      role="menuitemradio"
                      class="sy-menu-item items-center"
                      aria-checked={c().path === cwd() ? 'true' : 'false'}
                      onClick={() => pickCheckout(c())}
                    >
                      <Icon name="git-branch" size={13} />
                      <span class="flex-1 min-w-0">
                        <span class="sy-menu-label block truncate">
                          {c().branch || 'detached'}
                        </span>
                        <span class="sy-menu-desc block truncate">{c().path}</span>
                      </span>
                    </button>
                  )}
                </For>
              </KPopover.Content>
            </KPopover.Portal>
          </KPopover>
        </Show>
      </div>
    </Show>
  );
}

export default ContextBar;
