import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import { displayId } from '../core/models/issue-label';
import type {
  DirectiveParams,
  ListeningPort,
  MachineDaemonStatus,
  MachinePolicy,
  MachineRole,
  Worker,
} from '../core/models/syre.models';
import { isVersionMismatch } from '../core/models/version';
import { sidUrl } from '../core/routing/sid-links';
import { ActionsTimeline } from '../features/control/ActionsTimeline';
import { HoldsRequests } from '../features/control/HoldsRequests';
import { validateWorkspaceRoot } from '../features/policy/machine-policy';
import { MachinePolicyEditor } from '../features/policy/MachinePolicyEditor';
import { Icon } from '../shared/Icon';
import { LabelChips } from '../shared/machines/LabelChips';
import { diskText, formatMB, osText } from '../shared/machines/machine-specs';
import { ModalDialog } from '../shared/ModalDialog';
import { ShareDial } from '../shared/ShareDial';
import { Tooltip } from '../shared/Tooltip';
import {
  MACHINE_ROLES,
  activeMachineDirectives,
  clockSkewText,
  directiveBadgeText,
  guardrailLabel,
  machineRole,
  offlineText,
  providerBadgesForWorker,
  spoolSummary,
  transportHint,
  transportLabel,
  windowsStartText,
} from '../views/fleet/fleet-logic';
import { MachineCredential } from './MachineCredential';
import { MachineResources } from './MachineResources';

export interface MachineDetailModalProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  worker: Worker;
  onClose: () => void;
  onRemoved?: (workerId: string) => void;
  onStartChat?: (worker: Worker) => void;
  /** Terminal: a shell in the home folder on this machine, at once. */
  onStartTerminal?: (worker: Worker) => void;
}

/**
 * Fleet → machine Details modal: live telemetry, resources, control directives,
 * role & policy, workspace roots, ports, daemon diagnostics, credentials, shells, and removal.
 */
