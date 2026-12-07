import { ChangeDetectionStrategy, Component, Injector, OnInit, afterNextRender, computed, effect, inject, input, signal, untracked, viewChild } from '@angular/core';
import { AgentAccount, AgentChatCreateRequest, ChatStatus } from '../../core/models/agent-chat.models';
import { accountHealth, alternativeAccounts } from '../../core/models/agent-usage';
import { ChatSession } from '../../core/models/syre.models';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { ApiClientService } from '../../core/services/api-client.service';
import { AgentAccountsStore } from '../../core/state/agent-accounts.store';
import { ActivityStore } from '../../core/state/activity.store';
import { AgentChatStore } from '../../core/state/agent-chat.store';
import { chatAlive, chatTitle } from '../../core/state/activity-logic';
import { ATTACHMENT_MARKER } from '../../core/state/chat-transcript';
import { FleetStore } from '../../core/state/fleet.store';
import { OrchestratorStore, isAgentChat, isOrchestratorChat } from '../../core/state/orchestrator.store';
import { ConfirmDialogService } from '../../shared/confirm-dialog/confirm-dialog.service';
import { IconComponent } from '../../shared/icon.component';
import { ViewUiStore } from '../../views/view-ui.store';
import { ALL_MACHINES, MachineTarget, isAllMachines } from '../../shared/machines/machine-target';
import { PopoverComponent, PopoverTriggerDirective } from '../../shared/popover.component';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { SessionTokenMeterComponent } from '../../shared/session-token-meter.component';
import { tokensFromChat } from '../../shared/token-format';
import { causeLine } from '../../core/models/control.models';
import { SessionControlsComponent } from '../control/session-controls.component';
import { ReleaseButtonComponent } from '../control/release-button.component';
import { KeepToggleComponent } from '../control/keep-toggle.component';
import { EndSessionButtonComponent } from '../control/end-session-button.component';
import { BackgroundJobsComponent } from './background-jobs/background-jobs.component';
import { ReleasedBannerComponent } from './released-banner.component';
import { ChatComposerComponent, ComposerSubmit } from './composer/chat-composer.component';
import { ComposerSelection, emptySelection, findModel, normalizeSelection, pickDefaultAccount } from './composer/composer-logic';
import {
  SlashCommandInvocation,
  buildChatSlashCommands,
  formatSlashHelp,
  matchOptionByQuery,
} from './composer/slash-commands';
import { apiOrchestratorItems } from './api-orchestrator-adapter';
import { ReloginService, reloginRequest } from './relogin.service';
import { StatusPillComponent, activityTranscriptSubtitle } from './status-pill.component';
import { ElicitationAnswer } from './transcript/elicitation-card.component';
import { ChatTranscriptComponent } from './transcript/chat-transcript.component';

const LAST_SELECTION_KEY = 'syre.composer.last';

function loadLastSelection(): Partial<ComposerSelection> {
  try {
    return JSON.parse(localStorage.getItem(LAST_SELECTION_KEY) || '{}') as Partial<ComposerSelection>;
  } catch {
    return {};
  }
}

function saveLastSelection(sel: ComposerSelection): void {
  try {
    const { workerId, accountId, model, effort, approvalMode } = sel;
    localStorage.setItem(LAST_SELECTION_KEY, JSON.stringify({ workerId, accountId, model, effort, approvalMode }));
  } catch {
    // storage unavailable
  }
}

export function chatTitleFrom(text: string): string {
  const line = text.split('\n').find((l) => l.trim()) ?? 'New session';
  const t = line.trim();
  return t.length > 60 ? `${t.slice(0, 57)}…` : t;
}

/**
 * The request for a new Orchestrator chat with the composer's choices: titled by its
 * first prompt, or untitled ("New session") when made before one.
 */
function orchestratorChatRequest(sel: ComposerSelection, account: AgentAccount, title: string): AgentChatCreateRequest {
  return {
    title,
    title_source: title ? 'prompt' : 'default',
    worker_id: sel.workerId || undefined,
    agent: account.agent,
    account_id: account.id,
    model: sel.model || undefined,
    effort: sel.effort || undefined,
    approval_mode: sel.approvalMode || undefined,
    cwd: sel.cwd || '~',
    fleet_tools: true,
  };
}

