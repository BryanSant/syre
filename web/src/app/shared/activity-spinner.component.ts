import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { IconComponent } from './icon.component';
import { TooltipDirective } from './tooltip.directive';
import { SpinnerDetail, SpinnerMachine, SpinnerState, describeActivity, describeMachine, describeSpinner, heatFill, machineInitials, orbitDots, osMarkIcon, rippleSeconds } from './spinner-logic';

/**
 * The live-work spinner (signed-off design, style A). The avatar fill is the machine and
 * how hot it runs (a slowly drifting gradient, cool blue/teal → amber → red, hot drifts
 * faster); the ring around it is what the agent is doing:
 *
 *   thinking  pink comet, breathing        working  two blue comets spinning
 *   speaking  mint ripple (speed by tok/s)  asking   solid amber + "?"
 *   held      dashed blue + pause           you      solid blue + "›"
 *   queued    hollow avatar, dotted ring    done     grey ring + green check, neutral fill
 *   idle      faint grey ring, still          (an open session between turns)
 *   error     red + "!"                     coarse   (observed sessions) half strength
 *   waiting   plain grey: the parent only waits on its sub-agents
 *
 * With `detail` it also shows what runs beside the main loop: a shell badge "❯N" at the
 * bottom-left (its outline pulses while any shell is busy) and up to four sub-agent dots
 * orbiting the ring in their own state colours (pink thinking, blue working, green
 * speaking, amber asking), "+N" top-right beyond four. Counts show only when non-zero.
 *
 * A second machine peeks out behind the first. With `glyph` the centre shows the agent's
 * mark instead of machine initials (Fleet rows, where the row is the machine). The host has
 * an accessible name and a hover title (machine, heat %, cause, the activity word); callers
 * always put a text label next to it too. prefers-reduced-motion stops every animation.
 */