export function MachineDetailModal(props: MachineDetailModalProps) {
  const app = useApp();

  // --- role (SYR-FSQP8) ---
  const role = createMemo(() => machineRole(props.worker));
  const roleHint = createMemo(() => MACHINE_ROLES.find((r) => r.id === role())?.hint ?? '');
  const [roleBusy, setRoleBusy] = createSignal(false);
  const [roleError, setRoleError] = createSignal('');

  // --- per-machine workspace roots (SYR-QMZXW) ---
  const workspaceRoots = createMemo(() => props.worker.policy?.workspace_roots ?? []);
  const detectedWorkspaceRoots = createMemo(() => props.worker.facts?.workspace_roots ?? []);
  const workspaceRootPlaceholder = createMemo(() => {
    const os = props.worker.os;
    if (os === 'windows') return 'e.g. D:\\code or ~/src';
    if (os === 'darwin') return 'e.g. ~/Projects';
    return 'e.g. ~/src or /srv/code';
  });
  const [workspaceRootDraft, setWorkspaceRootDraft] = createSignal('');
  const [workspaceRootsBusy, setWorkspaceRootsBusy] = createSignal(false);
  const [workspaceRootsError, setWorkspaceRootsError] = createSignal('');

  // --- UI state ---
  const [confirmRemove, setConfirmRemove] = createSignal(false);
  const [removing, setRemoving] = createSignal(false);
  const [removeError, setRemoveError] = createSignal('');
  const [copiedId, setCopiedId] = createSignal(false);
  const [copiedLink, setCopiedLink] = createSignal(false);
  const [savingShell, setSavingShell] = createSignal(false);
  const [savingGitBash, setSavingGitBash] = createSignal(false);
  const [shellError, setShellError] = createSignal('');

  const [directiveKind, setDirectiveKind] = createSignal('machine.pause');
  const [directiveSuspend, setDirectiveSuspend] = createSignal(false);
  const [directiveMax, setDirectiveMax] = createSignal('1');
  const [directiveGuardrails, setDirectiveGuardrails] = createSignal('adaptive_strict');
  const [directiveUntil, setDirectiveUntil] = createSignal('');
  const [directiveReason, setDirectiveReason] = createSignal('');
  const [directiveBusy, setDirectiveBusy] = createSignal(false);
  const [directiveError, setDirectiveError] = createSignal('');

  const [confirmingStop, setConfirmingStop] = createSignal(false);
  const [stopGraceS, setStopGraceS] = createSignal(10);

  const [labelBusy, setLabelBusy] = createSignal(false);
  const [labelError, setLabelError] = createSignal('');

  const [ports, setPorts] = createSignal<ListeningPort[] | null>(null);
  const [portsFresh, setPortsFresh] = createSignal(true);
  const portsNote = createMemo(() => (portsFresh() ? 'live' : 'last reported'));

  const [daemonStatus, setDaemonStatus] = createSignal<MachineDaemonStatus | null>(null);
  const [daemonStatusBusy, setDaemonStatusBusy] = createSignal(false);
  const [daemonStatusError, setDaemonStatusError] = createSignal('');

  let portsFor = '';
  let daemonStatusFor = '';
  let copyIdTimer: ReturnType<typeof setTimeout> | null = null;
  let copyLinkTimer: ReturnType<typeof setTimeout> | null = null;

  const directiveRows = createMemo(() => [
    ...activeMachineDirectives(app.fleet.directives(), props.worker.id).map((d) => ({
      id: d.id,
      text: directiveBadgeText(d),
    })),
    ...providerBadgesForWorker(app.fleet.directives(), props.worker),
  ]);

  const availableShells = createMemo(() => props.worker.facts?.shells ?? []);
  const hasGitBash = createMemo(
    () => props.worker.os === 'windows' && availableShells().some((s) => s.id === 'git-bash'),
  );
  const agentsUseGitBash = createMemo(() => props.worker.agents_use_git_bash ?? true);

  const activeSessionsCount = createMemo(() => {
    const wid = props.worker.id;
    return app.fleet
      .tasks()
      .filter(
        (t) =>
          t.worker_id === wid &&
          (t.status === 'running' ||
            t.status === 'waiting_input' ||
            t.status === 'assigned' ||
            t.status === 'suspended'),
      ).length;
  });

  const versionLabel = createMemo(() => props.worker.version?.trim() || 'unknown');
  // "Last seen", the spool's age and the outage time read the clock: tick it while open.
  const [now, setNow] = createSignal(Date.now());
  onSettled(() => {
    const timer = setInterval(() => setNow(Date.now()), 10_000);
    return () => clearInterval(timer);
  });

  const spoolLine = createMemo(() => spoolSummary(props.worker, now()));
  const clockSkewLabel = createMemo(() => clockSkewText(props.worker.clock_skew_ms ?? 0));
  const versionMismatch = createMemo(() =>
    isVersionMismatch(app.fleet.controllerVersion(), props.worker.version),
  );
  const mismatchText = createMemo(
    () =>
      `syred version ${props.worker.version} differs from the hub version ${app.fleet.controllerVersion()}`,
  );

  const toolEntries = createMemo(() => {
    const tools = props.worker.facts?.tools;
    if (!tools) return [];
    return Object.entries(tools)
      .map(([name, version]) => ({ name, version }))
      .sort((a, b) => a.name.localeCompare(b.name))
      .slice(0, 14);
  });

  const lastSeenLabel = createMemo(() => {
    const raw = props.worker.last_seen_at;
    if (!raw) return '—';
    const d = new Date(raw);
    if (isNaN(d.getTime())) return raw;
    const secs = Math.max(0, Math.floor((now() - d.getTime()) / 1000));
    if (secs < 10) return 'just now';
    if (secs < 60) return `${secs}s ago`;
    const mins = Math.floor(secs / 60);
    if (mins < 60) return `${mins}m ago`;
    return `${Math.floor(mins / 60)}h ago`;
  });

  const transport = createMemo(() => transportLabel(props.worker));
  const transportHintText = createMemo(() => transportHint(props.worker));
  const windowsStart = createMemo(() => windowsStartText(props.worker));
  const restartText = createMemo(() => offlineText(props.worker, now()));
  const launchLabel = createMemo(() => {
    const w = props.worker;
    switch (w.launch) {
      case 'ssh':
        return `over ssh (${w.ssh_target || w.name})`;
      case 'guest': {
        const host = w.parent_worker_id
          ? app.fleet.workersById()[w.parent_worker_id]?.name || w.parent_worker_id
          : "the hub's machine";
        const what = w.guest_kind ? `a ${w.guest_kind} guest` : 'a guest';
        return `as ${what}${w.guest_target ? ` (${w.guest_target})` : ''} on ${host}`;
      }
      case 'local':
      case undefined:
        return "on the hub's machine";
    }
  });

  async function loadDaemonStatus(id: string, fresh = false): Promise<void> {
    setDaemonStatusBusy(true);
    setDaemonStatusError('');
    try {
      const res = await app.api.getWorkerDaemon(id, fresh);
      if (id !== props.worker.id) return;
      setDaemonStatus(res);
    } catch (err) {
      if (id !== props.worker.id) return;
      setDaemonStatus(null);
      setDaemonStatusError(err instanceof Error ? err.message : 'The hub could not say');
    } finally {
      setDaemonStatusBusy(false);
    }
  }

  async function loadPorts(id: string): Promise<void> {
    try {
      const res = await app.api.getWorkerPorts(id);
      if (id !== props.worker.id) return;
      setPorts(res.ports ?? []);
      setPortsFresh(res.fresh);
    } catch {
      // Offline or unreachable: leave whatever we had.
    }
  }

  // Ask once why an offline machine's syred is not running.
  createEffect(
    () => [props.worker.id, props.worker.status] as const,
    ([id, status]) => {
      if (status === 'online') {
        daemonStatusFor = '';
      } else if (id !== daemonStatusFor) {
        daemonStatusFor = id;
        setDaemonStatus(null);
        void loadDaemonStatus(id);
      }

      if (status === 'online' && id !== portsFor) {
        portsFor = id;
        void loadPorts(id);
      }
    },
  );

  onSettled(() => {
    const timer = setInterval(() => {
      if (portsFor) void loadPorts(portsFor);
    }, 5 * 60_000);
    return () => {
      clearInterval(timer);
      if (copyIdTimer) clearTimeout(copyIdTimer);
      if (copyLinkTimer) clearTimeout(copyLinkTimer);
    };
  });

  async function saveWorkspaceRoots(roots: string[]): Promise<void> {
    setWorkspaceRootsBusy(true);
    setWorkspaceRootsError('');
    try {
      const { policy } = await app.api.getWorkerPolicy(props.worker.id);
      const next: MachinePolicy = { ...policy };
      if (roots.length > 0) {
        next.workspace_roots = roots;
      } else {
        delete next.workspace_roots;
      }
      await app.api.setWorkerPolicy(props.worker.id, next);
    } catch (e) {
      setWorkspaceRootsError(e instanceof Error ? e.message : String(e));
    } finally {
      setWorkspaceRootsBusy(false);
    }
  }

  async function addWorkspaceRoot(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    const raw = workspaceRootDraft().trim();
    const err = validateWorkspaceRoot(raw);
    if (err) {
      setWorkspaceRootsError(err);
      return;
    }
    const existing = workspaceRoots();
    if (existing.includes(raw)) {
      setWorkspaceRootDraft('');
      setWorkspaceRootsError('');
      return;
    }
    await saveWorkspaceRoots([...existing, raw]);
    if (!workspaceRootsError()) {
      setWorkspaceRootDraft('');
    }
  }

  async function removeWorkspaceRoot(root: string): Promise<void> {
    const next = workspaceRoots().filter((r) => r !== root);
    await saveWorkspaceRoots(next);
  }

  async function setRole(nextRole: MachineRole): Promise<void> {
    if (nextRole === role()) return;
    setRoleBusy(true);
    setRoleError('');
    try {
      const { policy } = await app.api.getWorkerPolicy(props.worker.id);
      const next: MachinePolicy = { ...policy, role: nextRole === 'dedicated' ? undefined : nextRole };
      if (!next.role) delete next.role;
      delete next.allowed_work;
      await app.api.setWorkerPolicy(props.worker.id, next);
    } catch (e) {
      setRoleError(e instanceof Error ? e.message : String(e));
    } finally {
      setRoleBusy(false);
    }
  }

  async function createDirective(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    setDirectiveError('');
    const kind = directiveKind();
    const params: DirectiveParams = {};
    if (kind === 'machine.pause') params.suspend_running = directiveSuspend();
    if (kind === 'machine.guardrails') params.guardrails = directiveGuardrails();
    if (kind === 'machine.throttle') {
      const n = Number(directiveMax());
      if (!Number.isFinite(n) || n < 0) {
        setDirectiveError('Max concurrency must be 0 or more');
        return;
      }
      params.max_concurrency = Math.trunc(n);
    }
    let until: string | undefined;
    const local = directiveUntil().trim();
    if (local) {
      const t = new Date(local);
      if (Number.isNaN(t.getTime())) {
        setDirectiveError('Until is not a valid time');
        return;
      }
      until = t.toISOString();
    }
    setDirectiveBusy(true);
    try {
      const d = await app.api.createDirective({
        kind,
        target: props.worker.id,
        until,
        reason: directiveReason().trim() || undefined,
        params,
      });
      app.fleet.applyDirective(d);
      setDirectiveReason('');
      setDirectiveUntil('');
    } catch (err) {
      setDirectiveError(err instanceof Error ? err.message : 'Could not set the directive');
    } finally {
      setDirectiveBusy(false);
    }
  }

  async function endDirective(id: string): Promise<void> {
    setDirectiveError('');
    setDirectiveBusy(true);
    try {
      const d = await app.api.endDirective(id);
      app.fleet.applyDirective(d);
    } catch (err) {
      setDirectiveError(err instanceof Error ? err.message : 'Could not end the directive');
    } finally {
      setDirectiveBusy(false);
    }
  }

  function openStopConfirm(): void {
    setStopGraceS(10);
    setConfirmingStop(true);
  }

  function confirmStopAll(): void {
    const grace = stopGraceS();
    setConfirmingStop(false);
    void app.control.workerBulk(props.worker.id, 'stop-all', grace);
  }

  async function labelOp(fn: () => Promise<void>): Promise<void> {
    setLabelBusy(true);
    setLabelError('');
    try {
      await fn();
    } catch (err) {
      setLabelError(err instanceof Error ? err.message : 'Could not change the label');
    } finally {
      setLabelBusy(false);
    }
  }

  function addLabel(label: string): void {
    const workerId = props.worker.id;
    void labelOp(() => app.fleet.addLabel(workerId, label));
  }

  function removeLabel(label: string): void {
    const workerId = props.worker.id;
    void labelOp(() => app.fleet.removeLabel(workerId, label));
  }

  async function copyWorkerId(): Promise<void> {
    try {
      await navigator.clipboard.writeText(displayId(props.worker.sid) || props.worker.id);
      setCopiedId(true);
      if (copyIdTimer) clearTimeout(copyIdTimer);
      copyIdTimer = setTimeout(() => {
        copyIdTimer = null;
        setCopiedId(false);
      }, 1600);
    } catch {
      // ignore
    }
  }

  async function copyMachineLink(): Promise<void> {
    const sid = props.worker.sid;
    if (!sid) return;
    try {
      await navigator.clipboard.writeText(sidUrl(sid));
      setCopiedLink(true);
      if (copyLinkTimer) clearTimeout(copyLinkTimer);
      copyLinkTimer = setTimeout(() => {
        copyLinkTimer = null;
        setCopiedLink(false);
      }, 1600);
    } catch {
      // ignore
    }
  }

  async function onDefaultShellChange(shellId: string): Promise<void> {
    const w = props.worker;
    setSavingShell(true);
    setShellError('');
    try {
      const res = await app.api.setWorkerDefaultShell(w.id, shellId);
      if (res.worker) app.fleet.upsertWorker(res.worker);
    } catch (err) {
      setShellError(err instanceof Error ? err.message : 'Failed to update default shell');
    } finally {
      setSavingShell(false);
    }
  }

  async function onAgentsUseGitBashChange(enabled: boolean): Promise<void> {
    const w = props.worker;
    setSavingGitBash(true);
    setShellError('');
    try {
      const res = await app.api.setWorkerAgentsUseGitBash(w.id, enabled);
      if (res.worker) app.fleet.upsertWorker(res.worker);
    } catch (err) {
      setShellError(err instanceof Error ? err.message : 'Failed to update Git Bash setting');
    } finally {
      setSavingGitBash(false);
    }
  }

  async function confirmDeleteMachine(): Promise<void> {
    const w = props.worker;
    setRemoving(true);
    setRemoveError('');
    try {
      await app.api.deleteWorker(w.id);
      app.fleet.removeWorker(w.id);
      props.onRemoved?.(w.id);
      props.onClose();
    } catch (err) {
      setRemoveError(err instanceof Error ? err.message : 'Failed to remove machine');
    } finally {
      setRemoving(false);
    }
  }

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="machine-detail-title"
      testId="machine-detail-modal"
      panelClass="w-full max-w-[580px] rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-6 space-y-5 max-h-[88vh] overflow-y-auto"
    >
      {/* Header */}
      <div data-dialog-header="" class="flex items-start justify-between gap-3">
        <div class="flex items-start gap-3 min-w-0">
          <div class="h-9 w-9 rounded-lg bg-[var(--sy-surface-1)] flex items-center justify-center shrink-0">
            <Icon
              name={
                props.worker.isolation === 'container'
                  ? 'container'
                  : props.worker.os === 'darwin'
                    ? 'monitor'
                    : 'server'
              }
              size={16}
              class="text-[var(--sy-text-secondary)]"
            />
          </div>
          <div class="min-w-0">
            <div class="flex items-center gap-2 flex-wrap">
              <h3
                class="m-0 fs-15 font-semibold text-[var(--sy-text)] truncate"
                id="machine-detail-title"
              >
                {props.worker.name}
              </h3>
              <span
                class={[
                  'inline-flex items-center gap-1 rounded-full px-2 py-0.5 fs-10.5 font-medium',
                  {
                    'bg-[var(--sy-green-soft)] text-[var(--sy-green)]': props.worker.status === 'online',
                    'bg-[var(--sy-surface-1)] text-[var(--sy-text-muted)]': props.worker.status !== 'online',
                  },
                ]}
              >
                <span
                  class={[
                    'h-1.5 w-1.5 rounded-full',
                    {
                      'bg-[var(--sy-green)]': props.worker.status === 'online',
                      'bg-[var(--sy-text-muted)]': props.worker.status !== 'online',
                    },
                  ]}
                />
                {props.worker.status}
              </span>
              <Show when={props.worker.status === 'online'}>
                <ShareDial
                  worker={props.worker}
                  onPatchShare={(id, patch) =>
                    app.api.patchWorkerShare(id, patch).then(() => undefined)
                  }
                />
              </Show>
            </div>
            <div class="fs-11.5 text-[var(--sy-text-muted)] font-mono-ide mt-0.5 truncate">
              {props.worker.os}/{props.worker.arch} · {props.worker.isolation} ·{' '}
              {props.worker.host_group}
            </div>
            <div class="mt-1.5" data-testid="machine-labels">
              <LabelChips
                labels={props.worker.labels ?? []}
                editable={true}
                suggestions={app.fleet.allLabels()}
                busy={labelBusy()}
                onAdd={addLabel}
                onRemove={removeLabel}
              />
            </div>
            <Show when={labelError()}>
              {(err) => (
                <div role="alert" class="fs-11 text-[var(--sy-red)] mt-1">
                  {err()}
                </div>
              )}
            </Show>
          </div>
        </div>

        <button
          type="button"
          onClick={() => props.onClose()}
          aria-label="Close dialog"
          class="sy-icon-btn shrink-0"
        >
          <Icon name="close" size={13} />
        </button>
      </div>

      {/* Core Identity & Runtime Grid */}
      <div class="grid grid-cols-2 sm:grid-cols-4 gap-2 fs-11">
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5">
          <div class="text-[var(--sy-text-muted)] fs-10">Permission</div>
          <div
            class={[
              'font-mono-ide mt-0.5 font-medium',
              {
                'text-[var(--sy-amber)]': props.worker.permission_mode === 'full_access',
                'text-[var(--sy-green)]': props.worker.permission_mode !== 'full_access',
              },
            ]}
          >
            {props.worker.permission_mode}
          </div>
        </div>
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5">
          <div class="text-[var(--sy-text-muted)] fs-10">Active Sessions</div>
          <div class="font-mono-ide mt-0.5 text-[var(--sy-text)]" data-testid="machine-active-sessions">
            {activeSessionsCount()}
          </div>
        </div>
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5">
          <div class="text-[var(--sy-text-muted)] fs-10">Last Seen</div>
          <div class="font-mono-ide mt-0.5 text-[var(--sy-text)] truncate">{lastSeenLabel()}</div>
        </div>
      </div>

      {/* Worker ID row */}
      <div class="flex items-center justify-between gap-2 rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11">
        <div class="min-w-0">
          <span class="text-[var(--sy-text-muted)] mr-2">Worker ID</span>
          <Tooltip text={props.worker.id}>
            <span class="font-mono-ide text-[var(--sy-text)] break-all">
              {displayId(props.worker.sid) || props.worker.id}
            </span>
          </Tooltip>
        </div>
        <div class="flex items-center gap-1.5 shrink-0">
          <Show when={props.worker.sid}>
            <button
              type="button"
              onClick={() => void copyMachineLink()}
              data-testid="copy-machine-link"
              class="inline-flex items-center gap-1 rounded bg-[var(--sy-surface-1)] hover:bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 text-[var(--sy-text)] transition cursor-pointer"
            >
              <Icon name={copiedLink() ? 'check' : 'link'} size={10} />
              <span>{copiedLink() ? 'Copied' : 'Copy link'}</span>
            </button>
          </Show>
          <button
            type="button"
            onClick={() => void copyWorkerId()}
            class="inline-flex items-center gap-1 rounded bg-[var(--sy-surface-1)] hover:bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 text-[var(--sy-text)] transition cursor-pointer"
          >
            <Icon name="copy" size={10} />
            <span>{copiedId() ? 'Copied' : 'Copy'}</span>
          </button>
        </div>
      </div>

      {/* Machine control: drain, suspend all, stop all; holds and requests */}
      <section
        class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-2.5"
        aria-labelledby="machine-control-heading"
        data-testid="machine-control"
      >
        <div class="flex items-center justify-between gap-2 flex-wrap">
          <div class="flex items-center gap-2">
            <h4 id="machine-control-heading" class="m-0 text-[var(--sy-text-muted)] font-normal">
              Control
            </h4>
            <Show when={props.worker.drained}>
              <span
                class="rounded-full px-2 py-0.5 fs-10.5 font-medium bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]"
                data-testid="machine-drained"
              >
                Drained: no new work
              </span>
            </Show>
            <For each={directiveRows()} keyed={(b) => b.id}>
              {(b) => (
                <span
                  class="rounded-full px-2 py-0.5 fs-10.5 font-medium"
                  style={{ color: 'var(--sy-blue)', 'box-shadow': 'inset 0 0 0 1px var(--sy-blue)' }}
                  data-badge="DIRECTIVE"
                  data-testid="directive-badge"
                >
                  {b().text}
                </span>
              )}
            </For>
          </div>
          <div class="flex items-center gap-1 flex-wrap">
            <Tooltip
              text={
                props.worker.drained
                  ? 'Accept new work again'
                  : 'Finish current work and accept nothing new'
              }
            >
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="machine-drain"
                aria-pressed={props.worker.drained ? 'true' : 'false'}
                disabled={app.control.isBusy(props.worker.id)}
                onClick={() => void app.control.setDrained(props.worker.id, !props.worker.drained)}
              >
                <Icon name="drain" size={11} />
                {props.worker.drained ? 'Undrain' : 'Drain'}
              </button>
            </Tooltip>
            <Tooltip text="Suspend every managed session on this machine">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="machine-suspend-all"
                disabled={app.control.isBusy(props.worker.id)}
                onClick={() => void app.control.workerBulk(props.worker.id, 'suspend-all')}
              >
                <Icon name="pause" size={11} />
                Suspend all
              </button>
            </Tooltip>
            <Tooltip text="Resume suspended sessions on this machine">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="machine-resume-all"
                disabled={app.control.isBusy(props.worker.id)}
                onClick={() => void app.control.workerBulk(props.worker.id, 'resume-all')}
              >
                <Icon name="play" size={11} />
                Resume all
              </button>
            </Tooltip>
            <Tooltip text="Gracefully stop every managed session on this machine with a grace period">
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-danger"
                data-testid="machine-stop-all"
                disabled={app.control.isBusy(props.worker.id)}
                onClick={openStopConfirm}
              >
                <Icon name="stop" size={10} />
                Stop…
              </button>
            </Tooltip>
          </div>
        </div>

        <Show when={confirmingStop()}>
          <div
            class="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] border border-[var(--sy-red)]/40 bg-[var(--sy-red-soft)] px-3 py-2 fs-12"
            data-testid="machine-stop-confirm-panel"
          >
            <span class="text-[var(--sy-red)]">
              Stop every managed session on <strong>{props.worker.name}</strong>?
            </span>
            <div class="flex items-center gap-2">
              <label class="flex items-center gap-1.5 text-[var(--sy-red)]">
                <span>Grace</span>
                <select
                  class="sy-field sy-field-sm"
                  data-testid="machine-stop-grace"
                  value={String(stopGraceS())}
                  onChange={(e) => setStopGraceS(Number(e.currentTarget.value))}
                >
                  <option value="5">5s</option>
                  <option value="10">10s</option>
                  <option value="30">30s</option>
                  <option value="60">60s</option>
                  <option value="300">300s</option>
                </select>
              </label>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="machine-stop-cancel"
                onClick={() => setConfirmingStop(false)}
              >
                Cancel
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-danger"
                data-testid="machine-stop-confirm"
                onClick={confirmStopAll}
              >
                Stop sessions
              </button>
            </div>
          </div>
        </Show>

        <For each={directiveRows()} keyed={(b) => b.id}>
          {(b) => (
            <div class="flex items-center justify-between gap-2">
              <span class="text-[var(--sy-text)]">{b().text}</span>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="directive-end"
                disabled={directiveBusy()}
                onClick={() => void endDirective(b().id)}
              >
                End
              </button>
            </div>
          )}
        </For>

        <form class="flex flex-wrap items-end gap-2" onSubmit={(e) => void createDirective(e)}>
          <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
            <span>Policy</span>
            <select
              class="sy-field sy-field-sm"
              data-testid="directive-kind"
              value={directiveKind()}
              onChange={(e) => setDirectiveKind(e.currentTarget.value)}
            >
              <option value="machine.pause">Pause</option>
              <option value="machine.throttle">Throttle</option>
              <option value="machine.drain">Drain</option>
              <option value="machine.guardrails">Guardrails</option>
            </select>
          </label>
          <Show when={directiveKind() === 'machine.guardrails'}>
            <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
              <span>Mode</span>
              <select
                class="sy-field sy-field-sm"
                data-testid="directive-guardrails"
                value={directiveGuardrails()}
                onChange={(e) => setDirectiveGuardrails(e.currentTarget.value)}
              >
                <option value="adaptive_strict">Strict</option>
                <option value="adaptive">Adaptive</option>
                <option value="passthrough">Passthrough</option>
                <option
                  value="hermetic_container"
                  title="Every agent session runs in a container (Linux with Podman or Docker)"
                >
                  Container
                </option>
              </select>
            </label>
          </Show>
          <Show when={directiveKind() === 'machine.pause'}>
            <label class="flex items-center gap-1 text-[var(--sy-text)] pb-1">
              <input
                type="checkbox"
                data-testid="directive-suspend"
                checked={directiveSuspend()}
                onChange={(e) => setDirectiveSuspend(e.currentTarget.checked)}
              />
              Suspend running
            </label>
          </Show>
          <Show when={directiveKind() === 'machine.throttle'}>
            <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
              <span>Max</span>
              <input
                type="number"
                min="0"
                class="sy-field sy-field-sm w-16"
                data-testid="directive-max"
                value={directiveMax()}
                onInput={(e) => setDirectiveMax(e.currentTarget.value)}
              />
            </label>
          </Show>
          <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
            <span>Until</span>
            <input
              type="datetime-local"
              class="sy-field sy-field-sm"
              data-testid="directive-until"
              value={directiveUntil()}
              onInput={(e) => setDirectiveUntil(e.currentTarget.value)}
            />
          </label>
          <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)] min-w-[8rem] flex-1">
            <span>Reason</span>
            <input
              type="text"
              class="sy-field sy-field-sm w-full"
              data-testid="directive-reason"
              value={directiveReason()}
              onInput={(e) => setDirectiveReason(e.currentTarget.value)}
            />
          </label>
          <button
            type="submit"
            class="sy-btn sy-btn-sm"
            data-testid="directive-create"
            disabled={directiveBusy()}
          >
            Set
          </button>
        </form>

        <Show when={directiveError()}>
          {(err) => (
            <div role="alert" class="text-[var(--sy-red)]">
              {err()}
            </div>
          )}
        </Show>

        <div class="flex flex-wrap items-center gap-2" data-testid="machine-role-row">
          <label class="flex items-center gap-1.5 text-[var(--sy-text-muted)]" for="machine-role-select">
            Role
          </label>
          <select
            id="machine-role-select"
            class="sy-field sy-field-sm"
            data-testid="machine-role"
            value={role()}
            disabled={roleBusy()}
            onChange={(e) => void setRole(e.currentTarget.value as MachineRole)}
          >
            <For each={MACHINE_ROLES}>
              {(r) => (
                <option value={r.id} selected={r.id === role()}>
                  {r.label}
                </option>
              )}
            </For>
          </select>
          <span class="text-[var(--sy-text-muted)] min-w-0 flex-1" data-testid="machine-role-hint">
            {roleHint()}
          </span>
        </div>

        <Show when={roleError()}>
          {(err) => (
            <div role="alert" class="text-[var(--sy-red)]" data-testid="machine-role-error">
              {err()}
            </div>
          )}
        </Show>

        <Show when={props.worker.policy_refusing}>
          {(r) => (
            <div
              class="rounded-md bg-[var(--sy-amber-soft)] px-2.5 py-1.5 text-[var(--sy-amber)]"
              role="status"
              data-testid="machine-policy-refusing"
            >
              Policy refuses new work: {r().message}
            </div>
          )}
        </Show>

        <details class="rounded-md bg-white/[0.02] px-2.5 py-2" data-testid="machine-policy-section">
          <summary class="text-[var(--sy-text)]">
            Policy: limits, quiet hours, allowed work
          </summary>
          <div class="pt-2">
            <MachinePolicyEditor worker={props.worker} />
          </div>
        </details>

        <div
          class="rounded-md bg-white/[0.02] px-2.5 py-2 space-y-2"
          data-testid="machine-workspace-roots"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="text-[var(--sy-text)] font-medium">Workspace roots</span>
            <span class="fs-10 text-[var(--sy-text-muted)]">Auto-mode sandbox boundary</span>
          </div>
          <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
            Override or add workspace directories on {props.worker.name} (never $HOME, /, or a drive
            root). Auto mode allows edits, sibling checkouts, and safe commands inside the matching
            root.
          </p>
          <Show when={workspaceRoots().length > 0}>
            <div class="flex flex-wrap gap-1.5" data-testid="workspace-root-list">
              <For each={workspaceRoots()}>
                {(root) => (
                  <span
                    class="inline-flex items-center gap-1 rounded bg-[var(--sy-surface-1)] px-2 py-0.5 font-mono-ide fs-10.5 text-[var(--sy-text)]"
                    data-testid="workspace-root-chip"
                  >
                    <span>{root}</span>
                    <button
                      type="button"
                      class="text-[var(--sy-text-muted)] hover:text-[var(--sy-red)] cursor-pointer leading-none"
                      aria-label={`Remove workspace root ${root}`}
                      data-testid="workspace-root-remove"
                      disabled={workspaceRootsBusy()}
                      onClick={() => void removeWorkspaceRoot(root)}
                    >
                      ×
                    </button>
                  </span>
                )}
              </For>
            </div>
          </Show>
          <form class="flex items-center gap-1.5" onSubmit={(e) => void addWorkspaceRoot(e)}>
            <input
              type="text"
              class="sy-field sy-field-sm flex-1 font-mono-ide"
              data-testid="workspace-root-input"
              aria-label="Add a workspace root"
              placeholder={workspaceRootPlaceholder()}
              value={workspaceRootDraft()}
              disabled={workspaceRootsBusy()}
              onInput={(e) => {
                setWorkspaceRootDraft(e.currentTarget.value);
                setWorkspaceRootsError('');
              }}
            />
            <button
              type="submit"
              class="sy-btn sy-btn-sm"
              data-testid="workspace-root-add"
              disabled={workspaceRootsBusy() || !workspaceRootDraft().trim()}
            >
              {workspaceRootsBusy() ? 'Saving…' : 'Add'}
            </button>
          </form>
          <Show when={workspaceRootsError()}>
            {(err) => (
              <div
                role="alert"
                class="fs-10.5 text-[var(--sy-red)]"
                data-testid="workspace-root-error"
              >
                {err()}
              </div>
            )}
          </Show>
          <Show when={detectedWorkspaceRoots().length > 0 || props.worker.facts?.workdir_root}>
            <div
              class="flex flex-wrap items-center gap-1.5 fs-10 text-[var(--sy-text-muted)]"
              data-testid="detected-workspace-roots"
            >
              <span>Detected:</span>
              <Show when={props.worker.facts?.workdir_root}>
                {(wr) => (
                  <span
                    class="rounded bg-white/[0.04] px-1.5 py-0.5 font-mono-ide text-[var(--sy-text-secondary)]"
                    title="Managed Autopilot workdir root"
                  >
                    {wr()}
                  </span>
                )}
              </Show>
              <For each={detectedWorkspaceRoots()}>
                {(d) => (
                  <span class="rounded bg-white/[0.04] px-1.5 py-0.5 font-mono-ide text-[var(--sy-text-secondary)]">
                    ~/{d.path}
                  </span>
                )}
              </For>
            </div>
          </Show>
        </div>

        <HoldsRequests workerId={props.worker.id} />
        <ActionsTimeline workerId={props.worker.id} limit={8} />
      </section>

      {/* How the hub starts syred here, and the last attempt */}
      <Show when={props.worker.launch}>
        {(launch) => (
          <div
            class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-1.5"
            data-testid="worker-launch"
          >
            <div class="flex items-center justify-between gap-2">
              <div class="min-w-0">
                <span class="text-[var(--sy-text-muted)] mr-2">Started by the hub</span>
                <span class="font-mono-ide text-[var(--sy-text)] break-all">{launchLabel()}</span>
              </div>
              <Show when={props.worker.status !== 'online'}>
                <Show
                  when={props.worker.launch_state === 'starting'}
                  fallback={
                    <Tooltip
                      text={
                        launch() === 'ssh'
                          ? 'Install and start syred over ssh again'
                          : 'Start syred on this machine again'
                      }
                    >
                      <button
                        type="button"
                        onClick={() => void app.fleet.retryStart(props.worker.id)}
                        class="sy-btn sy-btn-sm shrink-0"
                        data-testid="worker-launch-retry"
                      >
                        <Icon name="refresh" size={11} />
                        <span>{props.worker.launch_state === 'failed' ? 'Retry' : 'Start'}</span>
                      </button>
                    </Tooltip>
                  }
                >
                  <span
                    class="inline-flex items-center gap-1.5 fs-10.5 text-[var(--sy-text)] shrink-0"
                    data-testid="worker-launch-starting"
                  >
                    <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin" />
                    Starting syred...
                  </span>
                </Show>
              </Show>
            </div>
            <Show when={windowsStart()}>
              {(ws) => (
                <div
                  class="fs-11 text-[var(--sy-text-muted)] break-words"
                  data-testid="worker-windows-start"
                >
                  {ws()}
                </div>
              )}
            </Show>
            <Show when={props.worker.status !== 'online' && props.worker.restart}>
              <div
                class="fs-11 text-[var(--sy-amber)] break-words"
                data-testid="worker-restart-state"
              >
                {restartText()}
              </div>
            </Show>
            <Show
              when={
                props.worker.status !== 'online' &&
                props.worker.launch_state === 'failed' &&
                props.worker.launch_error
              }
            >
              {(err) => (
                <div
                  role="alert"
                  class="rounded-md bg-[var(--sy-red-soft)] px-2.5 py-1.5 fs-11 text-[var(--sy-red)] break-words"
                  data-testid="worker-launch-error"
                >
                  {err()}
                </div>
              )}
            </Show>
          </div>
        )}
      </Show>

      {/* Why syred is not running */}
      <Show when={props.worker.status !== 'online'}>
        <div
          class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-1.5"
          data-testid="worker-daemon-status"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="text-[var(--sy-text-muted)]">Why syred is not running</span>
            <Tooltip text="Ask the machine again">
              <button
                type="button"
                onClick={() => void loadDaemonStatus(props.worker.id, true)}
                class="sy-btn sy-btn-sm shrink-0"
                disabled={daemonStatusBusy()}
                data-testid="worker-daemon-status-ask"
              >
                <Icon name="refresh" size={11} />
                <span>{daemonStatusBusy() ? 'Asking...' : 'Ask again'}</span>
              </button>
            </Tooltip>
          </div>
          <Switch>
            <Match when={daemonStatus()}>
              {(ds) => (
                <>
                  <div
                    class={[
                      'break-words',
                      {
                        'text-[var(--sy-red)]': !!ds().report?.failure,
                        'text-[var(--sy-text-muted)]': !ds().report?.failure,
                      },
                    ]}
                    data-testid="worker-daemon-summary"
                  >
                    {ds().summary}
                  </div>
                  <Show when={(ds().report?.failure?.log_tail?.length ?? 0) > 0}>
                    <div
                      class="font-mono-ide fs-10.5 break-all text-[var(--sy-text-muted)]"
                      data-testid="worker-daemon-log"
                    >
                      <For each={ds().report?.failure?.log_tail ?? []}>
                        {(line) => <div>{line}</div>}
                      </For>
                    </div>
                  </Show>
                </>
              )}
            </Match>
            <Match when={daemonStatusError()}>
              {(err) => (
                <div class="text-[var(--sy-red)] break-words" data-testid="worker-daemon-error">
                  {err()}
                </div>
              )}
            </Match>
            <Match when={daemonStatusBusy()}>
              <div class="text-[var(--sy-text-muted)]">Asking the machine...</div>
            </Match>
          </Switch>
        </div>
      </Show>

      {/* syred version row */}
      <div
        class="flex items-center justify-between gap-2 rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11"
        data-testid="worker-version"
      >
        <div class="min-w-0">
          <span class="text-[var(--sy-text-muted)] mr-2">syred version</span>
          <span class="font-mono-ide text-[var(--sy-text)] break-all">{versionLabel()}</span>
        </div>
        <Show when={versionMismatch()}>
          <Tooltip text={mismatchText()}>
            <span
              class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)] shrink-0"
              data-testid="worker-version-mismatch"
            >
              Differs from hub {app.fleet.controllerVersion()}
            </span>
          </Tooltip>
        </Show>
      </div>

      {/* Clock against the hub's (SYR-Q73K8) */}
      <Show when={props.worker.clock_skew_ms != null}>
        <div
          class="flex items-center justify-between gap-2 rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11"
          data-testid="worker-clock-skew"
        >
          <div class="min-w-0">
            <Tooltip text="This machine's clock against the hub's, measured from the messages syred sends">
              <span class="text-[var(--sy-text-muted)] mr-2">Clock</span>
            </Tooltip>
            <span class="font-mono-ide text-[var(--sy-text)]">{clockSkewLabel()}</span>
          </div>
          <Show when={props.worker.clock_skew_warn}>
            <Tooltip text="Liveness and transfer grants are corrected for it, but logs and other deadlines are not: fix this machine's time sync (NTP, or w32time on Windows)">
              <span
                role="alert"
                class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)] shrink-0"
                data-testid="worker-clock-skew-warn"
              >
                Fix time sync
              </span>
            </Tooltip>
          </Show>
        </div>
      </Show>

      {/* Outbound spool */}
      <Show when={spoolLine()}>
        {(line) => (
          <div
            class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-1.5"
            data-testid="worker-spool"
          >
            <div class="min-w-0">
              <Tooltip text="syred keeps transcripts, task events, statuses, usage and vitals on disk until the hub applied them, so nothing is lost while the hub sleeps">
                <span class="text-[var(--sy-text-muted)] mr-2">Spool</span>
              </Tooltip>
              <span class="font-mono-ide text-[var(--sy-text)] break-words">{line()}</span>
            </div>
            <Show when={props.worker.reconnecting_after_sleep}>
              <div class="text-[var(--sy-text)]" data-testid="worker-reconnecting">
                The hub just woke from sleep: reconnecting…
              </div>
            </Show>
            <Show when={props.worker.spool?.full}>
              <div
                role="alert"
                class="rounded-md bg-[var(--sy-red-soft)] px-2.5 py-1.5 fs-11 text-[var(--sy-red)] break-words"
                data-testid="worker-spool-full"
              >
                Spool full ({props.worker.spool?.full_reason}): vitals and activity are no longer
                kept ({props.worker.spool?.dropped ?? 0} dropped). Transcripts, task events,
                statuses and questions still are.
              </div>
            </Show>
          </div>
        )}
      </Show>

      {/* Live Telemetry Metrics */}
      <Show when={props.worker.metrics}>
        {(m) => (
          <div class="rounded-lg bg-[var(--sy-surface-1)] p-3 space-y-2 fs-11.5">
            <div class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Live Telemetry
            </div>
            <div class="grid grid-cols-2 sm:grid-cols-4 gap-2 font-mono-ide fs-11">
              <div>
                <span class="text-[var(--sy-text-muted)] block fs-10">CPU</span>
                <span class="text-[var(--sy-text)]">{m().cpu_percent.toFixed(0)}%</span>
              </div>
              <div>
                <span class="text-[var(--sy-text-muted)] block fs-10">Memory</span>
                <span class="text-[var(--sy-text)]">
                  {formatMB(m().mem_used_mb)} / {formatMB(m().mem_total_mb)}
                </span>
              </div>
              <Show when={m().disk_total_gb}>
                <div>
                  <span class="text-[var(--sy-text-muted)] block fs-10">Disk Free</span>
                  <span class="text-[var(--sy-text)]">
                    {m().disk_free_gb ?? 0} / {m().disk_total_gb} GB
                  </span>
                </div>
              </Show>
              <div>
                <span class="text-[var(--sy-text-muted)] block fs-10">Load Avg</span>
                <span class="text-[var(--sy-text)]">{m().loadavg.toFixed(2)}</span>
              </div>
              <div>
                <span class="text-[var(--sy-text-muted)] block fs-10">Open Ports</span>
                <span class="text-[var(--sy-text)]">
                  {ports() === null ? '…' : ports()!.length}
                </span>
              </div>
            </div>
          </div>
        )}
      </Show>

      {/* What uses the machine: agents vs other, per session, history (SYR-V2GGM) */}
      <MachineResources worker={props.worker} />

      <Show when={(ports()?.length ?? 0) > 0}>
        <div
          class="rounded-lg bg-[var(--sy-surface-1)] p-3 space-y-1.5 fs-11.5"
          data-testid="machine-ports"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Listening ports
            </span>
            <Tooltip text="Listed on the machine when Details opens, then every 5 minutes">
              <span class="fs-10 text-[var(--sy-text-muted)]">{portsNote()}</span>
            </Tooltip>
          </div>
          <ul class="m-0 p-0 list-none flex flex-wrap gap-1.5 font-mono-ide">
            <For each={ports() ?? []} keyed={(p) => p.port}>
              {(p) => (
                <li class="rounded bg-[var(--sy-raised)] px-1.5 py-0.5 text-[var(--sy-text)]">
                  {p().port}
                  <Show when={p().process}>
                    {(proc) => <span class="text-[var(--sy-text-muted)]"> {proc()}</span>}
                  </Show>
                </li>
              )}
            </For>
          </ul>
        </div>
      </Show>

      {/* How syred reaches the hub; only an outbound machine has a credential */}
      <div
        class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11"
        data-testid="worker-transport"
      >
        <span class="text-[var(--sy-text-muted)] mr-2">Transport</span>
        <span class="font-mono-ide text-[var(--sy-text)]">{transport()}</span>
        <div class="text-[var(--sy-text-muted)] mt-1">{transportHintText()}</div>
      </div>

      <Show when={transport() === 'outbound'}>
        <MachineCredential worker={props.worker} />
      </Show>

      {/* Cached Machine Facts */}
      <Show when={props.worker.facts}>
        {(f) => (
          <div class="rounded-lg bg-[var(--sy-surface-1)] p-3 space-y-2 fs-11.5">
            <div class="flex items-center justify-between">
              <span class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Machine Facts
              </span>
              <span class="font-mono-ide fs-10 text-[var(--sy-text-muted)]">
                {f().virtualization || props.worker.isolation}
              </span>
            </div>
            <div class="grid grid-cols-1 sm:grid-cols-2 gap-1.5 fs-11">
              <Show when={f().os_name || f().os_version}>
                <div class="truncate">
                  <span class="text-[var(--sy-text-muted)]">OS: </span>
                  <span class="text-[var(--sy-text)]">{osText(props.worker)}</span>
                </div>
              </Show>
              <Show when={f().cpu_model || f().cpu_cores}>
                <div class="truncate">
                  <span class="text-[var(--sy-text-muted)]">CPU: </span>
                  <span class="text-[var(--sy-text)]">
                    {f().cpu_cores}c {f().cpu_model}
                  </span>
                </div>
              </Show>
              <Show when={diskText(props.worker)}>
                <div>
                  <span class="text-[var(--sy-text-muted)]">Disk: </span>
                  <span class="font-mono-ide text-[var(--sy-text)]">{diskText(props.worker)}</span>
                </div>
              </Show>
              <Show when={f().ram_total_mb}>
                <div>
                  <span class="text-[var(--sy-text-muted)]">RAM / Swap: </span>
                  <span class="font-mono-ide text-[var(--sy-text)]">
                    {formatMB(f().ram_total_mb)} / {formatMB(f().swap_total_mb)}
                  </span>
                </div>
              </Show>
              <Show when={f().guardrail_mode}>
                {(mode) => (
                  <div
                    class="truncate"
                    data-testid="machine-guardrails"
                    title="Agent work may use RAM down to the survival reserve; the newest session is shed if the machine drops below it."
                  >
                    <span class="text-[var(--sy-text-muted)]">Guardrails: </span>
                    <span class="text-[var(--sy-text)]">{guardrailLabel(mode())}</span>
                    <span class="text-[var(--sy-text-muted)]">
                      {' '}
                      ({f().guardrail_mode_source}, {f().guardrail_mechanism}) · reserve{' '}
                    </span>
                    <span class="font-mono-ide text-[var(--sy-text)]">
                      {formatMB(f().survival_reserve_mb || 0)}
                    </span>
                  </div>
                )}
              </Show>
            </div>
            <Show when={toolEntries().length > 0}>
              <div class="flex flex-wrap gap-1 pt-1">
                <For each={toolEntries()}>
                  {(entry) => (
                    <span class="rounded bg-[var(--sy-surface-well)] px-1.5 py-0.5 fs-10 font-mono-ide text-[var(--sy-text-secondary)]">
                      {entry.name}
                      <Show when={entry.version}>
                        {(v) => <span class="text-[var(--sy-text-muted)]"> {v()}</span>}
                      </Show>
                    </span>
                  )}
                </For>
              </div>
            </Show>
          </div>
        )}
      </Show>

      {/* Terminal Shell Default */}
      <Show when={availableShells().length > 0}>
        <div
          class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11.5 space-y-1.5"
          data-testid="machine-shell-section"
        >
          <div class="flex items-center justify-between gap-3">
            <div>
              <label
                for="machine-default-shell"
                class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] block"
              >
                Default Terminal Shell
              </label>
              <span class="fs-11 text-[var(--sy-text-muted)]">
                Used when opening a new terminal on this machine.
              </span>
            </div>
            <select
              id="machine-default-shell"
              data-testid="machine-default-shell"
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-2.5 py-1.5 fs-12 text-[var(--sy-text)] focus:outline-none focus-visible:bg-[var(--sy-focus-bg)] disabled:opacity-50"
              disabled={savingShell()}
              value={props.worker.default_shell || ''}
              onChange={(e) => void onDefaultShellChange(e.currentTarget.value)}
            >
              <option value="" selected={!(props.worker.default_shell || '')}>
                Automatic
              </option>
              <For each={availableShells()}>
                {(sh) => (
                  <option value={sh.id} selected={sh.id === (props.worker.default_shell || '')}>
                    {sh.label}
                  </option>
                )}
              </For>
            </select>
          </div>
          <Show when={hasGitBash()}>
            <div class="flex items-center justify-between gap-3 pt-2 border-t border-[var(--sy-border-subtle)]">
              <div>
                <label
                  for="machine-agents-use-git-bash"
                  class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] block"
                >
                  Agents use Git Bash
                </label>
                <span class="fs-11 text-[var(--sy-text-muted)]">
                  Point supported Windows agent CLIs (Claude, Grok) at Git Bash instead of
                  PowerShell.
                </span>
              </div>
              <input
                id="machine-agents-use-git-bash"
                type="checkbox"
                data-testid="machine-agents-use-git-bash"
                class="h-4 w-4 rounded accent-[var(--sy-blue)] cursor-pointer disabled:opacity-50"
                disabled={savingGitBash()}
                checked={agentsUseGitBash()}
                onChange={(e) => void onAgentsUseGitBashChange(e.currentTarget.checked)}
              />
            </div>
          </Show>
          <Show when={shellError()}>
            {(err) => (
              <div role="alert" class="fs-11 text-[var(--sy-red)]">
                {err()}
              </div>
            )}
          </Show>
        </div>
      </Show>

      {/* Installed Agents */}
      <div class="space-y-1.5">
        <div class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
          Installed Agents
        </div>
        <div class="flex flex-wrap gap-1.5">
          <For each={props.worker.agents}>
            {(a) => (
              <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-surface-1)] px-2 py-1 fs-11 font-mono-ide text-[var(--sy-text)]">
                <Icon name={a} size={11} />
                <span>{a}</span>
              </span>
            )}
          </For>
        </div>
      </div>

      {/* Inline Remove Confirmation or Footer Actions */}
      <Show
        when={confirmRemove()}
        fallback={
          <div class="flex items-center justify-between gap-2 pt-2 border-t border-[var(--sy-border-subtle)]">
            <button
              type="button"
              onClick={() => setConfirmRemove(true)}
              class="sy-btn sy-btn-sm sy-btn-danger"
            >
              <Icon name="trash" size={12} />
              <span>Remove Machine</span>
            </button>

            <div class="flex items-center gap-2">
              <Show
                when={props.worker.status === 'online'}
                fallback={
                  <button
                    type="button"
                    onClick={() => props.onClose()}
                    class="sy-btn sy-btn-soft"
                  >
                    Close
                  </button>
                }
              >
                <Tooltip text="Open a shell in the home folder on this machine">
                  <button
                    type="button"
                    data-testid="machine-terminal"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    onClick={() => props.onStartTerminal?.(props.worker)}
                  >
                    <Icon name="shell" size={12} />
                    <span>Terminal</span>
                  </button>
                </Tooltip>
                <button
                  type="button"
                  onClick={() => props.onStartChat?.(props.worker)}
                  class="sy-btn sy-btn-primary"
                >
                  <Icon name="orchestrator" size={12} />
                  <span>New Chat</span>
                </button>
              </Show>
            </div>
          </div>
        }
      >
        <div class="rounded-lg bg-[var(--sy-red-soft)] p-3.5 space-y-3">
          <div class="space-y-1">
            <div class="fs-12.5 font-semibold text-[var(--sy-red)]">
              Are you sure you want to remove &quot;{props.worker.name}&quot;?
            </div>
            <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)] leading-relaxed">
              This uninstalls its <code class="font-mono-ide">syred</code> daemon (its service, and
              the agent hooks unless another syred on the same account still uses them) and removes
              its saved spaces and repo links. Task history is preserved. The result appears in the
              audit log.
            </p>
          </div>
          <Show when={removeError()}>
            {(err) => <div class="fs-11.5 text-[var(--sy-red)]">{err()}</div>}
          </Show>
          <div class="flex items-center justify-end gap-2">
            <button
              type="button"
              onClick={() => setConfirmRemove(false)}
              disabled={removing()}
              class="sy-btn sy-btn-sm sy-btn-soft"
            >
              Cancel
            </button>
            <button
              type="button"
              onClick={() => void confirmDeleteMachine()}
              disabled={removing()}
              class="rounded-md bg-[var(--sy-red)] hover:opacity-90 disabled:opacity-50 px-3.5 py-1.5 fs-11.5 font-medium text-white transition cursor-pointer"
            >
              {removing() ? 'Removing...' : 'Yes, Remove Machine'}
            </button>
          </div>
        </div>
      </Show>
    </ModalDialog>
  );
}

export default MachineDetailModal;