/** The main chat tab: chat switcher + status, transcript, composer. */
@Component({
  selector: 'app-chat-view',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    IconComponent,
    TooltipDirective,
    SessionTokenMeterComponent,
    PopoverComponent,
    PopoverTriggerDirective,
    StatusPillComponent,
    ChatTranscriptComponent,
    ChatComposerComponent,
    BackgroundJobsComponent,
    SessionControlsComponent,
    ReleaseButtonComponent,
    ReleasedBannerComponent,
    KeepToggleComponent,
    EndSessionButtonComponent,
  ],
  template: `
    <div class="relative flex flex-col h-full w-full bg-[var(--sy-surface-0)]">
      @if (showWelcome()) {
        <div aria-hidden="true" class="pointer-events-none select-none absolute inset-0 overflow-hidden">
          <img
            src="logo.svg"
            alt=""
            data-testid="chat-empty-watermark"
            class="absolute top-0 left-0 ml-[-16%] w-[1080px] h-[1080px] max-w-none shrink-0 -rotate-[22deg] grayscale opacity-[var(--sy-watermark-opacity)]"
          />
        </div>
      }
      <!-- Header -->
      <header class="relative flex items-center gap-2 px-3 sm:px-4 h-12 shrink-0">
        @if (renaming() && canRename()) {
          <form class="flex items-center gap-1.5" (submit)="$event.preventDefault(); commitRename()">
            <label class="sy-sr-only" for="sy-chat-rename">Chat title</label>
            <input
              id="sy-chat-rename"
              type="text"
              autofocus
              class="h-8 w-[240px] rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 fs-12.5 text-[var(--sy-text)] outline-none focus-visible:bg-[var(--sy-focus-bg)]"
              [value]="renameDraft()"
              (input)="renameDraft.set($any($event.target).value)"
              (keydown.escape)="renaming.set(false)"
            />
            <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary">Save</button>
            <button type="button" class="sy-btn sy-btn-sm" (click)="renaming.set(false)">Cancel</button>
          </form>
        } @else {
          <sy-popover label="Chats" placement="bottom-start" panelClass="w-[340px] max-h-[420px] overflow-y-auto" [(open)]="switcherOpen">
            <button type="button" syPopoverTrigger class="sy-btn gap-2 -ml-1.5 max-w-[38vw] sm:max-w-[min(46vw,320px)]" data-testid="chat-switcher" [attr.aria-label]="'Chat: ' + title()">
              @if (active(); as s) {
                <app-icon [name]="s.agent || 'orchestrator'" [size]="18" />
              }
              <span class="truncate fs-13 font-semibold text-[var(--sy-text)]" [class.italic]="titleUntitled()">{{ title() }}</span>
              <svg aria-hidden="true" width="12" height="12" viewBox="0 0 10 10" fill="none" stroke="currentColor" stroke-width="1.5" class="shrink-0 opacity-70">
                <path d="M2.5 4 5 6.5 7.5 4" stroke-linecap="round" stroke-linejoin="round" />
              </svg>
            </button>
            <button
              type="button"
              role="menuitem"
              class="sy-menu-item items-center"
              data-testid="menu-new-chat"
              [disabled]="clearQueued()"
              [attr.aria-disabled]="clearQueued() ? 'true' : null"
              [syTooltip]="clearQueued() ? 'New chat queued — will start when this turn finishes (stop the turn to cancel)' : ''"
              (click)="newChat()"
            >
              <app-icon name="plus" [size]="16" />
              <span class="sy-menu-label">{{ clearQueued() ? 'New chat queued' : 'New chat' }}</span>
            </button>
            @if (switcherSessions().length) {
              <div class="sy-menu-sep"></div>
            }
            @for (s of switcherSessions(); track s.id) {
              <button
                type="button"
                role="menuitemradio"
                class="sy-menu-item items-center"
                [attr.aria-checked]="s.id === orch.activeSessionId()"
                [attr.data-chat]="s.id"
                (click)="select(s)"
              >
                <app-icon [name]="s.agent || 'orchestrator'" [size]="16" />
                <span class="flex-1 min-w-0">
                  @let ttl = sessionTitle(s);
                  <span class="sy-menu-label block truncate" [class.italic]="ttl.untitled">{{ ttl.text }}</span>
                  <span class="sy-menu-desc block truncate">{{ sessionSubtitle(s) }}</span>
                </span>
                @if (statusOf(s); as st) {
                  @if (st !== 'idle' && st !== 'ready' && st !== 'dormant') {
                    <sy-status-pill [status]="st" [compact]="true" />
                  } @else if (isLive(s)) {
                    <span class="h-2 w-2 rounded-full bg-[var(--sy-green)] shrink-0" data-testid="chat-live-dot" syTooltip="Agent engine running" aria-label="Running"></span>
                  } @else if (isAgentSession(s)) {
                    <span class="fs-10.5 text-[var(--sy-text-muted)] shrink-0" data-testid="chat-dormant-badge">Dormant</span>
                  }
                }
              </button>
            }
            @if (standaloneHistorySessions().length) {
              <div class="sy-menu-sep"></div>
              <div class="px-2.5 py-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Agent chats</div>
              @for (s of standaloneHistorySessions(); track s.id) {
                <button
                  type="button"
                  role="menuitem"
                  class="sy-menu-item items-center"
                  [attr.data-chat]="s.id"
                  (click)="openStandalone(s)"
                >
                  <app-icon [name]="s.agent || 'orchestrator'" [size]="16" />
                  <span class="flex-1 min-w-0">
                    @let ttl = sessionTitle(s);
                    <span class="sy-menu-label block truncate" [class.italic]="ttl.untitled">{{ ttl.text }}</span>
                    <span class="sy-menu-desc block truncate">{{ sessionSubtitle(s) }}</span>
                  </span>
                  @if (statusOf(s); as st) {
                    @if (st !== 'idle' && st !== 'ready' && st !== 'dormant') {
                      <sy-status-pill [status]="st" [compact]="true" />
                    } @else if (isLive(s)) {
                      <span class="h-2 w-2 rounded-full bg-[var(--sy-green)] shrink-0" data-testid="chat-live-dot" syTooltip="Agent engine running" aria-label="Running"></span>
                    } @else {
                      <span class="fs-10.5 text-[var(--sy-text-muted)] shrink-0" data-testid="chat-dormant-badge">Dormant</span>
                    }
                  }
                </button>
              }
            }
          </sy-popover>

          <div aria-live="polite" class="shrink-0 max-w-[45%] overflow-hidden hidden sm:flex items-center">
            @if (active()) {
              <sy-status-pill [status]="status()" [subtitle]="subtitle()" [activity]="activity()" data-testid="header-status" />
            }
          </div>
          @if (active() && (status() === 'working' || status() === 'awaiting_decision' || status() === 'starting')) {
            <button type="button" class="sy-btn sy-btn-sm sy-btn-danger" data-testid="header-stop" (click)="stopTurn()">
              <app-icon name="stop" [size]="14" />
              Stop
            </button>
          }
          @if (active(); as s) {
            @if (isAgent()) {
              <sy-session-controls kind="chat" [sessionId]="s.id" [status]="status()" [compact]="true" />
              <sy-end-session-button [chatId]="s.id" />
            }
            @if (causeText()) {
              <span class="hidden lg:inline truncate fs-11 text-[var(--sy-text-muted)]" data-testid="header-cause">{{ causeText() }}</span>
            }
            @if (orchestratorHostName(); as host) {
              <button
                type="button"
                class="hidden md:inline-flex items-center gap-1 truncate fs-11 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]"
                data-testid="orchestrator-host"
                syTooltip="The machine this Orchestrator runs on. Change it in Settings → Orchestrator"
                (click)="ui.openSettings('orchestrator')"
              >
                <app-icon name="server" [size]="14" />
                Orchestrator on {{ host }}
              </button>
            }
            <sy-session-token-meter class="hidden sm:inline" [totals]="tokensFromChat(s)" />
          }
        }

        <span class="flex-1"></span>

        @if (active(); as s) {
          @if (!renaming()) {
            @if (isAgent() && s.agent_session_id) {
              <sy-release-button [chatId]="s.id" [status]="status()" [hasAgentSession]="true" [compact]="true" />
            }
            <sy-keep-toggle kind="chat" [id]="s.id" [keep]="!!s.keep" [compact]="true" />
          }
        }
        @if (active() && !renaming()) {
          @if (canRename()) {
            <button type="button" class="sy-icon-btn hidden sm:inline-flex" aria-label="Rename chat" syTooltip="Rename chat" (click)="startRename()">
              <app-icon name="edit" [size]="18" />
            </button>
          }
          <button type="button" class="sy-icon-btn sy-btn-danger hidden sm:inline-flex" data-testid="delete-chat" aria-label="Delete chat" syTooltip="Delete chat" (click)="deleteActive()">
            <app-icon name="trash" [size]="18" />
          </button>
        }
        <button
          type="button"
          class="sy-btn"
          (click)="newChat()"
          [disabled]="clearQueued()"
          data-testid="new-chat"
          [attr.aria-label]="clearQueued() ? 'New chat queued' : 'New chat'"
          [syTooltip]="clearQueued() ? 'New chat queued — will start when this turn finishes (stop the turn to cancel)' : ''"
        >
          <app-icon name="plus" [size]="16" />
          <span class="hidden sm:inline">{{ clearQueued() ? 'New chat queued' : 'New chat' }}</span>
        </button>
      </header>

      @if (active()) {
        <div class="sm:hidden flex items-center gap-2 px-3 pb-1" aria-hidden="true">
          <sy-status-pill [status]="status()" [subtitle]="subtitle()" [activity]="activity()" [compact]="true" />
        </div>
      }

      <!-- Body -->
      @if (!showWelcome() && active(); as s) {
        <sy-chat-transcript
          class="flex-1"
          [items]="items()"
          [status]="status()"
          [subtitle]="displaySubtitle()"
          [thinking]="activity()?.state === 'thinking'"
          [source]="{ scope: 'chats', id: s.id }"
          [agent]="s.agent || ''"
          [accountLabel]="activeAccount()?.label || s.account_id || ''"
          [accountId]="s.account_id || ''"
          [alternatives]="alternatives()"
          [compactedAt]="s.compacted_at"
          [compactedBefore]="s.compacted_before"
          [pager]="transcript() ? agentChat.pager(s.id) : null"
          (answer)="respond($event)"
          (retry)="retry()"
          (switchAccount)="switchTo($event)"
          (keepWaiting)="keepWaiting($event)"
          (stop)="stopTurn()"
        />
      } @else {
        <div class="relative flex-1 min-h-0 overflow-hidden">
          <div class="h-full overflow-y-auto flex flex-col items-center justify-center px-6 text-center">
            <h2 class="fs-19 font-semibold tracking-tight text-[var(--sy-text)] mb-1.5">What should we work on?</h2>
            <p class="max-w-md fs-13 text-[var(--sy-text-secondary)] mb-6">
              Chat with your subscriptions from the Credential Vault, on any machine with the agent installed. No API key needed.
            </p>
            <div class="flex flex-wrap justify-center gap-1.5">
              @for (p of suggestions; track p.label) {
                <button type="button" class="sy-btn sy-btn-soft" (click)="composer()?.setDraft(p.prompt)">{{ p.label }}</button>
              }
            </div>
          </div>
        </div>
      }

      @if (hostBanner(); as b) {
        <div class="relative sy-chat-band">
          <div role="status" class="flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-amber-soft)] px-3 py-2 fs-12 text-[var(--sy-amber)]" data-testid="orchestrator-host-banner">
            <app-icon name="alert" [size]="13" />
            <span class="flex-1">{{ b }}</span>
          </div>
        </div>
      }
      @if (bannerError()) {
        <div class="relative sy-chat-band">
          <div role="alert" class="flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">
            <app-icon name="alert" [size]="13" />
            <span class="flex-1">{{ bannerError() }}</span>
            <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Dismiss" (click)="clearErrors()">
              <app-icon name="close" [size]="11" />
            </button>
          </div>
        </div>
      }

      <!-- Composer -->
      <div class="relative sy-chat-band pb-3 pt-2 shrink-0">
        @if (active(); as a) {
          @if (isReleased()) {
            <sy-released-banner [chatId]="a.id" [sessionId]="a.agent_session_id || ''" [cwd]="a.cwd || ''" />
          } @else {
            @if (dormant()) {
              <div role="status" class="mb-2 flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-1.5 fs-11.5 text-[var(--sy-text-muted)]" data-testid="dormant-banner">
                <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-text-muted)] opacity-60 shrink-0"></span>
                <span>Session dormant — no agent running. Send a message to revive.</span>
              </div>
            }
            <sy-background-jobs [activity]="activityStore.forChat(a.id)" sessionKind="chat" [sessionId]="a.id" />
          }
        }
        @if (!isReleased()) {
          <sy-chat-composer
            [accounts]="composerAccounts()"
            [(selection)]="selection"
            [mode]="isApiChat() ? 'api' : 'agent'"
            [busy]="busy()"
            [contextLocked]="!!active()"
            [scopeMode]="isOrchestratorChat()"
            [scope]="scope()"
            (scopeChange)="onScopeChange($event)"
            [workFolder]="workFolder()"
            (workFolderChange)="onWorkFolderChange($event)"
            [sessionId]="orch.activeSessionId()"
            [approvalNote]="active() ? 'Changes apply live when the agent supports it, otherwise from the next turn.' : ''"
            [blockedReason]="creating() ? 'Starting the chat…' : status() === 'suspended' ? 'Suspended: resume the chat to continue' : ''"
            [commands]="slashCommands()"
            (submitted)="submit($event)"
            (command)="onSlashCommand($event)"
            (stop)="stopTurn()"
            (controlChange)="onControlChange($event)"
            (refreshAccounts)="accounts.refresh()"
            (showRelogin)="showRelogin($event)"
          />
        }
      </div>
    </div>
  `,
})
export class ChatViewComponent implements OnInit {
  readonly tokensFromChat = tokensFromChat;
  readonly orch = inject(OrchestratorStore);
  readonly activityStore = inject(ActivityStore);
  readonly agentChat = inject(AgentChatStore);
  readonly accounts = inject(AgentAccountsStore);
  private readonly fleet = inject(FleetStore);
  private readonly socket = inject(SyreSocketService);
  private readonly relogin = inject(ReloginService);
  private readonly confirmDialog = inject(ConfirmDialogService);
  private readonly injector = inject(Injector);
  readonly composer = viewChild(ChatComposerComponent);
  readonly transcriptView = viewChild(ChatTranscriptComponent);
  readonly isReleased = computed(() => {
    const a = this.active();
    return !!a && (this.status() === 'released' || a.status === 'released');
  });

