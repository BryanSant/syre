import { ChangeDetectionStrategy, Component, computed, effect, inject, input, signal, untracked } from '@angular/core';
import { AdoptObservedResult } from '../../core/models/control.models';
import { SessionHandoffStore } from '../../core/state/session-handoff.store';
import { IconComponent } from '../../shared/icon.component';
import { PopoverComponent, PopoverTriggerDirective } from '../../shared/popover.component';
import { TooltipDirective } from '../../shared/tooltip.directive';

/**
 * Generic post-Release banner shown in place of the chat composer when a session has
 * been released from Syre (SYR-HY0DX). Shows the Session ID and working directory for
 * any external client (IDE, desktop app, CLI), an optional copyable CLI resume hint,
 * and a Re-adopt button if the user decides to continue in Syre instead.
 */
@Component({
  selector: 'sy-released-banner',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, PopoverComponent, PopoverTriggerDirective, TooltipDirective],
  host: { class: 'block' },
  template: `
    <div
      class="rounded-[var(--sy-radius-xl)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-2)] px-4 py-3 space-y-2.5"
      data-testid="chat-released-banner"
    >
      <div class="flex flex-wrap items-start gap-2">
        <app-icon name="release" [size]="14" class="mt-0.5 text-[var(--sy-text-muted)] shrink-0" />
        <div class="flex-1 min-w-0">
          <div class="fs-12.5 font-semibold text-[var(--sy-text)]">Released from Syre</div>
          <p class="m-0 fs-12 text-[var(--sy-text-secondary)]">
            Syre closed its engine for this session so another client (CLI, IDE, desktop app) can safely open it.
          </p>
        </div>

        <sy-popover
          label="Re-adopt session"
          role="dialog"
          placement="top-end"
          panelClass="w-[300px] p-3"
          [closeOnSelect]="false"
          [manualToggle]="true"
          [(open)]="conflictOpen"
        >
          <button
            type="button"
            syPopoverTrigger
            class="sy-btn sy-btn-sm sy-btn-primary shrink-0"
            data-testid="chat-readopt"
            [disabled]="busy()"
            (click)="onReadopt($event)"
            syTooltip="Bring this session back under Syre's management"
          >
            <app-icon name="adopt" [size]="11" />
            <span>Re-adopt</span>
          </button>

          @if (conflict(); as c) {
            <div class="space-y-2">
              @if (c.state === 'cannot_stop') {
                <div class="fs-12 font-semibold text-[var(--sy-text)]">Open in another app</div>
                <p class="m-0 fs-12 text-[var(--sy-text-secondary)]">
                  {{ c.reason || 'Close this session in its app or terminal first, then click Re-adopt.' }}
                </p>
                <div class="flex justify-end">
                  <button type="button" class="sy-btn sy-btn-sm" (click)="closeConflict()">OK</button>
                </div>
              } @else {
                <div class="fs-12 font-semibold text-[var(--sy-text)]">Session open in PID {{ c.pid }}</div>
                <p class="m-0 fs-12 text-[var(--sy-text-secondary)]">
                  Another CLI process (PID {{ c.pid }}) opened this session. Re-adopting now will stop it and resume in Syre.
                </p>
                <div class="flex justify-end gap-1.5">
                  <button type="button" class="sy-btn sy-btn-sm" (click)="closeConflict()">Cancel</button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-danger"
                    data-testid="readopt-interrupt"
                    [disabled]="busy()"
                    (click)="forceReadopt()"
                  >
                    Stop &amp; re-adopt
                  </button>
                </div>
              }
            </div>
          } @else if (error()) {
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
          }
        </sy-popover>
      </div>

      <div class="flex flex-wrap items-center gap-x-4 gap-y-1 fs-11.5 text-[var(--sy-text-secondary)]">
        @if (effectiveSessionId(); as sid) {
          <span class="inline-flex items-center gap-1.5 min-w-0">
            <span class="text-[var(--sy-text-muted)]">Session</span>
            <code class="font-mono-ide text-[var(--sy-text)] truncate max-w-[240px]" data-testid="released-session-id">{{ sid }}</code>
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm"
              aria-label="Copy session ID"
              [syTooltip]="copied() === 'sid' ? 'Copied' : 'Copy session ID'"
              (click)="copy('sid', sid)"
            >
              <app-icon [name]="copied() === 'sid' ? 'check' : 'copy'" [size]="11" />
            </button>
          </span>
        }
        @if (effectiveCwd(); as dir) {
          <span class="inline-flex items-center gap-1.5 min-w-0">
            <span class="text-[var(--sy-text-muted)]">Folder</span>
            <code class="font-mono-ide text-[var(--sy-text)] truncate max-w-[280px]" [title]="dir">{{ dir }}</code>
          </span>
        }
      </div>

      @if (cliCommand(); as cmd) {
        <div class="space-y-1">
          <div class="fs-11 text-[var(--sy-text-muted)]">To continue in a terminal:</div>
          <div class="flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-bg)]/70 border border-[var(--sy-hairline)] px-2.5 py-1.5">
            <code class="flex-1 min-w-0 font-mono-ide fs-11.5 text-[var(--sy-text)] overflow-x-auto whitespace-nowrap" data-testid="released-cli-command">{{ cmd }}</code>
            <button
              type="button"
              class="sy-btn sy-btn-sm shrink-0"
              data-testid="copy-release-command"
              (click)="copy('cmd', cmd)"
            >
              <app-icon [name]="copied() === 'cmd' ? 'check' : 'copy'" [size]="11" />
              <span>{{ copied() === 'cmd' ? 'Copied' : 'Copy' }}</span>
            </button>
          </div>
        </div>
      }
    </div>
  `,
})
export class ReleasedBannerComponent {
  readonly chatId = input.required<string>();
  readonly sessionId = input('');
  readonly cwd = input('');

