import { useInRouter, useNavigate, useParams } from '@solidjs/router';
import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import {
  type ActivityNode,
  type LoadHistory,
  MACHINE_HISTORY_RETENTION,
  type SubagentState,
  agentStateOfNode,
} from '../../core/models/activity.models';
import type { Worker } from '../../core/models/syre.models';
import { isVersionMismatch } from '../../core/models/version';
import { routeSid } from '../../core/routing/sid-links';
import { taskTitle } from '../../core/state/activity-logic';
import { admissionWord } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import { ActivitySpinner, LoadAvatar } from '../../shared/ActivitySpinner';
import { CapacityBar, formatGB } from '../../shared/CapacityBar';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { Collapse } from '../../shared/motion/Collapse';
import { PresenceList } from '../../shared/motion/PresenceList';
import { onRadioGroupKey, radioTabIndex } from '../../shared/SegmentedRadio';
import { ShareDial } from '../../shared/ShareDial';
import { SpinnerLegend } from '../../shared/SpinnerLegend';
import {
  SPINNER_LABEL_COLORS,
  SPINNER_WORDS,
  epochMs,
  loadTextColor,
  spinnerMachine,
} from '../../shared/spinner-logic';
import { Tooltip } from '../../shared/Tooltip';
import {
  LOAD_RANGES,
  LOAD_STRIP_POINTS,
  type LoadRange,
  MACHINE_ROLES,
  type MachineRow,
  type MachineSession,
  type ShellRow,
  askAvailability,
  clockSkewNote,
  describeStrip,
  loadStrip,
  machineRole,
  machineRows,
  offlineText,
  policyBadge,
  providerDirectiveLines,
  queueReasons,
  roleBadge,
  shellChip,
  shellRows,
  shortAge,
  spoolNote,
  stripTicks,
  subagentChip,
  subagentText,
  transportHint,
  transportIcon,
  transportLabel,
} from './fleet-logic';
import './FleetView.css';

const WAKE_REASON = 'Keep Awake from the Syre dashboard';

function wakeOn(w: Worker): boolean {
  return w.wake_lock?.desired ?? !!w.wake_lock?.active;
}

function wakeTip(w: Worker): string {
  const wl = w.wake_lock;
  if (wl?.active) {
    return `${w.name} is kept awake${wl.method ? ` (${wl.method})` : ''}; press to let it sleep`;
  }
  if (wakeOn(w)) {
    return wl?.error
      ? `Couldn't keep ${w.name} awake: ${wl.error}`
      : `Asking ${w.name} to stay awake…`;
  }
  return `Keep ${w.name} from sleeping while you're away`;
}

function machineOf(r: MachineRow) {
  return spinnerMachine(r.w.name, r.load, r.w.os);
}

function loadColor(r: MachineRow): string {
  return loadTextColor(r.load ? r.load.score : null);
}

function roleHint(w: Worker): string {
  const r = machineRole(w);
  return MACHINE_ROLES.find((x) => x.id === r)?.hint ?? '';
}

function subState(a: ActivityNode): SubagentState {
  return agentStateOfNode(a.state);
}

function machineRamTotal(w: Worker): number {
  return w.metrics?.mem_total_mb ?? w.headroom?.total_ram_mb ?? w.facts?.ram_total_mb ?? 0;
}

function machineSyreRam(w: Worker): number {
  let sum = 0;
  for (const s of w.metrics?.load?.sessions ?? []) {
    if (s.task_id || s.chat_id) sum += s.rss_mb ?? 0;
  }
  return sum;
}

function machineReservedRam(w: Worker): number {
  if (!w.headroom) return 0;
  return w.headroom.survival_reserve_mb + (w.headroom.policy_reserve_mb ?? 0);
}

function machineBarTone(w: Worker): 'normal' | 'warn' | 'danger' {
  const st = w.admission?.state;
  if (st === 'cooling_down' || st === 'full') return 'danger';
  if (st === 'holding' || st === 'pacing' || st === 'paused') return 'warn';
  return 'normal';
}

function admissionLabel(w: Worker): string {
  if (w.drained) return 'drained';
  return admissionWord(w) || 'accepting';
}

function machineCapacityChip(w: Worker, activeCount: number): string {
  const active = Math.max(activeCount, w.active_tasks ?? 0);
  const ramFree = w.headroom ? formatGB(Math.max(0, w.headroom.ram_mb)) : null;
  const st = w.drained ? 'drained' : (w.admission?.state ?? 'accepting');
  const activePart = `${active} active`;
  if (st === 'accepting') {
    return `${activePart}${ramFree ? ` · ${ramFree} free` : ''}`;
  }
  return `${admissionLabel(w)} · ${activePart}${ramFree ? ` · ${ramFree} free` : ''}`;
}

/**
 * 3 Fleet, machines first (signed-off design): each row is a machine (load avatar, name,
 * spec, state badge, load word and cause, Drain / Suspend / Details) with the sessions
 * running on it as cards (the same spinner, the agent's mark in the centre since the row is
 * the machine), its load and active sessions, and its load strip over the chosen range (12 h
 * default, 24 h, 3 days, 1 week; from the hub's load history). Below: the queue and why
 * each task is waiting.
 */