  /** Disabled when hosted inside the pinned Orchestrator tab, which is never renameable. */
  readonly allowRename = input(true);

  readonly switcherOpen = signal(false);
  readonly renaming = signal(false);
  readonly renameDraft = signal('');
  readonly creating = signal(false);
  /** Workspace folders: each chat's effective one, the fleet's, and a new chat's choice (SYR-W3SVZ). */
  private readonly chatFolders = signal<Record<string, string>>({});
  private readonly fleetFolder = signal('');
  readonly pendingFolder = signal('');
  readonly workFolder = computed(() => {
    const s = this.active();
    return s ? (this.chatFolders()[s.id] ?? this.fleetFolder()) : this.pendingFolder() || this.fleetFolder();
  });

  /** A new Orchestrator chat's machines, saved once the chat exists. */
  readonly pendingScope = signal<MachineTarget>(ALL_MACHINES);
  readonly selection = signal<ComposerSelection>(emptySelection());
  private draftSeeded = false;

  readonly suggestions = [
    { label: 'Review my changes', prompt: 'Review the uncommitted changes in this checkout and point out bugs.' },
    { label: 'Fix failing tests', prompt: 'Run the tests, find the failures and fix them.' },
    { label: 'Explain this repo', prompt: 'Give me a quick tour of this repository: layout, entry points and how to run it.' },
  ];

