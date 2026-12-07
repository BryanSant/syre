import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { FSEntry } from '../../../core/models/syre.models';
import { basenamePath } from '../../../core/state/fleet.store';
import { Icon } from '../../../shared/Icon';
import { ALL_MACHINES, type MachineTarget } from '../../../shared/machines/machine-target';
import { MachineTargetPicker } from '../../../shared/machines/MachineTargetPicker';
import { WorkspaceFolderInput } from '../../../shared/machines/WorkspaceFolderInput';
import { displayFolder } from '../../../shared/machines/workspace-folder';
import { KPopover, Popover } from '../../../shared/Popover';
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

function WorkspaceFolderChip(props: {
  workFolder: string;
  onWorkFolderChange?: (folder: string) => void;
}) {
  const [open, setOpen] = createSignal(false);

  const folderLabel = createMemo(() =>
    props.workFolder ? displayFolder(props.workFolder) : 'Workspace folder',
  );

  return (
    <Tooltip text="The folder in each machine's home where this chat's work starts">
      <Popover
        open={open()}
        onOpenChange={setOpen}
        label="Workspace folder"
        role="dialog"
        placement="top-start"
        closeOnSelect={false}
        panelClass="w-[320px] p-2"
        triggerClass="sy-btn sy-btn-sm gap-1.5"
        triggerTestId="context-workspace-folder"
        triggerAriaLabel={`Workspace folder: ${folderLabel()}`}
        trigger={
          <>
            <Icon name="folder" size={12} />
            <span class="max-w-[200px] truncate font-mono-ide">{folderLabel()}</span>
          </>
        }
      >
        <WorkspaceFolderInput
          label="Workspace folder for this chat"
          value={props.workFolder}
          onValueChange={(f) => {
            setOpen(false);
            props.onWorkFolderChange?.(f);
          }}
        />
      </Popover>
    </Tooltip>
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
            fallback={<MachineTargetPicker mode="host" workerId={workerId()} locked={true} />}
          >
            <MachineTargetPicker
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
            <MachineTargetPicker
              mode="host"
              workerId={workerId()}
              onWorkerChange={(wid) => props.onChange?.({ workerId: wid, cwd: '~', branch: '' })}
            />
          }
        >
          <MachineTargetPicker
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
                  data-kb-top-layer=""
                  role="dialog"
                  aria-label="Checkout"
                  class="sy-menu sy-menu-up z-50 outline-none w-[340px] max-w-[calc(100vw-16px)]"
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
                data-kb-top-layer=""
                role="menu"
                aria-label="Branch"
                class="sy-menu sy-menu-up z-50 outline-none w-[260px] max-w-[calc(100vw-16px)] max-h-[300px] overflow-y-auto"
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