  private readonly handoff = inject(SessionHandoffStore);

  readonly hint = computed(() => this.handoff.releaseHint(this.chatId()));
  readonly effectiveSessionId = computed(() => this.hint()?.session_id || this.sessionId());
  readonly effectiveCwd = computed(() => this.hint()?.cwd || this.cwd());
  readonly cliCommand = computed(() => this.hint()?.cli_command || '');

  readonly copied = signal<'sid' | 'cmd' | null>(null);
  readonly busy = signal(false);
  readonly conflictOpen = signal(false);
  readonly conflict = signal<AdoptObservedResult | null>(null);
  readonly error = signal('');

  constructor() {
    effect(() => {
      const id = this.chatId();
      untracked(() => void this.handoff.ensureReleaseHint(id));
    });
  }

  closeConflict(): void {
    this.conflictOpen.set(false);
    this.conflict.set(null);
    this.error.set('');
  }

  async copy(kind: 'sid' | 'cmd', text: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(text);
      this.copied.set(kind);
      setTimeout(() => {
        if (this.copied() === kind) this.copied.set(null);
      }, 1600);
    } catch {
      // ignore clipboard denial
    }
  }

  async onReadopt(ev: MouseEvent): Promise<void> {
    ev.stopPropagation();
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    this.conflict.set(null);
    try {
      const res = await this.handoff.readopt(this.chatId(), 'auto');
      if (res.state === 'adopted') {
        this.closeConflict();
      } else {
        this.conflict.set(res);
        this.conflictOpen.set(true);
      }
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not re-adopt session');
      this.conflictOpen.set(true);
    } finally {
      this.busy.set(false);
    }
  }

  async forceReadopt(): Promise<void> {
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    try {
      const res = await this.handoff.readopt(this.chatId(), 'interrupt');
      if (res.state === 'adopted') {
        this.closeConflict();
      } else {
        this.conflict.set(res);
      }
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not re-adopt session');
    } finally {
      this.busy.set(false);
    }
  }
}