  readonly active = computed(() => this.orch.sessions().find((s) => s.id === this.orch.activeSessionId()) ?? null);
  /** Orchestrator chats shown in the switcher (newest first). */
  readonly switcherSessions = computed(() => {
    const activeId = this.orch.activeSessionId();
    return this.orch
      .sessions()
      .filter((s) => isOrchestratorChat(s) || s.id === activeId)
      .sort((a, b) => Date.parse(b.updated_at || b.created_at || '') - Date.parse(a.updated_at || a.created_at || ''));
  });
  /** Standalone agent chats (including dormant history) shown under "Agent chats" in the switcher. */
  readonly standaloneHistorySessions = computed(() => {
    const activeId = this.orch.activeSessionId();
    return this.orch
      .sessions()
      .filter((s) => isAgentChat(s) && !isOrchestratorChat(s) && s.id !== activeId)
      .sort((a, b) => Date.parse(b.updated_at || b.created_at || '') - Date.parse(a.updated_at || a.created_at || ''))
      .slice(0, 20);
  });
  /** True when viewing a persisted agent chat whose engine process is currently closed. */
  readonly dormant = computed(() => {
    const s = this.active();
    if (!s || !isAgentChat(s)) return false;
    if (s.status === 'ready') return false;
    const st = this.status();
    if (st === 'released' || s.status === 'released' || st === 'suspended' || st === 'working' || st === 'starting' || st === 'awaiting_decision') return false;
    if (this.items().length === 0 && !s.agent_session_id) return false;
    return !chatAlive(s, this.fleet.workers());
  });
  readonly isApiChat = computed(() => !!this.active() && !isAgentChat(this.active()));
  readonly isAgent = computed(() => !!this.active() && isAgentChat(this.active()));
  readonly canRename = computed(() => this.allowRename() && !!this.active() && !isOrchestratorChat(this.active()));
  readonly slashCommands = computed(() =>
    buildChatSlashCommands({
      hasActiveChat: !!this.active(),
      canNewChat: true,
      canRename: this.canRename(),
      canSwitchControls: !this.isApiChat(),
    }),
  );
  readonly ui = inject(ViewUiStore);
  private readonly api = inject(ApiClientService);

