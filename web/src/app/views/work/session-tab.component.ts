import { ChangeDetectionStrategy, Component, computed, effect, inject, input, output, signal, untracked, viewChild } from '@angular/core';
import { NgTemplateOutlet } from '@angular/common';
import { Router } from '@angular/router';
import { sidUrl } from '../../core/routing/sid-links';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { ObservedTranscriptStore } from '../../core/state/observed-transcript.store';
import { FleetStore } from '../../core/state/fleet.store';
import { SessionHandoffStore } from '../../core/state/session-handoff.store';
import { WorkItem, isManagedChatItem } from '../../core/state/work-logic';
import { ObserveStore } from '../observe/observe.store';
import { SessionChatComponent } from '../../features/chat/session-chat.component';
import { AdoptButtonComponent } from '../../features/control/adopt-button.component';
import { ReleaseButtonComponent } from '../../features/control/release-button.component';
import { SessionControlsComponent } from '../../features/control/session-controls.component';
import { KeepToggleComponent } from '../../features/control/keep-toggle.component';
import { EndSessionButtonComponent } from '../../features/control/end-session-button.component';
import { WorkStore } from '../../core/state/work.store';
import { XtermPaneComponent } from '../../features/terminal/xterm-pane.component';
import { IconComponent } from '../../shared/icon.component';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ControlLabelComponent } from '../control-label.component';
import { ItemSpinnerComponent } from '../item-spinner.component';
import { phoneSignal } from '../media';
import { ViewUiStore } from '../view-ui.store';
import { TakeControlService } from '../take-control.service';
import { ObservedTranscriptComponent } from './observed-transcript.component';
import { PlacementWhyComponent } from './placement-why.component';
import { DisplayIdPipe } from '../../shared/display-id.pipe';
import { SessionTokenMeterComponent } from '../../shared/session-token-meter.component';
import { tokensFromChat } from '../../shared/token-format';

/**
 * An agent session as a Work tab: the GOAL / NOW strip with its controls, and the
 * session itself (the live terminal for agent CLIs and shells, the transcript and a reply
 * box for agent chats).
 */