@Component({
  selector: 'sy-spinner',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective],
  host: {
    role: 'img',
    class: 'sy-activity-spinner',
    '[attr.aria-label]': 'description()',
    '[attr.data-spinner]': 'state()',
    '[class.sy-sp-done-fading]': 'fading()',
    '[class.sy-spinner-two]': 'second() !== null',
    '[class.sy-spinner-coarse]': 'coarse()',
    '[style.--sy-sz]': "size() + 'px'",
    '[style.--sy-ripple]': 'ripple()',
  },
  template: `
    <span class="sy-sp-wrap" [syTooltip]="description()">
    @if (second(); as m2) {
      <span class="sy-sp-second" aria-hidden="true" [style.background]="m2.fill.background" [style.--sy-fill]="m2.fill.background" [style.animation-duration]="m2.fill.drift">{{ m2.initials }}</span>
    }
    @if (state() === 'speaking') {
      <span class="sy-sp-ripple" aria-hidden="true"></span>
    }
    <span class="sy-sp-ring" [attr.data-ring]="state()" aria-hidden="true"></span>
    <span
      class="sy-sp-avatar"
      aria-hidden="true"
      [class.sy-sp-hollow]="state() === 'queued'"
      [class.sy-sp-neutral]="state() === 'done' || glyph()"
      [class.sy-sp-drift]="state() !== 'queued' && state() !== 'done' && state() !== 'idle' && !glyph()"
      [style.background]="avatarBg()"
      [style.--sy-fill]="avatarBg()"
      [style.animation-duration]="first()?.fill?.drift ?? null"
    >
      @if (glyph()) {
        <app-icon [name]="agent() || 'shell'" [size]="glyphSize()" />
      } @else if (agentMark()) {
        <app-icon class="sy-sp-agent" [name]="agent() || 'shell'" [size]="glyphSize()" />
      } @else if (osIcon(); as icon) {
        <app-icon class="sy-sp-os" [name]="icon" [size]="glyphSize()" />
      } @else {
        {{ first()?.initials ?? '··' }}
      }
    </span>
    @if (orbit(); as o) {
      @if (o.dots.length) {
        <span class="sy-sp-orbit" aria-hidden="true" data-testid="spinner-orbit">
          @for (d of o.dots; track $index) {
            <span class="sy-sp-dot" [attr.data-dot]="d.state" [style.transform]="'rotate(' + d.angle + 'deg) translateY(calc(var(--sy-sz) * -0.633))'"></span>
          }
        </span>
      }
      @if (o.more) {
        <span class="sy-sp-more" aria-hidden="true" data-testid="spinner-more">+{{ o.more }}</span>
      }
    }
    @if (detail()?.shells; as n) {
      <span class="sy-sp-shells" [class.sy-sp-shells-busy]="(detail()?.shellsBusy ?? 0) > 0" aria-hidden="true" data-testid="spinner-shells">❯{{ n }}</span>
    }
    @if (badge(); as b) {
      <span class="sy-sp-badge" [attr.data-badge]="state()" aria-hidden="true">{{ b }}</span>
    }
    </span>
  `,
  styles: `
    :host {
      --sy-sz: 30px;
      --sy-sp-thinking-head: #fbcfe8;
      --sy-sp-thinking-mid: #f472b6;
      --sy-sp-thinking-tail: rgba(244, 114, 182, 0.35);
      --sy-sp-thinking-glow: drop-shadow(0 0 2px rgba(244, 114, 182, 0.55));
      --sy-sp-working: #6aaefa;
      --sy-sp-working-head: #bae6fd;
      --sy-sp-working-mid: #6aaefa;
      --sy-sp-working-tail: rgba(106, 174, 250, 0.32);
      --sy-sp-working-glow: drop-shadow(0 0 2px rgba(106, 174, 250, 0.5));
      --sy-sp-working-pulse-0: rgba(106, 174, 250, 0);
      --sy-sp-working-pulse-50: rgba(106, 174, 250, 0.72);
      --sy-sp-speaking: #8fe0b0;
      --sy-sp-speaking-ripple-0: rgba(143, 224, 176, 0.6);
      --sy-sp-speaking-ripple-100: rgba(143, 224, 176, 0);
      --sy-sp-speaking-ripple-static: rgba(143, 224, 176, 0.35);
      --sy-sp-queued: rgba(255, 255, 255, 0.3);
      --sy-sp-done: rgba(255, 255, 255, 0.16);
      --sy-sp-idle: rgba(255, 255, 255, 0.12);
      --sy-sp-waiting: rgba(255, 255, 255, 0.22);
      --sy-sp-hollow-ring: rgba(255, 255, 255, 0.22);
      position: relative;
      display: inline-block;
      flex: none;
      width: var(--sy-sz);
      height: var(--sy-sz);
      vertical-align: middle;
    }
    :host-context([data-theme='light']) {
      --sy-sp-thinking-head: #9d174d;
      --sy-sp-thinking-mid: #be185d;
      --sy-sp-thinking-tail: rgba(190, 24, 93, 0.42);
      --sy-sp-thinking-glow: drop-shadow(0 0 1.5px rgba(190, 24, 93, 0.35));
      --sy-sp-working: #1558ad;
      --sy-sp-working-head: #0f4794;
      --sy-sp-working-mid: #1558ad;
      --sy-sp-working-tail: rgba(21, 88, 173, 0.38);
      --sy-sp-working-glow: drop-shadow(0 0 1.5px rgba(21, 88, 173, 0.32));
      --sy-sp-working-pulse-0: rgba(21, 88, 173, 0);
      --sy-sp-working-pulse-50: rgba(21, 88, 173, 0.52);
      --sy-sp-speaking: #1b6b33;
      --sy-sp-speaking-ripple-0: rgba(27, 107, 51, 0.55);
      --sy-sp-speaking-ripple-100: rgba(27, 107, 51, 0);
      --sy-sp-speaking-ripple-static: rgba(27, 107, 51, 0.35);
      --sy-sp-queued: rgba(17, 19, 24, 0.38);
      --sy-sp-done: rgba(17, 19, 24, 0.22);
      --sy-sp-idle: rgba(17, 19, 24, 0.18);
      --sy-sp-waiting: rgba(17, 19, 24, 0.28);
      --sy-sp-hollow-ring: rgba(17, 19, 24, 0.28);
    }
    .sy-sp-wrap {
      position: absolute;
      inset: 0;
    }
    :host(.sy-spinner-two) {
      margin-left: calc(var(--sy-sz) * 0.33);
    }
    .sy-sp-ring,
    .sy-sp-ripple {
      position: absolute;
      inset: 0;
      border-radius: 50%;
    }
    .sy-sp-ring {
      /* A 2px ring: the fill is masked to its outer band, so it sits on any surface. */
      -webkit-mask: radial-gradient(farthest-side, transparent calc(100% - 2.5px), #000 calc(100% - 2px));
      mask: radial-gradient(farthest-side, transparent calc(100% - 2.5px), #000 calc(100% - 2px));
    }
    :host(.sy-spinner-coarse) .sy-sp-ring,
    :host(.sy-spinner-coarse) .sy-sp-ripple {
      opacity: 0.5;
    }
    .sy-sp-ring[data-ring='thinking'] {
      inset: -0.5px;
      -webkit-mask: radial-gradient(farthest-side, transparent calc(100% - 3.5px), #000 calc(100% - 3px));
      mask: radial-gradient(farthest-side, transparent calc(100% - 3.5px), #000 calc(100% - 3px));
      background: conic-gradient(from 0deg, var(--sy-sp-thinking-head) 0%, var(--sy-sp-thinking-mid) 18%, var(--sy-sp-thinking-tail) 45%, transparent 65% 100%);
      filter: var(--sy-sp-thinking-glow);
      animation:
        sy-spin 2.6s linear infinite reverse,
        sy-breath 2.6s ease-in-out infinite;
    }
    .sy-sp-ring[data-ring='working'] {
      inset: -0.5px;
      -webkit-mask: radial-gradient(farthest-side, transparent calc(100% - 3.5px), #000 calc(100% - 3px));
      mask: radial-gradient(farthest-side, transparent calc(100% - 3.5px), #000 calc(100% - 3px));
      background: repeating-conic-gradient(
        from 0deg,
        transparent 0deg 45deg,
        var(--sy-sp-working-tail) 85deg,
        var(--sy-sp-working-mid) 138deg,
        var(--sy-sp-working-head) 168deg,
        transparent 174deg 180deg
      );
      filter: var(--sy-sp-working-glow);
      animation: sy-spin 1.1s linear infinite;
    }
    .sy-sp-ring[data-ring='speaking'] {
      background: var(--sy-sp-speaking);
    }
    .sy-sp-ripple {
      animation: sy-ripple var(--sy-ripple, 0.9s) ease-out infinite;
    }
    .sy-sp-ring[data-ring='asking'] {
      background: #e0a84c;
    }
    .sy-sp-ring[data-ring='held'] {
      background: repeating-conic-gradient(#6aaefa 0 22deg, transparent 22deg 45deg);
    }
    .sy-sp-ring[data-ring='you'] {
      background: #2f6fd6;
    }
    .sy-sp-ring[data-ring='queued'] {
      background: repeating-conic-gradient(var(--sy-sp-queued) 0 10deg, transparent 10deg 30deg);
    }
    .sy-sp-ring[data-ring='done'] {
      background: var(--sy-sp-done);
    }
    .sy-sp-ring[data-ring='idle'] {
      background: var(--sy-sp-idle);
    }
    .sy-sp-ring[data-ring='waiting'] {
      background: var(--sy-sp-waiting);
    }
    .sy-sp-orbit {
      position: absolute;
      inset: calc(var(--sy-sz) * -0.133);
      border-radius: 50%;
      animation: sy-spin 9s linear infinite;
      pointer-events: none;
    }
    .sy-sp-dot {
      position: absolute;
      left: 50%;
      top: 50%;
      width: max(4px, calc(var(--sy-sz) * 0.2));
      height: max(4px, calc(var(--sy-sz) * 0.2));
      margin: calc(max(4px, calc(var(--sy-sz) * 0.2)) / -2) 0 0 calc(max(4px, calc(var(--sy-sz) * 0.2)) / -2);
      border-radius: 50%;
      box-shadow: 0 0 0 1.2px var(--sy-spinner-hole, var(--sy-bg-chrome));
    }
    .sy-sp-dot[data-dot='thinking'] {
      background: var(--sy-sp-thinking-mid);
      animation: sy-breath 2s ease-in-out infinite;
    }
    .sy-sp-dot[data-dot='working'] {
      background: var(--sy-sp-working);
      animation: sy-blink 0.8s ease-in-out infinite;
    }
    .sy-sp-dot[data-dot='speaking'] {
      background: var(--sy-sp-speaking);
    }
    .sy-sp-dot[data-dot='asking'] {
      background: #e0a84c;
    }
    .sy-sp-more {
      position: absolute;
      right: calc(var(--sy-sz) * -0.3);
      top: calc(var(--sy-sz) * -0.23);
      padding: 1px 3px;
      border-radius: 6px;
      font: 700 max(6.5px, calc(var(--sy-sz) * 0.23)) / 1.2 'JetBrains Mono', ui-monospace, monospace;
      color: #c9cbd1;
      background: #2a2c31;
      box-shadow: 0 0 0 1.5px var(--sy-spinner-hole, var(--sy-bg-chrome));
    }
    .sy-sp-shells {
      position: absolute;
      left: calc(var(--sy-sz) * -0.133);
      bottom: calc(var(--sy-sz) * -0.133);
      min-width: max(11px, calc(var(--sy-sz) * 0.433));
      height: max(11px, calc(var(--sy-sz) * 0.433));
      padding: 0 2px;
      box-sizing: border-box;
      border-radius: 7px;
      display: flex;
      align-items: center;
      justify-content: center;
      font: 700 max(6.5px, calc(var(--sy-sz) * 0.25)) / 1 'JetBrains Mono', ui-monospace, monospace;
      color: #ececed;
      background: #2a2c31;
      box-shadow: 0 0 0 2px var(--sy-spinner-hole, var(--sy-bg-chrome));
    }
    .sy-sp-shells-busy {
      animation: sy-pulse 1.2s ease-in-out infinite;
    }
    .sy-sp-ring[data-ring='error'] {
      background: #e86b6b;
    }
    .sy-sp-avatar {
      position: absolute;
      inset: calc(var(--sy-sz) * 0.135);
      border-radius: 50%;
      display: flex;
      align-items: center;
      justify-content: center;
      font: 600 calc(var(--sy-sz) * 0.3) / 1 'JetBrains Mono', ui-monospace, monospace;
      color: #fff;
      text-shadow: 0 1px 2px rgba(0, 0, 0, 0.5);
      text-transform: lowercase;
      overflow: hidden;
    }
    .sy-sp-os,
    .sy-sp-agent {
      display: inline-flex;
      color: #fff;
      filter: drop-shadow(0 1px 2px rgba(0, 0, 0, 0.5));
    }
    .sy-sp-agent svg {
      color: #fff;
    }
    /* The drifting heat gradient is a 3x-sized layer behind the initials that slides with
       transform, so the compositor animates it. Animating background-position instead
       repainted every avatar on the main thread at the display's refresh rate (~40% of a
       core per open Syre tab on a 120 Hz Mac). The element's animation-duration (bound per
       machine) is inherited by the layer. */
    .sy-sp-drift,
    .sy-sp-second {
      background: transparent !important;
      overflow: hidden;
      isolation: isolate;
    }
    .sy-sp-drift::before,
    .sy-sp-second::before {
      content: '';
      position: absolute;
      left: 0;
      top: -100%;
      width: 300%;
      height: 300%;
      z-index: -1;
      background: var(--sy-fill);
      will-change: transform;
      animation-name: sy-drift;
      animation-duration: inherit;
      animation-timing-function: ease-in-out;
      animation-iteration-count: infinite;
      animation-direction: alternate;
    }
    .sy-sp-hollow {
      background: transparent !important;
      box-shadow: inset 0 0 0 1px var(--sy-sp-hollow-ring);
      color: var(--sy-text-muted);
      text-shadow: none;
    }
    .sy-sp-neutral {
      background: #2a2c31 !important;
      color: #8f9199;
      text-shadow: none;
    }
    .sy-sp-second {
      position: absolute;
      left: calc(var(--sy-sz) * -0.33);
      top: calc(var(--sy-sz) * 0.33);
      width: calc(var(--sy-sz) * 0.6);
      height: calc(var(--sy-sz) * 0.6);
      border-radius: 50%;
      box-shadow: 0 0 0 2px var(--sy-spinner-hole, var(--sy-bg-chrome));
      display: flex;
      align-items: center;
      justify-content: center;
      font: 600 calc(var(--sy-sz) * 0.23) / 1 'JetBrains Mono', ui-monospace, monospace;
      color: #fff;
    }
    .sy-sp-badge {
      position: absolute;
      right: calc(var(--sy-sz) * -0.1);
      bottom: calc(var(--sy-sz) * -0.1);
      width: max(11px, calc(var(--sy-sz) * 0.43));
      height: max(11px, calc(var(--sy-sz) * 0.43));
      border-radius: 50%;
      font: 700 max(7px, calc(var(--sy-sz) * 0.27)) / 1 Inter, system-ui, sans-serif;
      display: flex;
      align-items: center;
      justify-content: center;
      box-shadow: 0 0 0 2px var(--sy-spinner-hole, var(--sy-bg-chrome));
    }
    .sy-sp-badge[data-badge='asking'] {
      background: #e0a84c;
      color: #1b1406;
    }
    .sy-sp-badge[data-badge='held'] {
      background: #6aaefa;
      color: #0d1a2a;
      font-size: max(6px, calc(var(--sy-sz) * 0.2));
    }
    .sy-sp-badge[data-badge='done'] {
      background: #69b879;
      color: #0b1a0f;
      transition:
        opacity 550ms ease-out,
        transform 550ms ease-out;
    }
    :host(.sy-sp-done-fading) .sy-sp-badge[data-badge='done'] {
      opacity: 0;
      transform: scale(0.75);
    }
    .sy-sp-badge[data-badge='error'] {
      background: #e86b6b;
      color: #1e0b0b;
    }
    .sy-sp-badge[data-badge='you'] {
      background: #2f6fd6;
      color: #fff;
    }
    @keyframes sy-spin {
      to {
        transform: rotate(360deg);
      }
    }
    @keyframes sy-drift {
      0% {
        transform: translateX(0);
      }
      100% {
        transform: translateX(-66.6667%);
      }
    }
    @keyframes sy-breath {
      0%,
      100% {
        opacity: 0.62;
      }
      50% {
        opacity: 1;
      }
    }
    @keyframes sy-blink {
      0%,
      100% {
        opacity: 1;
      }
      50% {
        opacity: 0.35;
      }
    }
    @keyframes sy-pulse {
      0%,
      100% {
        box-shadow:
          0 0 0 2px var(--sy-spinner-hole, var(--sy-bg-chrome)),
          0 0 0 2px var(--sy-sp-working-pulse-0);
      }
      50% {
        box-shadow:
          0 0 0 2px var(--sy-spinner-hole, var(--sy-bg-chrome)),
          0 0 0 3.5px var(--sy-sp-working-pulse-50);
      }
    }
    @keyframes sy-ripple {
      0% {
        box-shadow: 0 0 0 0 var(--sy-sp-speaking-ripple-0);
      }
      100% {
        box-shadow: 0 0 0 calc(var(--sy-sz) * 0.2) var(--sy-sp-speaking-ripple-100);
      }
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-sp-ring,
      .sy-sp-ripple,
      .sy-sp-drift::before,
      .sy-sp-second::before,
      .sy-sp-orbit,
      .sy-sp-dot,
      .sy-sp-shells {
        animation: none !important;
      }
      .sy-sp-badge[data-badge='done'] {
        transition: none !important;
      }
      .sy-sp-ripple {
        box-shadow: 0 0 0 2px var(--sy-sp-speaking-ripple-static);
      }
    }
  `,
})
export class ActivitySpinnerComponent {
  readonly state = input<SpinnerState>('done');
  /** The machine(s) it runs on: the first fills the avatar, a second peeks behind. */
  readonly machines = input<readonly SpinnerMachine[]>([]);
  /** The agent (for the glyph and the accessible name). */
  readonly agent = input('');
  /** Show the agent's mark in the centre on a neutral grey fill (Fleet rows). */
  readonly glyph = input(false);
  /** Show the agent's mark in the centre on the machine's load fill (Live work), with a focused activity tooltip. */
  readonly agentMark = input(false);
  /** The centre shows the machine's OS mark (Apple, Windows, Linux) instead of its initials, on the same load fill. */
  readonly osMark = input(false);
  readonly coarse = input(false);
  readonly tps = input<number | undefined>(undefined);
  readonly size = input(30);
  /** Overrides the generated accessible name / title. */
  readonly label = input('');
  /** Shells and sub-agents beside the main loop (badge and orbiting dots). */
  readonly detail = input<SpinnerDetail | null>(null);
  /** True while the done checkmark badge is fading out before transitioning to idle. */
  readonly fading = input(false);
  readonly orbit = computed(() => {
    const d = this.detail();
    return d && d.subs.length ? orbitDots(d.subs) : null;
  });