export function FleetView() {
  const app = useApp();
  const inRouter = useInRouter();
  const params = inRouter ? useParams<{ sid?: string }>() : ({} as { sid?: string });
  const routerNavigate = inRouter ? useNavigate() : null;

  const navigateTo = (path: string) => {
    if (routerNavigate) {
      routerNavigate(path);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', path);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
  };

  let hostEl: HTMLDivElement | undefined;

  const selectedSid = createMemo(() => routeSid(params.sid ?? ''));
  const selectedWorker = createMemo(() => {
    const sid = selectedSid();
    return sid ? (app.fleet.workers().find((w) => w.sid === sid || w.id === sid) ?? null) : null;
  });
  const missingSid = createMemo(() =>
    selectedSid() && app.ui.fleetLoaded() && !selectedWorker() ? selectedSid() : '',
  );

  const [range, setRange] = createSignal<LoadRange>('12h');
  const [now, setNow] = createSignal(Date.now());
  /** A faster clock for shell and sub-agent ages (the rows tick while a command runs). */
  const [clock, setClock] = createSignal(Date.now());
  const [history, setHistory] = createSignal<LoadHistory | null>(null);
  const [wakeError, setWakeError] = createSignal('');
  /** Per-session result of the last cleanup action (keyed by session key). */
  const [notes, setNotes] = createSignal<Record<string, { text: string; error: boolean }>>({});
  const [pending, setPending] = createSignal<Record<string, boolean>>({});

  const rangeTitle = createMemo(() => LOAD_RANGES.find((r) => r.id === range())!.title);
  /** How long machine history is kept, in plain words (tooltip on the range label). */
  const retention = createMemo(() => history()?.retention || MACHINE_HISTORY_RETENTION);
  const wakeCapable = createMemo(() => app.fleet.workers().some((w) => w.status === 'online'));
  const allAwake = createMemo(() => {
    const able = app.fleet.workers().filter((w) => w.status === 'online');
    return able.length > 0 && able.every((w) => wakeOn(w));
  });

  const providerLines = createMemo(() => providerDirectiveLines(app.fleet.directives(), now()));

  const rows = createMemo(() =>
    machineRows({
      workers: app.fleet.workers(),
      tasks: app.fleet.tasks(),
      groups: app.work.projectGroups(),
      items: app.work.byId(),
      allItems: app.work.items(),
      load: app.fleet.loadByWorker(),
      now: now(),
      directives: app.fleet.directives(),
      terminalActivity: (id) => app.work.taskActivity(id),
    }),
  );

  const strips = createMemo(() => {
    const h = history();
    const title = rangeTitle();
    const out: Record<string, { cells: ReturnType<typeof loadStrip>; label: string }> = {};
    for (const w of app.fleet.workers()) {
      const cells = loadStrip(h, w.id);
      out[w.id] = { cells, label: describeStrip(w.name, cells, title) };
    }
    return out;
  });

  const ticks = createMemo(() => {
    const h = history();
    const r = range();
    const end = h ? Date.parse(h.end) : now();
    const start = h ? Date.parse(h.start) : end - LOAD_RANGES.find((x) => x.id === r)!.ms;
    return stripTicks(start, end, r);
  });

  const queue = createMemo(() =>
    queueReasons(app.fleet.tasks(), app.fleet.workers(), (t) => taskTitle(t).text),
  );

  const fleetCap = createMemo(() => app.fleet.fleetCapacity());

  const loadHistory = async (r: LoadRange, isCancelled: () => boolean) => {
    try {
      const h = await app.api.getLoadHistory(r, LOAD_STRIP_POINTS);
      if (!isCancelled()) setHistory(h);
    } catch {
      // No history (hub unreachable): the strip shows "no data".
      if (!isCancelled()) setHistory(null);
    }
  };

  // Load history: on range change and every minute.
  createEffect(
    () => ({ r: range(), tick: now() }),
    ({ r }) => {
      let cancelled = false;
      void loadHistory(r, () => cancelled);
      return () => {
        cancelled = true;
      };
    },
  );

  onSettled(() => {
    const t = setInterval(() => setNow(Date.now()), 60_000);
    const c = setInterval(() => setClock(Date.now()), 5_000);
    return () => {
      clearInterval(t);
      clearInterval(c);
    };
  });

  // /fleet/<sid> scrolls that machine into view once the fleet rows have rendered.
  createEffect(
    () => ({ w: selectedWorker(), count: rows().length }),
    ({ w }) => {
      if (!w || !hostEl) return;
      const escaped =
        typeof CSS !== 'undefined' && typeof CSS.escape === 'function' ? CSS.escape(w.sid) : w.sid;
      hostEl.querySelector(`[data-machine="${escaped}"]`)?.scrollIntoView({ block: 'nearest' });
    },
  );

  const versionMismatch = (w: Worker): string => {
    const hub = app.fleet.controllerVersion();
    return isVersionMismatch(hub, w.version)
      ? `Version mismatch: ${w.name} runs syred ${w.version}, hub is ${hub}`
      : '';
  };

  const setWake = async (w: Worker, on: boolean) => {
    setWakeError('');
    try {
      await app.api.setWorkerWakeLock(w.id, on, WAKE_REASON);
    } catch (e) {
      setWakeError(`Could not update ${w.name}: ${e instanceof Error ? e.message : String(e)}`);
    }
  };

  const setWakeAll = async (on: boolean) => {
    setWakeError('');
    try {
      await app.api.setFleetWakeLock(on, WAKE_REASON);
    } catch (e) {
      setWakeError(
        `Could not ${on ? 'enable' : 'disable'} Keep awake: ${e instanceof Error ? e.message : String(e)}`,
      );
    }
  };

  const select = (w: Worker) => {
    navigateTo(
      selectedWorker()?.id === w.id ? '/fleet' : `/fleet/${encodeURIComponent(w.sid)}`,
    );
  };

  const clearSelection = () => {
    navigateTo('/fleet');
  };

  const openSession = (s: MachineSession) => {
    if (s.item) app.ui.openInWork(s.item);
  };

  const ageOf = (since: string): string => {
    const t = epochMs(since);
    return t ? shortAge(clock() - t) : ''; // never an age from an unknown start
  };
  const isBusy = (key: string): boolean => !!pending()[key];

  const note = (key: string, text: string, error = false) => {
    setNotes((n) => ({ ...n, [key]: { text, error } }));
  };

  const shellAction = async (
    s: MachineSession,
    action: 'kill' | 'ask',
    shells: ShellRow[],
  ) => {
    setPending((p) => ({ ...p, [s.key]: true }));
    try {
      return await app.api.shellAction(
        s.kind,
        s.id,
        action,
        shells.map((x) => ({ pid: x.pid, started_at: x.startedAt })),
      );
    } catch (e) {
      note(s.key, e instanceof Error ? e.message : String(e), true);
      return null;
    } finally {
      setPending((p) => ({ ...p, [s.key]: false }));
    }
  };

  /** Ask the session's agent to stop shells (all of them with an empty list). */
  const ask = async (s: MachineSession, shells: ShellRow[]) => {
    const res = await shellAction(s, 'ask', shells);
    if (res) {
      const what = shells.length === 1 ? shells[0].text : 'its shells';
      note(
        s.key,
        res.delivery === 'after_turn'
          ? `The agent will be asked to stop ${what} when its turn ends.`
          : `Asked the agent to stop ${what}.`,
      );
    }
  };

  /** Kill shells (all of them with an empty list) after a confirmation. */
  const kill = async (s: MachineSession, shells: ShellRow[]) => {
    const n = shells.length || s.detail?.shells || 0;
    const what =
      shells.length === 1
        ? `${shells[0].text} (pid ${shells[0].pid})`
        : `all ${n} shells`;
    const confirmed = await app.confirmDialog.confirm({
      title: 'Kill process?',
      message: `Kill ${what} of “${s.title}” and every process it started?`,
      confirmLabel: 'Kill',
      danger: true,
    });
    if (!confirmed) return;
    const res = await shellAction(s, 'kill', shells);
    if (res) {
      note(
        s.key,
        shells.length === 1
          ? `Killing ${shells[0].text}…`
          : `Killing ${res.shells} shells…`,
      );
    }
  };

  return (
    <div
      ref={(el) => {
        hostEl = el;
      }}
      class="sy-fleet-host block h-full overflow-y-auto"
    >
      <div class="px-4 py-3 flex flex-col gap-2.5 max-w-[1500px]">
        <div class="flex flex-wrap items-center gap-2.5 fs-12.5">
          <h2
            id="sy-fleet-machines"
            class="m-0 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]"
          >
            Machines · {rows().length}
          </h2>
          <span class="hidden lg:inline text-[var(--sy-text-secondary)]">
            Each row is a machine, with the project work running on it.
          </span>
          <span class="flex-1" />
          <Tooltip text={retention()}>
            <span
              class="text-[var(--sy-text-secondary)] cursor-help underline decoration-dotted decoration-[var(--sy-text-muted)] underline-offset-2"
              id="sy-load-range-label"
              data-testid="load-retention"
            >
              Load over the last
            </span>
          </Tooltip>
          <div
            class="inline-flex gap-1"
            role="radiogroup"
            aria-labelledby="sy-load-range-label"
            onKeyDown={(ev) =>
              onRadioGroupKey(
                ev,
                LOAD_RANGES.map((r) => r.id),
                range(),
                setRange,
              )
            }
          >
            <For each={LOAD_RANGES}>
              {(r, i) => (
                <button
                  type="button"
                  role="radio"
                  tabindex={radioTabIndex(range() === r.id, i(), true)}
                  class={[
                    'sy-btn sy-btn-sm sy-btn-soft',
                    {
                      '!bg-[var(--sy-blue-soft)] !text-[var(--sy-blue)]': range() === r.id,
                    },
                  ]}
                  aria-checked={range() === r.id ? 'true' : 'false'}
                  data-range={r.id}
                  onClick={() => setRange(r.id)}
                >
                  {r.label}
                </button>
              )}
            </For>
          </div>
          <span class="ml-1 inline-flex">
            <SpinnerLegend />
          </span>
          <Show when={wakeCapable()}>
            <Tooltip text="Keep every machine awake (caffeinate on macOS, systemd-inhibit on Linux, the Windows execution state), including machines that connect later">
              <button
                type="button"
                class={[
                  'sy-btn sy-btn-sm sy-btn-soft ml-1',
                  { 'text-[var(--sy-amber)]': allAwake() },
                ]}
                data-testid="keep-awake-all"
                aria-pressed={allAwake() ? 'true' : 'false'}
                onClick={() => void setWakeAll(!allAwake())}
              >
                <Icon name="coffee" size={12} />
                {allAwake() ? 'All awake' : 'Keep all awake'}
              </button>
            </Tooltip>
          </Show>
          <Tooltip text="Every machine with its specs and labels; groups">
            <button
              type="button"
              class="sy-btn sy-btn-sm ml-1"
              data-testid="fleet-open-machines"
              onClick={() => app.ui.openMachines()}
            >
              <Icon name="server" size={12} />
              Machines
            </button>
          </Tooltip>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            data-testid="fleet-add-machine"
            onClick={() => app.ui.openMachines('add')}
          >
            <Icon name="plus" size={12} />
            Add machine
          </button>
        </div>

        <Show when={fleetCap()}>
          {(cap) => (
            <section
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3.5 py-2.5 flex flex-wrap items-center gap-x-4 gap-y-2 fs-12"
              aria-label="Fleet capacity"
              data-testid="fleet-capacity-bar"
            >
              <div class="flex items-center gap-2.5 min-w-[240px] flex-1 max-w-[440px]">
                <span aria-hidden="true" class="inline-flex shrink-0">
                  <LoadAvatar machine={spinnerMachine('Fleet', cap().load)} size={22} />
                </span>
                <span class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)] shrink-0">
                  Fleet pool
                </span>
                <CapacityBar
                  class="flex-1"
                  totalMB={cap().ram_total_mb}
                  usedMB={cap().ram_used_mb}
                  syreMB={cap().ram_syre_mb}
                  reservedMB={cap().ram_reserved_mb}
                  freeMB={cap().ram_allocatable_free_mb}
                  tone={
                    cap().bottleneck === 'ram' || cap().bottleneck === 'cooldown'
                      ? 'danger'
                      : cap().bottleneck !== 'none'
                        ? 'warn'
                        : 'normal'
                  }
                />
              </div>
              <span class="font-mono-ide text-[var(--sy-text)]" data-testid="fleet-capacity-summary">
                {cap().active_sessions} active
                <Show when={cap().load}>
                  {(fl) => (
                    <>
                      {' · '}
                      <span style={{ color: loadTextColor(fl().score) }}>
                        {fl().level} {Math.round(fl().score * 100)}%
                      </span>
                    </>
                  )}
                </Show>
              </span>
              <Show when={cap().ram_total_mb > 0}>
                <span class="text-[var(--sy-text-secondary)] font-mono-ide fs-11.5">
                  RAM {formatGB(cap().ram_allocatable_free_mb)} / {formatGB(cap().ram_total_mb)}{' '}
                  free
                  <Show when={cap().cpu_total_cores > 0}>
                    {' '}
                    · CPU {cap().cpu_free_cores} / {cap().cpu_total_cores}c free
                  </Show>
                </span>
              </Show>
              <Show when={cap().bottleneck !== 'none' && cap().bottleneck_summary}>
                <span class="sy-badge" data-badge="DIRECTIVE" data-testid="fleet-bottleneck">
                  {cap().bottleneck_summary}
                </span>
              </Show>
            </section>
          )}
        </Show>

        <Show when={providerLines().length > 0}>
          <div class="flex flex-wrap gap-1.5" data-testid="fleet-provider-directives">
            <For each={providerLines()}>
              {(line) => (
                <span class="sy-badge" data-badge="DIRECTIVE" data-testid="fleet-provider-line">
                  {line}
                </span>
              )}
            </For>
          </div>
        </Show>

        <Show when={wakeError()}>
          {(err) => (
            <p
              role="alert"
              class="m-0 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
            >
              {err()}
            </p>
          )}
        </Show>

        <Show when={missingSid()}>
          {(missing) => (
            <div
              class="flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3 py-2 fs-12.5 text-[var(--sy-text-secondary)]"
              role="status"
              data-testid="fleet-not-found"
            >
              <span>No machine {displayId(missing())} here (it may have been removed).</span>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                onClick={clearSelection}
              >
                Show all machines
              </button>
            </div>
          )}
        </Show>

        <Show
          when={rows().length > 0}
          fallback={
            <p class="fs-12.5 text-[var(--sy-text-muted)]" data-testid="fleet-machines">
              No machines yet. Add this machine or one over SSH to start.
            </p>
          }
        >
          <div
            class="flex flex-col gap-2.5"
            role="list"
            aria-labelledby="sy-fleet-machines"
            data-testid="fleet-machines"
          >
            <For each={rows()}>
              {(r) => (
                <section
                  role="listitem"
                  class={[
                    'sy-machine',
                    {
                      'sy-machine-selected': selectedWorker()?.id === r.w.id,
                      'sy-machine-off': r.w.status !== 'online',
                    },
                  ]}
                  aria-labelledby={`sy-m-${r.w.id}`}
                  data-machine={r.w.sid}
                >
                  <div class="flex gap-3 items-start min-w-0">
                    <LoadAvatar
                      machine={machineOf(r)}
                      size={44}
                      shape="square"
                      osMark={true}
                    />
                    <div class="sy-minfo min-w-0 flex-1 flex flex-col gap-[3px]">
                      {/* The name gets the room: badges wrap under it rather than cut it off. */}
                      <div class="sy-mtitle">
                        <h3
                          class="sy-mname m-0 min-w-0 max-w-full fs-14 font-semibold"
                          id={`sy-m-${r.w.id}`}
                        >
                          <button
                            type="button"
                            class="sy-focusable rounded-sm text-left"
                            aria-current={selectedWorker()?.id === r.w.id ? 'true' : undefined}
                            onClick={() => select(r.w)}
                          >
                            {r.w.name}
                          </button>
                        </h3>
                        <span class="sy-mbadges">
                          <span class="sy-badge" data-badge={r.badge}>
                            {r.badge}
                          </span>
                          <Tooltip text={`${transportLabel(r.w)}: ${transportHint(r.w)}`}>
                            <span
                              class="sy-badge sy-transport"
                              role="img"
                              data-testid="machine-transport"
                              data-transport={transportLabel(r.w)}
                              aria-label={`transport ${transportLabel(r.w)}`}
                            >
                              <Icon name={transportIcon(r.w)} size={10} />
                              <span class="sy-transport-label" data-testid="transport-label">
                                {transportLabel(r.w)}
                              </span>
                            </span>
                          </Tooltip>
                          <Show when={versionMismatch(r.w)}>
                            {(noteText) => (
                              <Tooltip text={noteText()}>
                                <span
                                  class="sy-badge"
                                  data-badge="VERSION"
                                  role="img"
                                  data-testid="version-mismatch-badge"
                                  aria-label={noteText()}
                                >
                                  VERSION
                                </span>
                              </Tooltip>
                            )}
                          </Show>
                          <Show when={r.w.policy_refusing}>
                            {(pr) => (
                              <Tooltip text={`Policy refuses new work: ${pr().message}`}>
                                <span
                                  class="sy-badge"
                                  data-badge="POLICY"
                                  data-testid="policy-refusing-badge"
                                >
                                  {policyBadge(pr().rule)}
                                </span>
                              </Tooltip>
                            )}
                          </Show>
                          <Show when={roleBadge(r.w)}>
                            {(rb) => (
                              <Tooltip text={roleHint(r.w)}>
                                <span class="sy-badge" data-badge="ROLE" data-testid="role-badge">
                                  {rb()}
                                </span>
                              </Tooltip>
                            )}
                          </Show>
                          <For each={r.directiveBadges}>
                            {(b) => (
                              <span
                                class="sy-badge"
                                data-badge="DIRECTIVE"
                                data-testid="directive-badge"
                              >
                                {b.text}
                              </span>
                            )}
                          </For>
                        </span>
                      </div>

                      <div class="fs-12 text-[var(--sy-text-secondary)] truncate">{r.spec}</div>

                      <div class="flex flex-wrap items-center gap-1.5">
                        <span
                          class="fs-12"
                          style={{ color: loadColor(r) }}
                          data-testid="machine-load"
                        >
                          {r.loadText}
                        </span>
                        <ShareDial
                          worker={r.w}
                          onPatchShare={(id, patch) =>
                            app.api.patchWorkerShare(id, patch).then(() => undefined)
                          }
                        />
                      </div>

                      <Show when={r.w.status === 'online' && machineRamTotal(r.w) > 0}>
                        <div class="flex items-center gap-2 mt-0.5">
                          <CapacityBar
                            class="flex-1 max-w-[200px]"
                            compact={true}
                            totalMB={machineRamTotal(r.w)}
                            usedMB={r.w.metrics?.mem_used_mb ?? 0}
                            syreMB={machineSyreRam(r.w)}
                            reservedMB={machineReservedRam(r.w)}
                            freeMB={r.w.headroom?.ram_mb}
                            boostActive={!!r.w.share?.boost_active}
                            tone={machineBarTone(r.w)}
                          />
                          <Tooltip text={r.w.admission?.reason || 'Ready to admit new work'}>
                            <span
                              class={[
                                'fs-11 font-mono-ide',
                                {
                                  'text-[var(--sy-green)]': r.w.admission?.state === 'accepting',
                                  'text-[var(--sy-amber)]':
                                    r.w.admission?.state === 'pacing' ||
                                    r.w.admission?.state === 'holding' ||
                                    r.w.admission?.state === 'paused',
                                  'text-[var(--sy-red)]':
                                    r.w.admission?.state === 'cooling_down' ||
                                    r.w.admission?.state === 'full',
                                },
                              ]}
                              data-testid="machine-admission-badge"
                            >
                              {admissionLabel(r.w)}
                            </span>
                          </Tooltip>
                        </div>
                      </Show>

                      <div class="flex flex-wrap gap-1 mt-1">
                        <Show when={r.w.status === 'online'}>
                          <Tooltip text={`Open a shell on ${r.w.name}`}>
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              data-testid={`machine-terminal-${r.w.sid}`}
                              onClick={() => app.ui.openTerminal(r.w.id)}
                            >
                              <Icon name="shell" size={11} />
                              Terminal
                            </button>
                          </Tooltip>
                          <Tooltip
                            text={
                              r.w.drained
                                ? 'Accept new work again'
                                : 'Finish what runs, accept no new work'
                            }
                          >
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              disabled={app.control.isBusy(r.w.id)}
                              onClick={() => void app.control.setDrained(r.w.id, !r.w.drained)}
                            >
                              {r.w.drained ? 'Undrain' : 'Drain'}
                            </button>
                          </Tooltip>
                          <Show
                            when={r.suspended && !r.running}
                            fallback={
                              <Tooltip text="Freeze every session on this machine (nothing is lost)">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm"
                                  disabled={app.control.isBusy(r.w.id) || !r.running}
                                  onClick={() =>
                                    void app.control.workerBulk(r.w.id, 'suspend-all')
                                  }
                                >
                                  Suspend
                                </button>
                              </Tooltip>
                            }
                          >
                            <Tooltip text="Resume every suspended session on this machine">
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm"
                                disabled={app.control.isBusy(r.w.id)}
                                onClick={() => void app.control.workerBulk(r.w.id, 'resume-all')}
                              >
                                Resume
                              </button>
                            </Tooltip>
                          </Show>
                          <Tooltip text={wakeTip(r.w)}>
                            <button
                              type="button"
                              class={[
                                'sy-btn sy-btn-sm',
                                { 'text-[var(--sy-amber)]': wakeOn(r.w) },
                              ]}
                              aria-pressed={wakeOn(r.w) ? 'true' : 'false'}
                              data-testid={`keep-awake-${r.w.sid}`}
                              onClick={() => void setWake(r.w, !wakeOn(r.w))}
                            >
                              <Icon name="coffee" size={11} />
                              {wakeOn(r.w)
                                ? r.w.wake_lock?.active
                                  ? 'Awake'
                                  : 'Waking…'
                                : 'Keep awake'}
                            </button>
                          </Tooltip>
                        </Show>
                        <Show when={r.w.launch_state === 'failed'}>
                          <Tooltip text={`Start syred on ${r.w.name} again`}>
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              onClick={() => void app.fleet.retryStart(r.w.id)}
                            >
                              Retry start
                            </button>
                          </Tooltip>
                        </Show>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          data-testid={`machine-details-${r.w.sid}`}
                          onClick={() => app.ui.inspectedWorkerId.set(r.w.id)}
                        >
                          Details
                        </button>
                      </div>
                    </div>
                  </div>

                  <div class="flex flex-col gap-2 min-w-0">
                    <ul
                      class="m-0 p-0 list-none flex flex-wrap items-start gap-2"
                      aria-label={`Sessions on ${r.w.name}`}
                    >
                      <For each={r.sessions}>
                        {(s) => (
                          <li
                            class={[
                              'sy-sess-li',
                              {
                                'sy-sess-li-wide': !!s.detail,
                                'sy-sess-done': s.done,
                              },
                            ]}
                            data-session-card={s.sid}
                          >
                            <button
                              type="button"
                              class={[
                                'sy-focusable sy-sess',
                                { 'sy-sess-left': s.done && !!s.detail?.shells },
                              ]}
                              data-session={s.sid}
                              data-state={s.state}
                              disabled={!s.item}
                              onClick={() => openSession(s)}
                            >
                              <ActivitySpinner
                                state={s.state}
                                machines={[machineOf(r)]}
                                glyph={true}
                                agent={s.agent}
                                coarse={s.coarse}
                                tps={s.tps}
                                detail={s.detail}
                              />
                              <span class="min-w-0 flex-1">
                                <span class="flex items-center gap-1.5 fs-11 text-[var(--sy-text-secondary)] min-w-0">
                                  <span
                                    class="w-[7px] h-[7px] rounded-[2px] shrink-0"
                                    style={{ background: s.projectColor }}
                                    aria-hidden="true"
                                  />
                                  <span class="truncate">
                                    {s.project} · {s.agent}
                                  </span>
                                </span>
                                <span class="block truncate fs-12.5 text-[var(--sy-text)]">
                                  {s.title}
                                </span>
                                <Tooltip text={s.nowTitle} triggerClass="block min-w-0 max-w-full">
                                  <span
                                    class="block truncate fs-11.5"
                                    style={{ color: SPINNER_LABEL_COLORS[s.state] }}
                                    data-testid="fleet-now"
                                  >
                                    <span class="sy-sr-only">{SPINNER_WORDS[s.state]}: </span>
                                    {s.now}
                                  </span>
                                </Tooltip>
                              </span>
                            </button>

                            <Show when={s.detail}>
                              {(det) => (
                                <div class="sy-sess-detail" data-testid="session-detail">
                                  <div class="flex flex-wrap gap-1.5">
                                    <Show when={shellChip(det(), s.done)}>
                                      {(c) => (
                                        <span
                                          class={[
                                            'sy-fleet-chip',
                                            { 'sy-fleet-chip-left': s.done },
                                          ]}
                                          data-testid="shell-chip"
                                        >
                                          {c()}
                                        </span>
                                      )}
                                    </Show>
                                    <Show when={subagentChip(det())}>
                                      {(c) => (
                                        <span
                                          class="sy-fleet-chip sy-fleet-chip-sub"
                                          data-testid="subagent-chip"
                                        >
                                          {c()}
                                        </span>
                                      )}
                                    </Show>
                                  </div>

                                  <Collapse
                                    when={
                                      (s.shellList.length > 0 || s.subagents.length > 0) && {
                                        shells: [...s.shellList],
                                        subagents: [...s.subagents],
                                      }
                                    }
                                  >
                                    {(nodes) => (
                                      <ul
                                        class="m-0 p-0 list-none"
                                        aria-label={`Shells and sub-agents of ${s.title}`}
                                      >
                                        <PresenceList
                                          each={shellRows(nodes().shells, clock())}
                                          keyOf={(sh) => `${sh.pid}:${sh.startedAt}`}
                                          gap={1}
                                        >
                                          {(sh) => (
                                            <div
                                              class="sy-row"
                                              data-testid="shell-row"
                                              data-pid={sh().pid}
                                            >
                                              <span
                                                class={[
                                                  'sy-row-dot sy-row-shell',
                                                  { 'sy-row-busy': sh().busy },
                                                ]}
                                                aria-hidden="true"
                                              />
                                              <span class="sy-row-kind">shell</span>
                                              <Tooltip
                                                text={sh().title}
                                                triggerClass="flex-1 min-w-0"
                                              >
                                                <span class="sy-row-text">{sh().text}</span>
                                              </Tooltip>
                                              <span class="sy-row-age">
                                                <span class="sy-sr-only">
                                                  {sh().busy ? 'busy for' : ''}{' '}
                                                </span>
                                                {sh().age}
                                              </span>
                                              <span class="flex gap-1 shrink-0">
                                                <Tooltip text={askAvailability(s).why}>
                                                  <button
                                                    type="button"
                                                    class="sy-btn sy-btn-sm sy-row-btn"
                                                    data-testid="shell-ask"
                                                    disabled={
                                                      !askAvailability(s).ok || isBusy(s.key)
                                                    }
                                                    aria-label={`Ask the agent to stop ${sh().text}`}
                                                    onClick={() => void ask(s, [sh()])}
                                                  >
                                                    Ask to stop
                                                  </button>
                                                </Tooltip>
                                                <Tooltip
                                                  text={`Kill pid ${sh().pid} and everything it started`}
                                                >
                                                  <button
                                                    type="button"
                                                    class="sy-btn sy-btn-sm sy-row-btn sy-row-kill"
                                                    data-testid="shell-kill"
                                                    disabled={isBusy(s.key)}
                                                    aria-label={`Kill ${sh().text}`}
                                                    onClick={() => void kill(s, [sh()])}
                                                  >
                                                    Kill
                                                  </button>
                                                </Tooltip>
                                              </span>
                                            </div>
                                          )}
                                        </PresenceList>

                                        <PresenceList
                                          each={nodes().subagents}
                                          keyOf={(a) => a.id}
                                          gap={1}
                                        >
                                          {(a) => {
                                            const st = () => subState(a());
                                            return (
                                              <div
                                                class="sy-row"
                                                data-testid="subagent-row"
                                                data-subagent={a().id}
                                              >
                                                <span
                                                  class="sy-row-dot sy-row-sub"
                                                  data-dot={st()}
                                                  aria-hidden="true"
                                                />
                                                <span
                                                  class="sy-row-kind"
                                                  style={{ color: SPINNER_LABEL_COLORS[st()] }}
                                                >
                                                  {a().kind === 'agent' ? a().agent || 'agent' : 'sub-agent'}
                                                </span>
                                                <Tooltip
                                                  text={subagentText(a())}
                                                  triggerClass="flex-1 min-w-0"
                                                >
                                                  <span class="sy-row-text">
                                                    <span class="sy-sr-only">
                                                      {SPINNER_WORDS[st()]}:{' '}
                                                    </span>
                                                    {subagentText(a())}
                                                  </span>
                                                </Tooltip>
                                                <span class="sy-row-age">
                                                  {ageOf(a().started_at || a().since || '')}
                                                </span>
                                              </div>
                                            );
                                          }}
                                        </PresenceList>
                                      </ul>
                                    )}
                                  </Collapse>

                                  <Show when={(det().shells ?? 0) > 1}>
                                    <div class="flex flex-wrap items-center gap-1.5">
                                      <button
                                        type="button"
                                        class="sy-btn sy-btn-sm sy-row-kill"
                                        data-testid="shell-kill-all"
                                        disabled={isBusy(s.key)}
                                        onClick={() => void kill(s, [])}
                                      >
                                        Clean up all ({det().shells})
                                      </button>
                                      <Tooltip text={askAvailability(s).why}>
                                        <button
                                          type="button"
                                          class="sy-btn sy-btn-sm"
                                          data-testid="shell-ask-all"
                                          disabled={!askAvailability(s).ok || isBusy(s.key)}
                                          onClick={() => void ask(s, [])}
                                        >
                                          Ask the agent to clean up
                                        </button>
                                      </Tooltip>
                                    </div>
                                  </Show>

                                  <Show when={notes()[s.key]}>
                                    {(n) => (
                                      <p
                                        class={[
                                          'm-0 fs-11.5',
                                          {
                                            'text-[var(--sy-red)]': n().error,
                                            'text-[var(--sy-text-secondary)]': !n().error,
                                          },
                                        ]}
                                        role="status"
                                        data-testid="shell-note"
                                      >
                                        {n().text}
                                      </p>
                                    )}
                                  </Show>
                                </div>
                              )}
                            </Show>
                          </li>
                        )}
                      </For>

                      <Show when={r.next}>
                        <li class="sy-extra sy-extra-next">next: {r.next} (queued)</li>
                      </Show>

                      <Show when={r.usage}>
                        <li class="sy-extra" aria-label={`Machine usage: ${r.usage}`}>
                          <Tooltip text="The whole machine: agents and everything else running on it">
                            <span>machine · {r.usage}</span>
                          </Tooltip>
                        </li>
                      </Show>

                      <Show when={r.w.status === 'online'}>
                        <li class="sy-extra sy-extra-free" data-testid="machine-capacity-chip">
                          <Tooltip text={r.w.admission?.reason || 'Live headroom and load'}>
                            <span>{machineCapacityChip(r.w, r.running)}</span>
                          </Tooltip>
                        </li>
                      </Show>

                      <Show when={spoolNote(r.w, clock())}>
                        {(sNote) => (
                          <li
                            class={['sy-extra', { 'sy-extra-alert': !!r.w.spool?.full }]}
                            data-testid="machine-spool"
                          >
                            {sNote()}
                          </li>
                        )}
                      </Show>

                      <Show when={clockSkewNote(r.w)}>
                        {(cNote) => (
                          <li class="sy-extra sy-extra-alert" data-testid="machine-clock-skew">
                            <Tooltip text="This machine's clock is off from the hub's. Deadlines the hub sets (transfer grants) are corrected for it, but fix its time sync.">
                              <span>{cNote()}</span>
                            </Tooltip>
                          </li>
                        )}
                      </Show>

                      <Show
                        when={r.w.reconnecting_after_sleep}
                        fallback={
                          <Show
                            when={r.w.status !== 'online'}
                            fallback={
                              <Show when={!r.sessions.length && !r.usage}>
                                <li class="sy-extra">nothing running</li>
                              </Show>
                            }
                          >
                            <li class="sy-extra">{offlineText(r.w, clock())}</li>
                          </Show>
                        }
                      >
                        <li class="sy-extra" data-testid="machine-reconnecting">
                          reconnecting after sleep…
                        </li>
                      </Show>
                    </ul>

                    <div class="flex items-center gap-2.5">
                      <span
                        class="sy-strip"
                        role="img"
                        aria-label={strips()[r.w.id]?.label}
                        data-testid="load-strip"
                      >
                        <For each={strips()[r.w.id]?.cells ?? []} keyed={false}>
                          {(c) => (
                            <span
                              class={{ 'sy-nodata': !c().color }}
                              style={{ background: c().color ?? undefined }}
                            />
                          )}
                        </For>
                      </span>
                      <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] w-[110px] shrink-0">
                        load · last {range()}
                      </span>
                    </div>
                  </div>
                </section>
              )}
            </For>

            <div
              class="hidden min-[901px]:grid grid-cols-[minmax(0,290px)_minmax(0,1fr)] gap-x-[18px] px-[14px]"
              aria-hidden="true"
            >
              <span />
              <span class="flex items-center gap-2.5">
                <span class="relative block flex-1 h-4 fs-10.5 text-[var(--sy-text-muted)] font-mono-ide">
                  <For each={ticks()} keyed={false}>
                    {(t, idx) => (
                      <span
                        class={[
                          'absolute whitespace-nowrap',
                          {
                            '-translate-x-1/2': idx > 0 && idx < ticks().length - 1,
                            '-translate-x-full': idx === ticks().length - 1,
                          },
                        ]}
                        style={{ left: `${t().left}%` }}
                      >
                        {t().label}
                      </span>
                    )}
                  </For>
                </span>
                <span class="w-[110px] shrink-0" />
              </span>
            </div>
          </div>
        </Show>

        <section
          class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] px-[14px] py-3"
          aria-labelledby="sy-fleet-queue"
          data-testid="fleet-queue"
        >
          <h2
            id="sy-fleet-queue"
            class="m-0 mb-2 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]"
          >
            Queue · why it&apos;s waiting
          </h2>
          <Show
            when={queue().length > 0}
            fallback={
              <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">
                Nothing is waiting for a machine.
              </p>
            }
          >
            <ul class="m-0 p-0 list-none">
              <PresenceList each={queue()} keyOf={(q) => q.sid} gap={1.5}>
                {(q) => (
                  <div
                    class="flex flex-wrap items-center gap-x-3 gap-y-1 fs-12.5"
                    data-queued={q().sid}
                  >
                    <span class="font-mono-ide text-[var(--sy-text-muted)]">
                      {displayId(q().sid)}
                    </span>
                    <span class="text-[var(--sy-text)]">{q().title}</span>
                    <For each={q().reasons} keyed={false}>
                      {(why, idx) => (
                        <>
                          <Show when={idx > 0}>
                            <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                              ·
                            </span>
                          </Show>
                          <span
                            class={{
                              'text-[var(--sy-amber)]': why().tone === 'warn',
                              'text-[var(--sy-text-secondary)]': why().tone === 'muted',
                            }}
                          >
                            {why().text}
                          </span>
                        </>
                      )}
                    </For>
                    <span class="flex-1" />
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      onClick={() => app.ui.openInWork(q().sid)}
                    >
                      Open
                    </button>
                  </div>
                )}
              </PresenceList>
            </ul>
          </Show>
        </section>
      </div>
    </div>
  );
}

export default FleetView;