  /** The machine an open Orchestrator chat runs on (read-only; set in Settings, SYR-CNMDK). */
  readonly orchestratorHostName = computed(() => {
    const s = this.active();
    if (!s || !isAgentChat(s) || !s.fleet_tools) return '';
    return this.fleet.workersById()[s.worker_id ?? '']?.name || s.worker_id || '';
  });

  /** The Orchestrator's machine is offline, or the chosen one was and this chat fell back. */
  readonly hostBanner = computed(() => {
    const s = this.active();
    if (!s || !isAgentChat(s) || !s.fleet_tools) return '';
    const byId = this.fleet.workersById();
    const host = byId[s.worker_id ?? ''];
    if (host && host.status !== 'online') return `${host.name} is offline: the Orchestrator can't run until it is back.`;
    const chosen = this.fleet.settings().orchestrator_worker_id;
    const want = chosen ? byId[chosen] : undefined;
    if (want && host && want.id !== host.id && want.status !== 'online') {
      return `${want.name} (Settings → Orchestrator) is offline, so this chat runs on ${host.name}.`;
    }
    return '';
  });

  /** Where a new Orchestrator chat will run: the chosen machine while it is online. */
  private readonly orchestratorDraftHost = computed(() => {
    const chosen = this.fleet.settings().orchestrator_worker_id;
    return chosen && this.fleet.workersById()[chosen]?.status === 'online' ? chosen : '';
  });

  /** An Orchestrator chat (fleet tools on): its machine chip is where its work may go (SYR-FJA2T). */
  readonly isOrchestratorChat = computed(() => {
    const s = this.active();
    return s ? isAgentChat(s) && !!s.fleet_tools : true;
  });
  readonly scope = computed<MachineTarget>(() => {
    const s = this.active();
    return s ? (this.agentChat.scopes()[s.id]?.scope ?? ALL_MACHINES) : this.pendingScope();
  });

  /** "Suspended by you via the Syre UI" for user-caused states; empty otherwise. */
  readonly causeText = computed(() => {
    const s = this.active();
    const st = this.status();
    if (!s?.cause || s.cause.actor !== 'user') return '';
    if (st !== 'suspended' && st !== 'cancelled' && st !== 'failed') return '';
    return causeLine(st, s.cause);
  });
  private readonly activeTitle = computed(() => chatTitle(this.active() ?? { title: '' }));
  readonly titleUntitled = computed(() => this.activeTitle().untitled);
  readonly title = computed(() => this.activeTitle().text);
  readonly showWelcome = computed(() => {
    const s = this.active();
    if (!s) return true;
    return s.status === 'ready' && this.items().length === 0 && !this.busy();
  });

  readonly transcript = computed(() => {
    const s = this.active();
    return s && isAgentChat(s) ? this.agentChat.transcript(s.id) : null;
  });
  readonly items = computed(() => {
    const t = this.transcript();
    if (t) return t.items;
    return apiOrchestratorItems(this.orch.messages(), this.orch.streamingBuffer(), this.orch.activeToolCards());
  });
  readonly status = computed<ChatStatus>(() => {
    const t = this.transcript();
    if (t) return t.status;
    return this.orch.sending() ? 'working' : 'idle';
  });
  readonly activity = computed(() => {
    const s = this.active();
    return s && isAgentChat(s) ? (this.activityStore.forChat(s.id) ?? null) : null;
  });
  readonly subtitle = computed(() => this.transcript()?.subtitle ?? '');
  readonly displaySubtitle = computed(() => activityTranscriptSubtitle(this.activity(), this.subtitle()));
  readonly busy = computed(() => {
    const st = this.status();
    return !!this.active() && (st === 'working' || st === 'starting');
  });
  readonly turnRunning = computed(() => {
    const st = this.status();
    return !!this.active() && (st === 'working' || st === 'starting' || st === 'awaiting_decision');
  });
  /** Chat ID waiting to clear/start a new chat once its running turn finishes. */
  private readonly queuedClearChatId = signal<string | null>(null);
  readonly clearQueued = computed(() => {
    const id = this.active()?.id;
    return !!id && this.queuedClearChatId() === id && this.turnRunning();
  });

  readonly composerAccounts = computed(() => this.accounts.accountsFor(this.selection().workerId));
  readonly activeAccount = computed<AgentAccount | null>(() => {
    const s = this.active();
    return s?.account_id ? (this.accounts.find(s.account_id) ?? null) : null;
  });
  readonly alternatives = computed(() => {
    const s = this.active();
    const acct = this.activeAccount();
    return s?.worker_id && acct ? alternativeAccounts(acct, this.accounts.accountsFor(s.worker_id)) : [];
  });
  readonly bannerError = computed(() => this.agentChat.error() || this.orch.error());