  private readonly view = computed(() =>
    this.machines()
      .slice(0, 2)
      .map((m) => ({ initials: machineInitials(m.name), fill: heatFill(m.heat) })),
  );
  readonly first = computed(() => this.view()[0] ?? null);
  readonly second = computed(() => (this.glyph() ? null : (this.view()[1] ?? null)));
  readonly avatarBg = computed(() => (this.glyph() ? null : (this.first()?.fill.background ?? null)));
  readonly osIcon = computed(() => (this.osMark() && !this.glyph() ? osMarkIcon(this.machines()[0]?.os) : ''));
  readonly glyphSize = computed(() => Math.max(9, Math.round(this.size() * 0.42)));
  readonly ripple = computed(() => `${rippleSeconds(this.tps())}s`);

  readonly badge = computed(() => {
    switch (this.state()) {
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

  readonly description = computed(() => {
    if (this.label()) return this.label();
    if (this.agentMark()) {
      return describeActivity(this.state(), { coarse: this.coarse(), tps: this.tps(), agent: this.agent(), detail: this.detail() });
    }
    return describeSpinner(this.state(), this.machines(), { coarse: this.coarse(), tps: this.tps(), agent: this.glyph() ? this.agent() : '', detail: this.detail() });
  });
}

/**
 * The machine's heat avatar on its own (Fleet rows, the footer machine list): the same
 * drifting fill without an activity ring. Rounded square at Fleet size, a dot in the footer.
 * With `osMark` the centre shows the machine's OS mark instead of its initials (Fleet).
 */
@Component({
  selector: 'sy-heat-avatar',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    role: 'img',
    '[attr.aria-label]': 'title()',
    '[style.width.px]': 'size()',
    '[style.height.px]': 'size()',
    '[style.border-radius]': "shape() === 'square' ? '12px' : '50%'",
    '[style.background]': 'fill().background',
    '[style.--sy-fill]': 'fill().background',
    '[style.animation-duration]': 'fill().drift',
    '[style.font-size.px]': 'size() * 0.3',
    '[class.sy-ha-drift]': 'heat() != null',
  },
  imports: [IconComponent, TooltipDirective],
  template: `<span class="sy-ha-wrap" [syTooltip]="title()">@if (osIcon(); as icon) {<app-icon class="sy-ha-os" aria-hidden="true" [name]="icon" [size]="osSize()" />} @else if (showInitials()) {<span aria-hidden="true">{{ initials() }}</span>}</span>`,
  styles: `
    :host {
      display: inline-flex;
      flex: none;
      align-items: center;
      justify-content: center;
      font-family: 'JetBrains Mono', ui-monospace, monospace;
      font-weight: 600;
      color: #fff;
      text-shadow: 0 1px 2px rgba(0, 0, 0, 0.5);
      vertical-align: middle;
    }
    .sy-ha-os {
      display: inline-flex;
      filter: drop-shadow(0 1px 2px rgba(0, 0, 0, 0.5));
    }
    .sy-ha-wrap {
      display: flex;
      align-items: center;
      justify-content: center;
      width: 100%;
      height: 100%;
    }
    /* Same compositor-only drift as the activity spinner's avatar. */
    :host(.sy-ha-drift) {
      position: relative;
      overflow: hidden;
      isolation: isolate;
      background: transparent !important;
    }
    :host(.sy-ha-drift)::before {
      content: '';
      position: absolute;
      left: 0;
      top: -100%;
      width: 300%;
      height: 300%;
      z-index: -1;
      background: var(--sy-fill);
      will-change: transform;
      animation-name: sy-ha-drift;
      animation-duration: inherit;
      animation-timing-function: ease-in-out;
      animation-iteration-count: infinite;
      animation-direction: alternate;
    }
    @keyframes sy-ha-drift {
      0% {
        transform: translateX(0);
      }
      100% {
        transform: translateX(-66.6667%);
      }
    }
    @media (prefers-reduced-motion: reduce) {
      :host(.sy-ha-drift)::before {
        animation: none !important;
      }
    }
  `,
})
export class HeatAvatarComponent {
  readonly machine = input.required<SpinnerMachine>();
  readonly size = input(44);
  readonly shape = input<'square' | 'round'>('round');
  readonly label = input('');
  /** The centre shows the machine's OS mark (Apple, Windows, Linux) instead of its initials; initials when the OS is unknown. */
  readonly osMark = input(false);
  readonly heat = computed(() => this.machine().heat);
  readonly fill = computed(() => heatFill(this.machine().heat));
  readonly initials = computed(() => machineInitials(this.machine().name));
  readonly showInitials = computed(() => this.size() >= 20);
  readonly osIcon = computed(() => (this.osMark() && this.size() >= 20 ? osMarkIcon(this.machine().os) : ''));
  readonly osSize = computed(() => Math.round(this.size() * 0.45));
  readonly title = computed(() => this.label() || describeMachine(this.machine()));
}
