import { For, Match, Show, Switch, createMemo } from 'solid-js';
import { Icon } from './Icon';
import { Tooltip } from './Tooltip';
import {
  type SpinnerDetail,
  type SpinnerMachine,
  type SpinnerState,
  type SpinnerUsage,
  describeActivity,
  describeMachine,
  describeSpinner,
  loadFill,
  machineInitials,
  orbitDots,
  osMarkIcon,
  rippleSeconds,
} from './spinner-logic';
import './ActivitySpinner.css';

interface ActivitySpinnerProps {
  state?: SpinnerState;
  /** The machine(s) it runs on: the first fills the avatar, a second peeks behind. */
  machines?: readonly SpinnerMachine[];
  /** The agent (for the glyph and the accessible name). */
  agent?: string;
  /** Show the agent's mark in the centre on a neutral grey fill (Fleet rows). */
  glyph?: boolean;
  /** Show the agent's mark in the centre on the machine's load fill (Queue), with a focused activity tooltip that names the machine. */
  agentMark?: boolean;
  /** The centre shows the machine's OS mark (Apple, Windows, Linux) instead of its initials, on the same load fill. */
  osMark?: boolean;
  coarse?: boolean;
  tps?: number;
  size?: number;
  /** Overrides the generated accessible name / title. */
  label?: string;
  /** Shells and sub-agents beside the main loop (badge and orbiting dots). */
  detail?: SpinnerDetail | null;
  /** The session's own CPU and memory usage (shown in agentMark tooltips). */
  usage?: SpinnerUsage | null;
  /** True while the done checkmark badge is fading out before transitioning to idle. */
  fading?: boolean;
  class?: string;
}

/**
 * The activity spinner (style A): the avatar fill is load (the machine's, or on a
 * pipeline session row the session's own share of it), the ring around it is what the
 * agent is doing.
 */
export function ActivitySpinner(props: ActivitySpinnerProps) {
  const state = (): SpinnerState => props.state ?? 'done';
  const size = () => props.size ?? 30;
  const machines = () => props.machines ?? [];

  const orbit = createMemo(() => {
    const d = props.detail;
    return d && d.subs.length ? orbitDots(d.subs) : null;
  });

  const view = createMemo(() =>
    machines()
      .slice(0, 2)
      .map((m) => ({ initials: machineInitials(m.name), fill: loadFill(m.load) })),
  );

  const first = createMemo(() => view()[0] ?? null);
  const second = createMemo(() => (props.glyph ? null : (view()[1] ?? null)));
  const avatarBg = createMemo(() => (props.glyph ? undefined : first()?.fill.background));
  const osIcon = createMemo(() => (props.osMark && !props.glyph ? osMarkIcon(machines()[0]?.os) : ''));
  const glyphSize = createMemo(() => Math.max(9, Math.round(size() * 0.42)));
  // Thinking ripples at the resting pace; outputting speeds up with its tokens per second.
  const ripple = createMemo(() => `${rippleSeconds(state() === 'speaking' ? props.tps : undefined)}s`);

  const badge = createMemo(() => {
    switch (state()) {
      case 'asking':
        return '?';
      case 'held':
        return '❚❚';
      case 'done':
        return '✓';
      case 'error':
        return '!';
      case 'you':
        return '›';
      default:
        return '';
    }
  });

  const description = createMemo(() => {
    if (props.label) return props.label;
    if (props.agentMark) {
      return describeActivity(state(), {
        coarse: props.coarse,
        tps: props.tps,
        agent: props.agent,
        detail: props.detail,
        machine: machines()[0]?.name,
        usage: props.usage,
      });
    }
    return describeSpinner(state(), machines(), {
      coarse: props.coarse,
      tps: props.tps,
      agent: props.glyph ? props.agent : '',
      detail: props.detail,
    });
  });

  return (
    <span
      role="img"
      aria-label={description()}
      data-spinner={state()}
      class={[
        'sy-activity-spinner',
        {
          'sy-sp-done-fading': !!props.fading,
          'sy-spinner-two': second() !== null,
          'sy-spinner-coarse': !!props.coarse,
        },
        props.class,
      ]}
      style={{
        '--sy-sz': `${size()}px`,
        '--sy-ripple': ripple(),
      }}
    >
      <Tooltip text={description()} triggerClass="sy-sp-wrap">
        <span class="sy-sp-wrap">
          <Show when={second()}>
            {(m2) => (
              <span
                class="sy-sp-second"
                aria-hidden="true"
                style={{
                  background: m2().fill.background,
                  '--sy-fill': m2().fill.background,
                  'animation-duration': m2().fill.drift,
                }}
              >
                {m2().initials}
              </span>
            )}
          </Show>
          <Show when={state() === 'speaking' || state() === 'thinking'}>
            <span class="sy-sp-ripple" data-ripple={state()} aria-hidden="true" />
          </Show>
          <span class="sy-sp-ring" data-ring={state()} aria-hidden="true" />
          <span
            class={[
              'sy-sp-avatar',
              {
                'sy-sp-hollow': state() === 'queued',
                'sy-sp-neutral': state() === 'done' || !!props.glyph,
                'sy-sp-drift':
                  state() !== 'queued' && state() !== 'done' && state() !== 'idle' && !props.glyph,
              },
            ]}
            aria-hidden="true"
            style={{
              background: avatarBg(),
              '--sy-fill': avatarBg(),
              'animation-duration': first()?.fill.drift,
            }}
          >
            <Switch fallback={first()?.initials ?? '··'}>
              <Match when={props.glyph}>
                <Icon name={props.agent || 'shell'} size={glyphSize()} />
              </Match>
              <Match when={props.agentMark}>
                <Icon class="sy-sp-agent" name={props.agent || 'shell'} size={glyphSize()} />
              </Match>
              <Match when={osIcon()}>
                {(icon) => <Icon class="sy-sp-os" name={icon()} size={glyphSize()} />}
              </Match>
            </Switch>
          </span>
          <Show when={orbit()}>
            {(o) => (
              <>
                <Show when={o().dots.length > 0}>
                  <span class="sy-sp-orbit" aria-hidden="true" data-testid="spinner-orbit">
                    <For each={o().dots} keyed={false}>
                      {(d) => (
                        <span
                          class="sy-sp-dot"
                          data-dot={d().state}
                          style={{
                            transform: `rotate(${d().angle}deg) translateY(calc(var(--sy-sz) * -0.633))`,
                          }}
                        />
                      )}
                    </For>
                  </span>
                </Show>
                <Show when={o().more > 0}>
                  <span class="sy-sp-more" aria-hidden="true" data-testid="spinner-more">
                    +{o().more}
                  </span>
                </Show>
              </>
            )}
          </Show>
          <Show when={props.detail?.shells}>
            {(n) => (
              <span
                class={['sy-sp-shells', { 'sy-sp-shells-busy': (props.detail?.shellsBusy ?? 0) > 0 }]}
                aria-hidden="true"
                data-testid="spinner-shells"
              >
                ❯{n()}
              </span>
            )}
          </Show>
          <Show when={badge()}>
            {(b) => (
              <span class="sy-sp-badge" data-badge={state()} aria-hidden="true">
                {b()}
              </span>
            )}
          </Show>
        </span>
      </Tooltip>
    </span>
  );
}