  constructor() {
    // An Orchestrator chat's machines (later changes arrive over the socket) and folder.
    effect(() => {
      const s = this.active();
      if (s && isAgentChat(s) && s.fleet_tools) {
        untracked(() => {
          void this.agentChat.loadScope(s.id);
          if (this.chatFolders()[s.id] === undefined) {
            this.api
              .getChatWorkFolder(s.id)
              .then((v) => this.chatFolders.update((m) => ({ ...m, [s.id]: v.effective })))
              .catch(() => undefined);
          }
        });
      }
    });
    void this.api
      .getWorkspaceFolders()
      .then((f) => this.fleetFolder.set(f.effective))
      .catch(() => undefined);
    // Existing agent chat: mirror its settings into the composer and load its events.
    effect(() => {
      const id = this.orch.activeSessionId();
      const s = untracked(() => this.orch.sessions().find((x) => x.id === id));
      if (!s || !isAgentChat(s)) return;
      untracked(() => {
        this.selection.set({
          workerId: s.worker_id || '',
          accountId: s.account_id || '',
          model: s.model || '',
          effort: s.effort || '',
          approvalMode: s.approval_mode || '',
          cwd: s.cwd || '~',
          branch: '',
        });
        void this.agentChat.open(s.id);
      });
    });
    // New chat: seed machine/account/model from last use, settings and capabilities.
    effect(() => {
      const s = this.orch.activeSessionId();
      const loaded = this.accounts.loaded();
      const haveAccounts = this.accounts.accounts().length > 0;
      this.fleet.workers();
      this.orchestratorDraftHost();
      if (s) {
        this.draftSeeded = false;
        return;
      }
      untracked(() => this.seedDraft(loaded, haveAccounts));
    });
    // Fire or cancel a queued /clear / + New chat when the running turn finishes.
    effect(() => {
      const queuedId = this.queuedClearChatId();
      const active = this.active();
      const st = this.status();
      if (!queuedId) return;
      if (!active || active.id !== queuedId) {
        untracked(() => this.queuedClearChatId.set(null));
        return;
      }
      if (st === 'working' || st === 'starting' || st === 'awaiting_decision') return;
      untracked(() => {
        this.queuedClearChatId.set(null);
        if (st === 'done' || st === 'idle' || st === 'ready') {
          void this.executeNewChat();
        } else {
          this.composer()?.showNotice('');
        }
      });
    });
  }

  ngOnInit(): void {
    void this.orch.init();
  }

  private seedDraft(loaded: boolean, haveAccounts: boolean): void {
    const cur = this.selection();
    const curAccounts = this.accounts.accountsFor(cur.workerId);
    // Keep a valid user choice; re-seed when nothing is chosen or it vanished.
    const host = this.orchestratorDraftHost();
    if (this.draftSeeded && cur.accountId && curAccounts.some((a) => a.id === cur.accountId) && (!host || cur.workerId === host)) return;
    const last = loadLastSelection();
    const settings = this.fleet.settings();
    // A new Orchestrator chat runs where Settings → Orchestrator says (SYR-CNMDK).
    let workerId = (host && this.accounts.accountsFor(host).length ? host : '') || cur.workerId || last.workerId || this.fleet.resolveSessionDefaults().machine_id || '';
    if (haveAccounts && this.accounts.accountsFor(workerId).length === 0) {
      workerId = this.fleet.workers().find((w) => w.status === 'online' && this.accounts.accountsFor(w.id).length > 0)?.id ?? workerId;
    }
    const list = this.accounts.accountsFor(workerId);
    const account = pickDefaultAccount(list, {
      accountId: last.workerId === workerId ? last.accountId : settings.default_account_id,
      agent: settings.default_agent,
    });
    const base: ComposerSelection = {
      ...emptySelection(),
      workerId,
      cwd: cur.cwd || '~',
      branch: cur.branch,
      model: last.accountId === account?.id ? last.model || '' : settings.default_model || '',
      effort: last.accountId === account?.id ? last.effort || '' : settings.default_effort || '',
      approvalMode: last.accountId === account?.id ? last.approvalMode || '' : '',
    };
    this.selection.set(normalizeSelection(base, account));
    if (loaded) this.draftSeeded = true;
  }

  statusOf(s: ChatSession): ChatStatus {
    return isAgentChat(s) ? this.agentChat.statusOf(s.id) : 'idle';
  }

  isAgentSession(s: ChatSession): boolean {
    return isAgentChat(s);
  }

  isLive(s: ChatSession): boolean {
    return isAgentChat(s) && chatAlive(s, this.fleet.workers());
  }

  sessionTitle(s: ChatSession): { text: string; untitled: boolean } {
    return chatTitle(s);
  }

  openStandalone(s: ChatSession): void {
    this.switcherOpen.set(false);
    this.ui.openInWork(s.sid || s.id);
  }

  sessionSubtitle(s: ChatSession): string {
    if (!isAgentChat(s)) return 'API-key orchestrator';
    const acct = s.account_id ? this.accounts.find(s.account_id) : undefined;
    const host = s.worker_id ? this.fleet.workersById()[s.worker_id]?.name : '';
    return [acct?.label || s.account_id || s.agent, host].filter(Boolean).join(' · ');
  }

  select(s: ChatSession): void {
    void this.orch.selectSession(s.id);
  }

  newChat(): void {
    const active = this.active();
    if (active && this.turnRunning()) {
      this.switcherOpen.set(false);
      if (this.queuedClearChatId() === active.id) {
        this.composer()?.showNotice('New chat is already queued for when this turn finishes. Stop the turn to cancel.');
        return;
      }
      this.queuedClearChatId.set(active.id);
      this.composer()?.showNotice('New chat queued — will start when this turn finishes. Stop the turn to cancel.');
      return;
    }
    this.queuedClearChatId.set(null);
    void this.executeNewChat();
  }