@Component({
  selector: 'sy-session-tab',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [DisplayIdPipe, NgTemplateOutlet, ItemSpinnerComponent, ControlLabelComponent, SessionControlsComponent, AdoptButtonComponent, ReleaseButtonComponent, KeepToggleComponent, EndSessionButtonComponent, XtermPaneComponent, SessionChatComponent, ObservedTranscriptComponent, PlacementWhyComponent, IconComponent, TooltipDirective, SessionTokenMeterComponent],
  host: { class: 'flex flex-col min-h-0 h-full' },
  template: `
    @let it = item();
    <div class="flex flex-wrap items-center gap-x-4 gap-y-1.5 px-4 py-2 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)] fs-12.5" data-testid="session-strip">
      <sy-item-spinner [item]="it" [size]="22" [wordless]="true" class="shrink-0" />
      <sy-control-label [label]="it.control" />
      <span class="min-w-0 max-w-[40%] truncate"><span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] mr-1">GOAL</span>{{ it.goal }}</span>
      <span class="min-w-0 flex-1 truncate" aria-live="polite" [syTooltip]="it.nowTitle"><span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] mr-1">NOW</span>{{ it.now }}</span>
      <span class="hidden xl:inline font-mono-ide fs-11 text-[var(--sy-text-muted)]">{{ it.sid | displayId }} · {{ it.machine }}</span>
      <sy-session-token-meter class="hidden sm:inline" [totals]="tokenTotals()" />
      @if (it.observed) {
        <span class="fs-11.5 text-[var(--sy-text-muted)]" data-testid="session-observed">observed: started {{ it.observedClient ? 'in ' + it.observedClient : 'outside Syre' }}</span>
      }
      <!-- The session's actions: here on a wide screen, along the bottom on a phone. -->
      <ng-template #actions>
        @if (!it.observed) {
          <sy-session-controls [kind]="it.kind" [sessionId]="it.id" [status]="it.status" [showHold]="it.live" />
        } @else if (it.sessionKind !== 'terminal') {
          <sy-adopt-button [taskId]="it.id" [agent]="it.agent" [status]="it.status" />
        }
        @if (it.kind === 'chat' && (it.status === 'working' || it.status === 'starting' || it.status === 'awaiting_decision')) {
          <button type="button" class="sy-btn sy-btn-sm sy-btn-danger" data-testid="session-stop-turn" (click)="agentChat.cancel(it.id)" aria-label="Stop the turn">
            <app-icon name="stop" [size]="10" />
            Stop
          </button>
        }
        @if (it.kind === 'chat') {
          <sy-end-session-button [chatId]="it.id" />
        }
        @if ((it.kind === 'task' && it.live && !it.observed) || managedChat()) {
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="take-control"
            [attr.aria-pressed]="hasControl()"
            [class.text-[var(--sy-blue)]]="hasControl()"
            (click)="takeControl.toggle(it.id, it.kind)"
            [syTooltip]="hasControl() ? (it.kind === 'chat' ? 'Hand this chat back to the Orchestrator' : 'Hand the terminal back to the agent') : (it.kind === 'chat' ? 'Take control to chat with this agent directly; nothing automatic touches it meanwhile' : 'Type into this terminal yourself; nothing automatic touches it meanwhile')"
          >
            <app-icon [name]="hasControl() ? 'unlock' : 'hand'" [size]="11" />
            {{ hasControl() ? 'Hand back' : 'Take control' }}
          </button>
        }
        @if (it.kind === 'chat' && it.workerId) {
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="session-open-terminal"
            [disabled]="!workerOnline()"
            [syTooltip]="workerOnline() ? 'Open a terminal on ' + it.machine + (it.chat?.cwd ? ' in ' + it.chat.cwd : '') : it.machine + ' is offline'"
            (click)="ui.openTerminal(it.workerId, it.chat?.cwd || '~')"
          >
            <app-icon name="shell" [size]="11" />
            Terminal
          </button>
        }
        @if (it.kind === 'chat' && it.chat?.agent_session_id) {
          <sy-release-button [chatId]="it.id" [status]="it.status" [hasAgentSession]="true" />
        }
        @if (it.sid) {
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm"
            [attr.aria-label]="copiedLink() ? 'Link copied' : 'Copy link'"
            [syTooltip]="copiedLink() ? 'Copied link' : 'Copy link to this session'"
            data-testid="copy-session-link"
            (click)="copyLink(it.sid)"
          >
            <app-icon [name]="copiedLink() ? 'check' : 'link'" [size]="13" />
          </button>
        }
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm"
          [attr.aria-pressed]="pinned()"
          [attr.aria-label]="pinned() ? 'Unpin from Observe' : 'Pin to Observe'"
          [syTooltip]="pinned() ? 'Unpin from Observe' : 'Pin to Observe'"
          data-testid="pin-to-observe"
          (click)="observe.togglePin(it.id)"
        >
          <app-icon name="split" [size]="13" />
        </button>
        <sy-keep-toggle [kind]="it.kind" [id]="it.id" [keep]="work.isKept(it.id)" [compact]="true" />
        @if (it.kind === 'task' && !it.observed) {
          <sy-placement-why [taskId]="it.id" />
        }
      </ng-template>
      @if (!phone()) {
        <div class="flex flex-wrap items-center gap-1 min-w-0 max-w-full">
          <ng-container [ngTemplateOutlet]="actions" />
        </div>
      }
    </div>
    <div class="flex-1 min-h-0">
      @if (it.kind === 'chat') {
        <sy-session-chat
          class="h-full"
          [chatId]="it.id"
          [readOnly]="readOnly()"
          [readOnlyNote]="readOnlyNote()"
          [canInlineRename]="true"
          (takeControl)="takeControl.set(it.id, true, 'chat')"
          (requestRename)="requestRename.emit()"
        />
      } @else if (it.observed && it.sessionKind !== 'terminal') {
        <sy-observed-transcript class="block h-full" [taskId]="it.id" [agent]="it.agent" />
      } @else {
        @defer (on immediate) {
          <app-xterm-pane class="block h-full" [taskId]="it.id" [visible]="true" [bare]="true" />
        } @placeholder {
          <div class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]" role="status">Loading terminal…</div>
        }
      }
    </div>
    <!-- On a phone the actions sit along the bottom, in thumb reach. They wrap: one
         unwrapped row is wider than the screen, and focusing the terminal then scrolls the
         whole tab sideways under the quick keys (SYR-WKJM6). -->
    @if (phone()) {
      <div class="flex flex-wrap items-center gap-1 px-2 py-1 shrink-0 bg-[var(--sy-bg-chrome)] border-t border-[var(--sy-hairline)]" data-testid="session-actions">
        <ng-container [ngTemplateOutlet]="actions" />
      </div>
    }
  `,
})
export class SessionTabComponent {
  readonly item = input.required<WorkItem>();
  readonly requestRename = output<void>();
  readonly agentChat = inject(AgentChatStore);
  readonly takeControl = inject(TakeControlService);
  readonly ui = inject(ViewUiStore);
  readonly observe = inject(ObserveStore);
  readonly work = inject(WorkStore);
  private readonly fleet = inject(FleetStore);
  private readonly handoff = inject(SessionHandoffStore);
  private readonly router = inject(Router);
  private readonly observedTranscripts = inject(ObservedTranscriptStore);
  readonly sessionChat = viewChild(SessionChatComponent);
  readonly hasControl = computed(() => this.takeControl.has(this.item().id));
  readonly tokenTotals = computed(() => {
    const it = this.item();
    if (it.observed) return this.observedTranscripts.views()[it.id]?.tokens ?? null;
    return tokensFromChat(it.chat);
  });
  readonly managedChat = computed(() => isManagedChatItem(this.item()));
  readonly readOnly = computed(() => this.managedChat() && !this.hasControl());
  readonly readOnlyNote = computed(() => {
    switch (this.item().origin) {
      case 'autopilot':
        return 'Managed by Autopilot · Read-only';
      case 'review':
        return 'Cross-review · Read-only';
      default:
        return 'Managed by Orchestrator · Read-only';
    }
  });
  readonly workerOnline = computed(() => {
    const id = this.item().workerId;
    return !!id && this.fleet.workersById()[id]?.status === 'online';
  });
  readonly pinned = computed(() => this.observe.isPinned(this.item().id));
  readonly copiedLink = signal(false);
  readonly phone = phoneSignal();

  constructor() {
    // If an armed "Adopt when idle" finishes while this observed tab is open, switch to
    // the newly adopted Syre chat automatically.
    effect(() => {
      const done = this.handoff.lastAdopted();
      const it = untracked(() => this.item());
      if (done && done.state === 'adopted' && done.task_id === it.id) {
        const target = done.chat_sid || done.chat_id;
        if (target) {
          untracked(() => void this.router.navigate(['/work', target]));
        }
      }
    });
  }

  focusPromptIfPinned(): boolean {
    return this.sessionChat()?.focusPromptIfPinned() ?? false;
  }

  async copyLink(sid: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(sidUrl(sid));
      this.copiedLink.set(true);
      setTimeout(() => this.copiedLink.set(false), 1600);
    } catch {
      // ignore
    }
  }
}