interface LoadAvatarProps {
  machine: SpinnerMachine;
  size?: number;
  shape?: 'square' | 'round';
  label?: string;
  /** Show the machine's OS mark instead of its initials; falls back to fallbackIcon or initials when OS is unknown. */
  osMark?: boolean;
  /** Icon name shown inside the orb when `osMark` is true and the OS is unknown (e.g. 'monitor'). */
  fallbackIcon?: string;
  /** Show the avatar's own hover tooltip (default true; pass false when a parent element owns the tooltip). */
  tooltip?: boolean;
  class?: string;
}

/**
 * The machine's load avatar on its own (Fleet rows, footer machine list, Work Pipeline):
 * the same drifting fill without an activity ring.
 */
export function LoadAvatar(props: LoadAvatarProps) {
  const size = () => props.size ?? 44;
  const shape = () => props.shape ?? 'round';
  const load = createMemo(() => props.machine.load);
  const fill = createMemo(() => loadFill(props.machine.load));
  const initials = createMemo(() => machineInitials(props.machine.name));
  const showGlyph = createMemo(() => size() >= 20);
  const osIcon = createMemo(() =>
    props.osMark && showGlyph() ? osMarkIcon(props.machine.os) || (props.fallbackIcon ?? '') : '',
  );
  const osSize = createMemo(() => Math.round(size() * 0.45));
  const title = createMemo(() => props.label || describeMachine(props.machine));

  const inner = () => (
    <span class="sy-ha-wrap">
      <Switch>
        <Match when={osIcon()}>
          {(icon) => <Icon class="sy-ha-os" name={icon()} size={osSize()} />}
        </Match>
        <Match when={showGlyph()}>
          <span aria-hidden="true">{initials()}</span>
        </Match>
      </Switch>
    </span>
  );

  return (
    <span
      role="img"
      aria-label={title()}
      class={['sy-load-avatar', { 'sy-ha-drift': load() != null }, props.class]}
      style={{
        width: `${size()}px`,
        height: `${size()}px`,
        'border-radius': shape() === 'square' ? '12px' : '50%',
        background: fill().background,
        '--sy-fill': fill().background,
        'animation-duration': fill().drift,
        'font-size': `${size() * 0.3}px`,
      }}
    >
      <Show when={props.tooltip !== false} fallback={inner()}>
        <Tooltip text={title()} triggerClass="sy-ha-wrap">
          {inner()}
        </Tooltip>
      </Show>
    </span>
  );
}

export default ActivitySpinner;