  private async executeNewChat(): Promise<void> {
    const active = this.active();
    if (active && isAgentChat(active)) {
      this.agentChat.close(active.id);
    }
    this.switcherOpen.set(false);
    this.renaming.set(false);
    this.draftSeeded = false;
    this.composer()?.clear();
    this.composer()?.showNotice('');
    // The new session is made on the hub now, with the composer's choices (the old chat's
    // settings, or a draft's), so its italic "New session" row is in the Work Queue at
    // once, as for /clear in a session tab and in an agent CLI. Without an account to
    // run it, or if the hub refuses, a draft makes it with its first message instead.
    const sel = this.selection();
    const account = this.accounts.find(sel.accountId);
    if (account) {
      try {
        await this.agentChat.create(orchestratorChatRequest(sel, account, ''));
      } catch (err) {
        this.agentChat.error.set(err instanceof Error ? `Could not start a new chat: ${err.message}` : 'Could not start a new chat');
        this.orch.startDraft();
      }
    } else {
      this.orch.startDraft();
    }
    this.composer()?.focus();
    afterNextRender(() => this.composer()?.focus(), { injector: this.injector });
  }

  /** Focuses the prompt textarea if a prompt is mounted, unblocked, and pinned to the bottom. */
  focusPromptIfPinned(): boolean {
    if (this.renaming() || this.isReleased() || this.status() === 'suspended') return false;
    const tv = this.transcriptView();
    if (tv && (!tv.stuck() || tv.findOpen())) return false;
    const comp = this.composer();
    if (!comp) return false;
    comp.focus();
    return true;
  }

  async onSlashCommand(inv: SlashCommandInvocation): Promise<void> {
    const comp = this.composer();
    const active = this.active();
    switch (inv.name) {
      case 'clear':
        this.newChat();
        return;
      case 'compact':
        if (!active) {
          comp?.showNotice('Nothing to compact yet — start a conversation first.');
          return;
        }
        await this.submit({ text: inv.raw, attachments: [] });
        return;
      case 'stop':
        if (this.busy() || this.status() === 'awaiting_decision') {
          this.stopTurn();
        } else {
          comp?.showNotice('No turn is currently running.');
        }
        return;
      case 'rename':
        if (!active || !this.canRename()) return;
        if (inv.args) {
          try {
            await this.orch.renameSession(active.id, inv.args);
            comp?.showNotice(`Renamed chat to "${inv.args}".`);
          } catch {
            comp?.showNotice('Could not rename this chat.');
          }
        } else {
          this.startRename();
        }
        return;
      case 'model': {
        const acct = comp?.selectedAccount();
        const models = acct?.models ?? [];
        if (!models.length) {
          comp?.showNotice('No models available for the selected account.');
          return;
        }
        const match = matchOptionByQuery(models, inv.args);
        if (match) {
          comp?.chooseModel(match.id);
          comp?.showNotice(`Model switched to ${match.display_name || match.id}.`);
        } else {
          const list = models.map((m) => m.display_name || m.id).join(', ');
          comp?.showNotice(inv.args ? `No model matching "${inv.args}". Available: ${list}` : `Available models: ${list}`);
        }
        return;
      }
      case 'effort': {
        const acct = comp?.selectedAccount();
        const model = findModel(acct ?? null, this.selection().model);
        const efforts = model?.efforts ?? [];
        if (!efforts.length) {
          comp?.showNotice('This model does not have selectable effort levels.');
          return;
        }
        const match = matchOptionByQuery(efforts, inv.args);
        if (match) {
          comp?.chooseEffort(match.id);
          comp?.showNotice(`Effort set to ${match.label || match.id}.`);
        } else {
          const list = efforts.map((e) => e.label || e.id).join(', ');
          comp?.showNotice(inv.args ? `No effort matching "${inv.args}". Available: ${list}` : `Available effort levels: ${list}`);
        }
        return;
      }
      case 'approval': {
        const acct = comp?.selectedAccount();
        const modes = acct?.approval_modes ?? [];
        if (!modes.length) {
          comp?.showNotice('No approval modes available for the selected account.');
          return;
        }
        const match = matchOptionByQuery(modes, inv.args);
        if (match) {
          comp?.chooseApproval(match);
          comp?.showNotice(`Approval mode set to ${match.label || match.id}.`);
        } else {
          const list = modes.map((m) => m.label || m.id).join(', ');
          comp?.showNotice(inv.args ? `No approval mode matching "${inv.args}". Available: ${list}` : `Available approval modes: ${list}`);
        }
        return;
      }
      case 'help':
        comp?.showNotice(formatSlashHelp(this.slashCommands()));
        return;
    }
  }

