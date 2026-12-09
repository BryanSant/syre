import { For, createMemo, createSignal } from 'solid-js';
import type { AutopilotCounts, AutopilotPlayState } from '../../core/models/syre.models';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { Tooltip } from '../../shared/Tooltip';

const STATE_LABELS: Record<AutopilotPlayState, string> = {
  playing: 'Playing',
  paused: 'Paused',
  finished: 'Finished',
};

export interface AutopilotControlProps {
  class?: string;
}

/**
 * Autopilot Play/Pause control in the Plan mode header.
 * Allows playing/pausing a selected project or all projects (global autopilot_global),
 * displaying live state (playing / paused / finished) and issue counts (dispatchable,
 * running, decisions). Distinct from the emergency Pause everything control.
 */
export function AutopilotControl(props: AutopilotControlProps) {
  const app = useApp();

  /** 'all' for global autopilot, or a project UUID. */
  const [scope, setScope] = createSignal<string>('all');
  const [busy, setBusy] = createSignal(false);

  const projects = createMemo(() => app.fleet.projects());

  /** Falls back to 'all' if a previously selected project was deleted. */
  const effectiveScope = createMemo(() => {
    const s = scope();
    if (s === 'all') return 'all';
    return projects().some((p) => p.id === s) ? s : 'all';
  });

  const fleetPaused = createMemo(
    () => app.control.paused() || app.fleet.autopilot().fleet_paused,
  );

  const selectedProjectState = createMemo(() => {
    const s = effectiveScope();
    if (s === 'all') return null;
    return app.fleet.autopilot().projects.find((p) => p.project_id === s) ?? null;
  });

  const playing = createMemo(() => {
    if (fleetPaused()) return false;
    const s = effectiveScope();
    const ap = app.fleet.autopilot();
    if (s === 'all') return ap.global;
    const ps = selectedProjectState();
    if (ps) return ps.play;
    const proj = projects().find((p) => p.id === s);
    if (!proj || proj.autopilot_paused) return false;
    return ap.global || !!proj.autopilot;
  });

  const displayState = createMemo<AutopilotPlayState>(() => {
    if (fleetPaused()) return 'paused';
    const s = effectiveScope();
    const ap = app.fleet.autopilot();
    if (s === 'all') return ap.state;
    const ps = selectedProjectState();
    if (ps) return ps.state;
    return playing() ? 'playing' : 'paused';
  });

  const stateLabel = createMemo(() => {
    if (fleetPaused()) return 'Paused (fleet)';
    return STATE_LABELS[displayState()];
  });

  const counts = createMemo<AutopilotCounts>(() => {
    const s = effectiveScope();
    const ap = app.fleet.autopilot();
    if (s === 'all') return ap.counts;
    return (
      selectedProjectState()?.counts ?? {
        dispatchable: 0,
        running: 0,
        awaiting_decision: 0,
        review: 0,
      }
    );
  });

  const toggleTooltip = createMemo(() => {
    if (fleetPaused()) return 'Pause everything is active — resume the fleet first';
    const isAll = effectiveScope() === 'all';
    if (playing()) {
      return isAll
        ? 'Pause global autopilot (projects playing individually stay on)'
        : 'Pause autopilot for this project';
    }
    return isAll
      ? 'Play autopilot for all projects not explicitly paused'
      : 'Play autopilot for this project';
  });

  const toggle = async () => {
    if (busy() || fleetPaused()) return;
    const s = effectiveScope();
    const nextPlay = !playing();
    setBusy(true);
    try {
      if (s === 'all') {
        const updated = await app.api.updateSettings({ autopilot_global: nextPlay });
        app.fleet.setSettings(updated);
        const ap = await app.api.getAutopilot();
        app.fleet.applyAutopilot(ap);
      } else {
        const ps = await app.api.setProjectAutopilot(s, nextPlay);
        app.fleet.applyAutopilotProject(ps);
      }
    } catch (err) {
      app.toast.error(
        nextPlay ? 'Could not play autopilot' : 'Could not pause autopilot',
        err instanceof Error ? err.message : String(err),
      );
    } finally {
      setBusy(false);
    }
  };

  return (
    <div class={['inline-flex flex-wrap items-center gap-2', props.class]}>
      <div
        class="inline-flex flex-wrap items-center gap-1.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-2 py-0.5 fs-12"
        data-testid="autopilot-control"
      >
        <select
          class="bg-transparent text-[var(--sy-text)] fs-12 font-medium pr-1 py-0.5 border-0 focus:outline-none cursor-pointer"
          aria-label="Autopilot scope"
          data-testid="autopilot-scope"
          value={effectiveScope()}
          onChange={(ev) => setScope(ev.currentTarget.value)}
        >
          <option value="all" selected={effectiveScope() === 'all'}>
            All projects
          </option>
          <For each={projects()}>
            {(p) => (
              <option value={p.id} selected={effectiveScope() === p.id}>
                {p.name}
              </option>
            )}
          </For>
        </select>

        <Tooltip text={toggleTooltip()}>
          <button
            type="button"
            class={[
              'sy-btn sy-btn-sm',
              {
                'bg-[var(--sy-green-soft)] text-[var(--sy-green)]': playing(),
                'sy-btn-soft': !playing(),
              },
            ]}
            aria-pressed={playing() ? 'true' : 'false'}
            disabled={busy() || fleetPaused()}
            data-testid="autopilot-toggle"
            onClick={() => void toggle()}
          >
            <Icon name={playing() ? 'pause' : 'play'} size={11} />
            <span>{playing() ? 'Pause' : 'Play'}</span>
          </button>
        </Tooltip>

        <span
          class={[
            'inline-flex items-center gap-1 rounded px-1.5 py-0.5 fs-11 font-medium',
            {
              'bg-[var(--sy-green-soft)] text-[var(--sy-green)]': displayState() === 'playing',
              'bg-[var(--sy-blue-soft)] text-[var(--sy-blue)]': displayState() === 'finished',
              'bg-[var(--sy-surface-2)] text-[var(--sy-text-muted)]': displayState() === 'paused',
            },
          ]}
          data-state={displayState()}
          data-testid="autopilot-state"
        >
          {stateLabel()}
        </span>

        <span
          class="hidden sm:inline-flex items-center gap-1.5 fs-11 font-mono-ide text-[var(--sy-text-secondary)] pl-0.5"
          data-testid="autopilot-counts"
        >
          <span data-testid="autopilot-count-dispatchable">
            {counts().dispatchable} dispatchable
          </span>
          <span aria-hidden="true">·</span>
          <span data-testid="autopilot-count-running">{counts().running} running</span>
          <span aria-hidden="true">·</span>
          <span
            class={{ 'text-[var(--sy-amber)]': counts().awaiting_decision > 0 }}
            data-testid="autopilot-count-decisions"
          >
            {counts().awaiting_decision} decisions
          </span>
        </span>
      </div>
    </div>
  );
}

export default AutopilotControl;