  async submit(msg: ComposerSubmit): Promise<void> {
    const paths = msg.attachments.map((a) => a.remotePath);
    const active = this.active();
    if (active && !isAgentChat(active)) {
      const payload = paths.length ? `${msg.text}${ATTACHMENT_MARKER}${paths.map((p) => `- ${p}`).join('\n')}` : msg.text;
      if (this.socket.sendChatMessage(active.id, payload)) {
        this.composer()?.clear();
        void this.transcriptView()?.jumpToLatest();
      }
      return;
    }
    if (active) {
      if (this.agentChat.send(active, msg.text, paths)) {
        this.composer()?.clear();
        void this.transcriptView()?.jumpToLatest();
      }
      return;
    }
    // Draft: create the chat with the composer's choices, then send the first turn.
    const sel = this.selection();
    const account = this.accounts.find(sel.accountId);
    if (!account) return;
    this.creating.set(true);
    try {
      saveLastSelection(sel);
      const rawTitle = msg.text || msg.attachments[0]?.filename;
      const chat = await this.agentChat.create(orchestratorChatRequest(sel, account, rawTitle ? chatTitleFrom(rawTitle) : ''));
      const scope = this.pendingScope();
      if (!isAllMachines(scope)) {
        await this.agentChat.setScope(chat.id, scope);
        this.pendingScope.set(ALL_MACHINES);
      }
      if (this.pendingFolder()) {
        const v = await this.api.setChatWorkFolder(chat.id, this.pendingFolder());
        this.chatFolders.update((m) => ({ ...m, [chat.id]: v.effective }));
        this.pendingFolder.set('');
      }
      if (this.agentChat.send(chat, msg.text, paths)) {
        this.composer()?.clear();
        void this.transcriptView()?.jumpToLatest();
      }
    } catch (err) {
      this.agentChat.error.set(err instanceof Error ? `Could not start the chat: ${err.message}` : 'Could not start the chat');
    } finally {
      this.creating.set(false);
    }
  }

  /** An Orchestrator chat's workspace folder: saved now for a chat, kept for a new one. */
  async onWorkFolderChange(folder: string): Promise<void> {
    const s = this.active();
    if (!s) {
      this.pendingFolder.set(folder);
      return;
    }
    try {
      const v = await this.api.setChatWorkFolder(s.id, folder);
      this.chatFolders.update((m) => ({ ...m, [s.id]: v.effective }));
    } catch (err) {
      this.agentChat.error.set(err instanceof Error ? `Could not change the chat's folder: ${err.message}` : "Could not change the chat's folder");
    }
  }

  /** Where an Orchestrator chat may send work: saved now for a chat, kept for a new one. */
  async onScopeChange(t: MachineTarget): Promise<void> {
    const s = this.active();
    if (!s) {
      this.pendingScope.set(t);
      return;
    }
    try {
      await this.agentChat.setScope(s.id, t);
    } catch (err) {
      this.agentChat.error.set(err instanceof Error ? `Could not change the chat's machines: ${err.message}` : "Could not change the chat's machines");
    }
  }

  onControlChange(change: Partial<ComposerSelection>): void {
    const s = this.active();
    if (!s) {
      saveLastSelection(this.selection());
      return;
    }
    if (!isAgentChat(s)) return;
    saveLastSelection(this.selection());
    if (change.accountId && change.accountId !== s.account_id) {
      void this.agentChat.switchAccount(s.id, change.accountId);
    }
    this.agentChat.control(s.id, { model: change.model, effort: change.effort, approval_mode: change.approvalMode });
  }

  respond(a: ElicitationAnswer): void {
    const s = this.active();
    if (s) this.agentChat.respond(s.id, a.elicitationId, { optionId: a.optionId, text: a.text, label: a.label });
  }

  retry(): void {
    const s = this.active();
    if (s && this.agentChat.retry(s)) {
      void this.transcriptView()?.jumpToLatest();
    }
  }

  switchTo(acct: AgentAccount): void {
    const s = this.active();
    if (!s) return;
    const next = normalizeSelection(this.selection(), acct);
    this.selection.set(next);
    this.onControlChange({ accountId: acct.id, model: next.model, effort: next.effort, approvalMode: next.approvalMode });
  }

  keepWaiting(errorKey: string): void {
    const s = this.active();
    if (s) this.agentChat.dismissError(s.id, errorKey);
  }

  stopTurn(): void {
    if (this.queuedClearChatId()) {
      this.queuedClearChatId.set(null);
      this.composer()?.showNotice('');
    }
    const s = this.active();
    if (s && isAgentChat(s)) this.agentChat.cancel(s.id);
  }

  showRelogin(a: AgentAccount): void {
    this.relogin.show(reloginRequest(a));
  }

  startRename(): void {
    if (!this.canRename()) return;
    this.renameDraft.set(this.active()?.title || '');
    this.renaming.set(true);
  }

  async commitRename(): Promise<void> {
    const s = this.active();
    const title = this.renameDraft().trim();
    this.renaming.set(false);
    if (!s || !title || !this.canRename()) return;
    try {
      await this.orch.renameSession(s.id, title);
    } catch {
      // keep the old title
    }
  }

  async deleteActive(): Promise<void> {
    const s = this.active();
    if (!s) return;
    const confirmed = await this.confirmDialog.confirm({
      title: 'Delete chat?',
      message: `Delete “${s.title}” and its history? This cannot be undone.`,
      confirmLabel: 'Delete chat',
      danger: true,
    });
    if (!confirmed) return;
    try {
      await this.orch.deleteSession(s.id, { resetToDraft: true });
      await this.agentChat.onSessionDeleted(s.id);
      this.queuedClearChatId.set(null);
      this.switcherOpen.set(false);
      this.renaming.set(false);
      this.draftSeeded = false;
      this.composer()?.clear();
      this.composer()?.showNotice('');
      this.orch.startDraft();
      afterNextRender(() => this.composer()?.focus(), { injector: this.injector });
    } catch (err) {
      this.orch.error.set(err instanceof Error ? `Could not delete chat: ${err.message}` : 'Could not delete chat');
    }
  }

  clearErrors(): void {
    this.agentChat.error.set('');
    this.orch.error.set('');
  }

  /** Exposed for the footer/chip flows. */
  healthOf(a: AgentAccount) {
    return accountHealth(a);
  }
}
