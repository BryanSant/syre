import { ALL_MACHINES, MachineTarget } from '../../../shared/machines/machine-target';
import {
  ChangeDetectionStrategy,
  effect,
  untracked,
  Component,
  DestroyRef,
  ElementRef,
  computed,
  inject,
  input,
  model,
  output,
  signal,
  viewChild,
} from '@angular/core';
import { AgentAccount, AgentApprovalMode } from '../../../core/models/agent-chat.models';
import { FSEntry } from '../../../core/models/syre.models';
import { accountHealth, alternativeAccounts, bindingWindow, formatCountdown, formatResetTime, windowName } from '../../../core/models/agent-usage';
import { ApiClientService } from '../../../core/services/api-client.service';
import { HostService } from '../../../core/services/host.service';
import { FleetStore } from '../../../core/state/fleet.store';
import { IconComponent } from '../../../shared/icon.component';
import { TooltipDirective } from '../../../shared/tooltip.directive';
import { AccountPickerComponent } from './account-picker.component';
import { ApprovalPickerComponent } from './approval-picker.component';
import {
  AtMentionOption,
  applyMentionReplacement,
  atMentionAtCursor,
  buildRemoteFSQuery,
  filterMentionWorkers,
  formatFSEntryOption,
  formatWorkerOption,
  parseAtMention,
} from './at-mentions';
import { ComposerSelection, findModel, normalizeSelection, selectModel } from './composer-logic';
import { ContextBarComponent, ContextChange } from './context-bar.component';
import { ModelPickerComponent } from './model-picker.component';
import {
  SlashCommandDef,
  SlashCommandInvocation,
  filterSlashCommands,
  parseSlashCommand,
  slashQueryFromDraft,
} from './slash-commands';
import { SpeechRecognitionLike, joinDictation, speechErrorMessage, speechRecognitionCtor, transcriptOf } from './speech-dictation';
import {
  clipboardTableToMarkdown,
  extractClipboardFiles,
  isImageFile,
  withNormalizedPastedName,
} from './paste-utils';

export interface UploadedAttachment {
  filename: string;
  remotePath: string;
  size: number;
  workerId: string;
  isImage?: boolean;
  previewUrl?: string;
  mediaType?: string;
}

export interface ComposerSubmit {
  text: string;
  attachments: UploadedAttachment[];
}


/**
 * The chat composer (Orca pattern): one roomy container with the prompt on top and a
 * control row (attach, approval chip, account chip, model·effort, send); a quiet context
 * bar (machine · checkout · branch) underneath. Everything is driven by the selected
 * account's capabilities.
 */
@Component({
  selector: 'sy-chat-composer',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective, AccountPickerComponent, ApprovalPickerComponent, ModelPickerComponent, ContextBarComponent],
  template: `
    <form
      class="relative rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-1)] transition-shadow"
      [class.shadow-[var(--sy-shadow-composer)]]="!dragOver()"
      [class.bg-[var(--sy-focus-bg)]]="dragOver()"
      (submit)="$event.preventDefault(); submit()"
      (dragover)="allowAttachments() && onDragOver($event)"
      (dragleave)="dragOver.set(false)"
      (drop)="onDrop($event)"
      (keydown.escape)="onEscape($event)"
    >
      @if (slashMenuOpen()) {
        <div
          role="listbox"
          aria-label="Slash commands"
          data-testid="slash-menu"
          class="absolute bottom-full left-2 right-2 mb-1.5 z-20 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] shadow-[var(--sy-shadow-composer)] py-1 max-h-60 overflow-y-auto"
        >
          @for (cmd of slashMatches(); track cmd.name; let i = $index) {
            <button
              type="button"
              role="option"
              [attr.aria-selected]="i === activeSlashIndex()"
              [attr.data-slash-cmd]="cmd.name"
              class="w-full flex items-center gap-2.5 px-3 py-1.5 text-left transition-colors"
              [class.bg-[var(--sy-raised)]]="i === activeSlashIndex()"
              (mouseenter)="slashIndex.set(i)"
              (mousedown)="$event.preventDefault()"
              (click)="pickSlashCommand(cmd)"
            >
              <span class="font-mono-ide fs-12 font-medium text-[var(--sy-text)] shrink-0">/{{ cmd.name }}</span>
              @if (cmd.argHint) {
                <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0">{{ cmd.argHint }}</span>
              }
              <span class="fs-12 text-[var(--sy-text-secondary)] truncate flex-1">{{ cmd.description }}</span>
              @if (cmd.aliases?.length) {
                <span class="hidden sm:inline font-mono-ide fs-10.5 text-[var(--sy-text-muted)] shrink-0">/{{ cmd.aliases!.join(', /') }}</span>
              }
            </button>
          }
          <div class="px-3 pt-1 pb-0.5 fs-10.5 text-[var(--sy-text-muted)] border-t border-[var(--sy-hairline)] mt-1">
            Enter to run · Tab to insert · Esc to dismiss
          </div>
        </div>
      }

      @if (mentionMenuOpen()) {
        <div
          role="listbox"
          aria-label="Machines and files"
          data-testid="mention-menu"
          class="absolute bottom-full left-2 right-2 mb-1.5 z-20 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] shadow-[var(--sy-shadow-composer)] py-1 max-h-64 overflow-y-auto"
        >
          @for (opt of mentionOptions(); track opt.id; let i = $index) {
            <button
              type="button"
              role="option"
              [attr.aria-selected]="i === activeMentionIndex()"
              [attr.data-mention-id]="opt.id"
              class="w-full flex items-center gap-2 px-3 py-1.5 text-left transition-colors"
              [class.bg-[var(--sy-raised)]]="i === activeMentionIndex()"
              [class.opacity-60]="opt.offline"
              (mouseenter)="mentionIndex.set(i)"
              (mousedown)="$event.preventDefault()"
              (click)="pickMention(opt)"
            >
              <app-icon [name]="opt.kind === 'machine' ? 'server' : opt.kind === 'dir' ? 'folder' : 'file'" [size]="12" class="shrink-0 text-[var(--sy-text-muted)]" />
              <span class="font-mono-ide fs-12 font-medium text-[var(--sy-text)] shrink-0">{{ opt.label }}</span>
              <span class="fs-11.5 text-[var(--sy-text-muted)] truncate flex-1">{{ opt.detail }}</span>
            </button>
          }
          @if (mentionLoading() && mentionOptions().length === 0) {
            <div class="px-3 py-2 fs-11.5 text-[var(--sy-text-muted)]">Loading files…</div>
          } @else if (mentionStatusText(); as status) {
            <div class="px-3 py-2 fs-11.5 text-[var(--sy-text-muted)]" data-testid="mention-status">{{ status }}</div>
          }
          @if (mentionOptions().length > 0) {
            <div class="px-3 pt-1 pb-0.5 fs-10.5 text-[var(--sy-text-muted)] border-t border-[var(--sy-hairline)] mt-1">
              Enter or Tab to insert · Esc to dismiss
            </div>
          }
        </div>
      }

      @if (dragOver()) {
        <div class="absolute inset-0 z-10 rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-1)]/95 flex items-center justify-center pointer-events-none">
          <span class="inline-flex items-center gap-2 fs-12.5 text-[var(--sy-blue)]">
            <app-icon name="paperclip" [size]="14" />
            Drop files to attach them on {{ machineLabel() }}
          </span>
        </div>
      }

      <!-- Inline account warnings (before sending) -->
      @if (warning(); as w) {
        <div
          class="flex flex-wrap items-center gap-2 mx-2 mt-2 rounded-[var(--sy-radius-lg)] px-3 py-2 fs-12"
          [class.bg-[var(--sy-red-soft)]]="w.kind === 'logged_out'"
          [class.text-[var(--sy-red)]]="w.kind === 'logged_out'"
          [class.bg-[var(--sy-amber-soft)]]="w.kind !== 'logged_out'"
          [class.text-[var(--sy-amber)]]="w.kind !== 'logged_out'"
          role="status"
          data-testid="composer-warning"
        >
          <app-icon [name]="w.kind === 'logged_out' ? 'key' : 'clock'" [size]="13" />
          <span class="flex-1 min-w-[180px]">{{ w.text }}</span>
          @if (w.alternative; as alt) {
            <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="switch-account" (click)="chooseAccount(alt)">
              <app-icon [name]="alt.agent" [size]="12" />
              Use {{ alt.label }}
            </button>
          }
          @if (w.kind === 'logged_out') {
            <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="showRelogin.emit(selectedAccount()!)">How to sign in</button>
          }
        </div>
      }

      <!-- Command notice (/help, /model, etc.) -->
      @if (commandNotice()) {
        <div role="status" class="flex items-start gap-2 mx-2 mt-2 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] px-3 py-2 fs-12 text-[var(--sy-text-secondary)]" data-testid="command-notice">
          <span class="flex-1 whitespace-pre-wrap">{{ commandNotice() }}</span>
          <button type="button" class="sy-icon-btn sy-icon-btn-sm !w-[max(1.25rem,var(--sy-hit))] !h-[max(1.25rem,var(--sy-hit))]" aria-label="Dismiss" (click)="commandNotice.set('')">
            <app-icon name="close" [size]="10" />
          </button>
        </div>
      }

      <!-- Attachments -->
      @if (speechError()) {
        <div role="alert" class="flex items-center gap-2 px-4 pt-3 fs-11.5 text-[var(--sy-red)]" data-testid="speech-error">
          <app-icon name="mic" [size]="12" />
          <span class="flex-1">{{ speechError() }}</span>
          <button type="button" class="sy-icon-btn sy-icon-btn-sm !w-[max(1.25rem,var(--sy-hit))] !h-[max(1.25rem,var(--sy-hit))]" aria-label="Dismiss" (click)="speechError.set('')">
            <app-icon name="close" [size]="10" />
          </button>
        </div>
      }

      @if (attachments().length > 0 || uploadingCount() > 0 || uploadError()) {
        <div class="flex flex-wrap items-center gap-2 px-4 pt-3" data-testid="composer-attachments">
          @for (att of attachments(); track att.remotePath) {
            @if (att.isImage && att.previewUrl) {
              <div
                class="group relative inline-flex items-center rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-raised)] p-0.5"
                data-testid="composer-image-thumb"
              >
                <button
                  type="button"
                  class="block h-14 w-14 overflow-hidden rounded-[calc(var(--sy-radius-md)-2px)] bg-[var(--sy-surface-well)] cursor-zoom-in sy-focusable"
                  [attr.aria-label]="'Preview ' + att.filename"
                  [syTooltip]="att.filename + ' (' + formatBytes(att.size) + ')'"
                  (click)="previewImage.set({ url: att.previewUrl!, label: att.filename })"
                >
                  <img [src]="att.previewUrl" [alt]="att.filename" class="h-full w-full object-cover" />
                </button>
                <button
                  type="button"
                  class="absolute -top-1.5 -right-1.5 inline-flex h-5 w-5 items-center justify-center rounded-full bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] text-[var(--sy-text)] shadow-sm hover:bg-[var(--sy-raised)] cursor-pointer sy-focusable"
                  [attr.aria-label]="'Remove ' + att.filename"
                  (click)="removeAttachment(att.remotePath)"
                >
                  <app-icon name="close" [size]="10" />
                </button>
              </div>
            } @else {
              <span class="inline-flex items-center gap-1.5 rounded-full bg-[var(--sy-raised)] pl-2.5 pr-1 py-0.5 fs-11.5 text-[var(--sy-text)]" data-testid="composer-file-chip">
                <app-icon name="paperclip" [size]="11" />
                <span class="max-w-[180px] truncate" [syTooltip]="att.remotePath">{{ att.filename }}</span>
                <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">{{ formatBytes(att.size) }}</span>
                <button type="button" class="sy-icon-btn sy-icon-btn-sm !w-[max(1.25rem,var(--sy-hit))] !h-[max(1.25rem,var(--sy-hit))]" [attr.aria-label]="'Remove ' + att.filename" (click)="removeAttachment(att.remotePath)">
                  <app-icon name="close" [size]="10" />
                </button>
              </span>
            }
          }
          @if (uploadingCount() > 0) {
            <span class="inline-flex items-center gap-1.5 fs-11.5 text-[var(--sy-text-secondary)]">
              <span class="sy-spinner" style="width: 10px; height: 10px"></span>
              Uploading {{ uploadingCount() }}…
            </span>
          }
          @if (uploadError()) {
            <span role="alert" class="fs-11.5 text-[var(--sy-red)]">{{ uploadError() }}</span>
          }
        </div>
      }

      @if (previewImage(); as p) {
        <div
          class="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-6"
          role="dialog"
          aria-modal="true"
          [attr.aria-label]="p.label"
          data-testid="composer-image-lightbox"
          (click)="previewImage.set(null)"
        >
          <div class="relative max-h-[90vh] max-w-[90vw]" (click)="$event.stopPropagation()">
            <button
              type="button"
              class="absolute -top-3 -right-3 inline-flex h-7 w-7 items-center justify-center rounded-full bg-[var(--sy-surface-2,#1c1d22)] border border-[var(--sy-hairline)] text-[var(--sy-text)] cursor-pointer sy-focusable"
              aria-label="Close image preview"
              (click)="previewImage.set(null)"
            >
              <app-icon name="close" [size]="12" />
            </button>
            <img [src]="p.url" [alt]="p.label" class="block max-h-[85vh] max-w-[85vw] rounded-[var(--sy-radius-md)] object-contain bg-black/40" />
            <div class="mt-2 text-center font-mono-ide fs-11 text-[#c9cbd2]">{{ p.label }}</div>
          </div>
        </div>
      }

      <label class="sy-sr-only" [attr.for]="inputId">Message</label>
      <textarea
        #textarea
        [id]="inputId"
        rows="2"
        data-testid="composer-input"
        [attr.data-dialog-focus]="dialogFocus() ? '' : null"
        class="sy-chat-scale block w-full resize-none bg-transparent px-4 pt-3.5 pb-2 fs-13.5 leading-relaxed text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] focus-visible:outline-none max-h-[40vh]"
        [placeholder]="placeholder()"
        [value]="draft()"
        (input)="onInput($event)"
        (paste)="onPaste($event)"
        (click)="syncCaret($event)"
        (keyup)="syncCaret($event)"
        (keydown)="onKeydown($event)"
      ></textarea>

      <input #fileInput type="file" multiple class="hidden" tabindex="-1" aria-hidden="true" (change)="onFilesPicked($event)" />

      <!-- Control row -->
      <div class="flex flex-wrap items-center gap-1 px-2.5 pb-2.5 pt-0.5">
        @if (allowAttachments()) {
          <button type="button" class="sy-icon-btn" aria-label="Attach file" syTooltip="Attach file" (click)="fileInput.click()">
            <app-icon name="plus" [size]="16" />
          </button>
        }

        @if (mode() === 'agent') {
          <sy-approval-picker
            [modes]="approvalModes()"
            [selectedId]="selection().approvalMode"
            [note]="approvalNote()"
            (selected)="chooseApproval($event)"
          />
        } @else {
          <span class="inline-flex items-center gap-1.5 px-2 fs-11.5 text-[var(--sy-text-muted)]">
            <app-icon name="key" [size]="12" />
            API-key orchestrator
          </span>
        }

        <span class="flex-1"></span>

        @if (mode() === 'agent') {
          <sy-account-picker
            [accounts]="accounts()"
            [selectedId]="selection().accountId"
            (selected)="chooseAccount($event)"
            (refresh)="refreshAccounts.emit()"
          />
          <sy-model-picker
            [models]="models()"
            [selectedId]="selection().model"
            [effort]="selection().effort"
            (modelChange)="chooseModel($event)"
            (effortChange)="chooseEffort($event)"
          />
        }

        @if (speechSupported) {
          <button
            type="button"
            class="sy-icon-btn"
            data-testid="mic-button"
            [class.sy-mic-recording]="dictating()"
            [attr.aria-pressed]="dictating()"
            [attr.aria-label]="dictating() ? 'Stop dictation' : 'Dictate'"
            [syTooltip]="dictating() ? 'Stop dictation (Esc cancels)' : 'Dictate'"
            (click)="toggleDictation()"
          >
            <app-icon name="mic" [size]="15" />
          </button>
          <span class="sy-sr-only" role="status" aria-live="polite">{{ dictating() ? 'Listening. Press Escape to cancel.' : '' }}</span>
        }

        @if (busy()) {
          <button type="button" class="sy-send-btn ml-auto" data-testid="stop-button" aria-label="Stop" syTooltip="Stop" (click)="stop.emit()">
            <app-icon name="stop" [size]="14" />
          </button>
        } @else if (!hideSend()) {
          <button
            type="submit"
            class="sy-send-btn ml-auto"
            data-testid="send-button"
            [disabled]="!canSend()"
            [attr.aria-label]="sendLabel()"
            [syTooltip]="sendBlockedReason() || sendLabel()"
          >
            <app-icon name="send-up" [size]="15" />
          </button>
        }
      </div>
    </form>

    @if (mode() === 'agent' && showContext()) {
      <sy-context-bar
        [workerId]="selection().workerId"
        [cwd]="selection().cwd"
        [branch]="selection().branch"
        [locked]="contextLocked()"
        [scopeMode]="scopeMode()"
        [scope]="scope()"
        (changed)="onContextChange($event)"
        (scopeChange)="scopeChange.emit($event)"
        [workFolder]="workFolder()"
        (workFolderChange)="workFolderChange.emit($event)"
      />
    }
  `,
})
export class ChatComposerComponent {
  readonly accounts = input<AgentAccount[]>([]);
  readonly selection = model.required<ComposerSelection>();
  readonly mode = input<'agent' | 'api'>('agent');
  /** A turn is running: the send button becomes Stop. */
  readonly busy = input(false);
  readonly contextLocked = input(false);
  /** The machine · folder · branch line; the New session dialog asks for these itself (SYR-K4JBS). */
  readonly showContext = input(true);
  /** An Orchestrator chat: the machine chip picks where its work may go (SYR-FJA2T). */
  readonly scopeMode = input(false);
  readonly scope = input<MachineTarget>(ALL_MACHINES);
  readonly scopeChange = output<MachineTarget>();
  /** An Orchestrator chat across machines: its workspace folder (SYR-W3SVZ). */
  readonly workFolder = input('');
  readonly workFolderChange = output<string>();
  /** Shown under the approval list, e.g. "Applies from the next turn". */
  readonly approvalNote = input('');
  readonly sessionId = input('');
  /** Keep unsent text in sessionStorage across reloads and tab switches. */
  readonly persistDraft = input(true);
  readonly placeholder = input('Ask anything, @ to mention files, / for commands');
  readonly blockedReason = input('');
  /** Session dispatch: an empty prompt starts an interactive session. */
  readonly allowEmpty = input(false);
  /** Accessible name and tooltip of the send button. */
  readonly sendLabel = input('Send message');
  /** Hide the round send button when the host provides its own primary action (Enter still submits). */
  readonly hideSend = input(false);
  readonly allowAttachments = input(true);
  /** Mark the textarea as the initial focus target when hosted inside a modal dialog. */
  readonly dialogFocus = input(false);
  /** Slash commands available in this composer (empty disables slash-command interception). */
  readonly commands = input<readonly SlashCommandDef[]>([]);

  readonly submitted = output<ComposerSubmit>();
  readonly command = output<SlashCommandInvocation>();
  readonly stop = output<void>();
  /** Only the fields the user changed (for live chat.control on existing chats). */
  readonly controlChange = output<Partial<ComposerSelection>>();
  readonly refreshAccounts = output<void>();
  readonly showRelogin = output<AgentAccount>();

  private readonly api = inject(ApiClientService);
  private readonly host = inject(HostService);
  private readonly fleet = inject(FleetStore);
  private readonly textarea = viewChild<ElementRef<HTMLTextAreaElement>>('textarea');

  /** Web Speech API available (hidden otherwise, e.g. Firefox or plain HTTP). */
  readonly speechSupported = !!speechRecognitionCtor();
  readonly dictating = signal(false);
  readonly speechError = signal('');
  private recognition: SpeechRecognitionLike | null = null;
  /** The prompt before dictation started (restored on Esc). */
  private dictationBase = '';
  readonly inputId = `sy-composer-${Math.random().toString(36).slice(2, 8)}`;
  readonly draft = signal('');
  readonly attachments = signal<UploadedAttachment[]>([]);
  readonly previewImage = signal<{ url: string; label: string } | null>(null);
  readonly uploadingCount = signal(0);
  readonly uploadError = signal('');
  readonly dragOver = signal(false);
  /** Set briefly by Ctrl/Cmd+Shift+V so the next paste skips smart table conversion. */
  private plainPasteUntil = 0;
  /** Timestamp of the most recent dragover on this composer (for correlating native desktop drops). */
  private lastDragOverAt = 0;
  readonly commandNotice = signal('');
  readonly slashIndex = signal(0);
  private readonly slashDismissedFor = signal<string | null>(null);

  readonly slashMatches = computed<SlashCommandDef[]>(() => {
    const cmds = this.commands();
    if (cmds.length === 0) return [];
    const draft = this.draft();
    if (this.slashDismissedFor() === draft) return [];
    const q = slashQueryFromDraft(draft);
    if (q === null) return [];
    return filterSlashCommands(cmds, q);
  });
  readonly slashMenuOpen = computed(() => this.slashMatches().length > 0);
  readonly activeSlashIndex = computed(() => {
    const len = this.slashMatches().length;
    return len === 0 ? 0 : Math.min(this.slashIndex(), len - 1);
  });

  readonly caret = signal(0);
  readonly mentionIndex = signal(0);
  private readonly mentionDismissedFor = signal<string | null>(null);
  private readonly mentionEntries = signal<FSEntry[]>([]);
  readonly mentionLoading = signal(false);
  private readonly mentionError = signal('');
  private mentionSeq = 0;

  readonly activeMention = computed(() => {
    if (this.slashMenuOpen()) return null;
    const tok = atMentionAtCursor(this.draft(), this.caret());
    if (!tok) return null;
    if (this.mentionDismissedFor() === tok.token) return null;
    return tok;
  });
  readonly parsedMention = computed(() => {
    const tok = this.activeMention();
    return tok ? parseAtMention(tok.token, this.fleet.workers()) : null;
  });
  readonly mentionOptions = computed<AtMentionOption[]>(() => {
    const parsed = this.parsedMention();
    if (!parsed) return [];
    const out: AtMentionOption[] = [];
    if (parsed.kind === 'general') {
      for (const w of filterMentionWorkers(this.fleet.workers(), parsed.query).slice(0, 8)) {
        out.push(formatWorkerOption(w));
      }
    }
    for (const entry of this.mentionEntries()) {
      out.push(formatFSEntryOption(entry, parsed));
    }
    return out;
  });
  readonly mentionStatusText = computed(() => {
    const parsed = this.parsedMention();
    if (!parsed) return '';
    if (parsed.kind === 'remote-path') {
      if (!parsed.worker) return `No fleet machine named "${parsed.host}"`;
      if (parsed.worker.status !== 'online') return `${parsed.worker.name} is offline`;
    }
    if (this.mentionError()) return this.mentionError();
    if (!this.mentionLoading() && this.mentionOptions().length === 0) return 'No matching machines or files';
    return '';
  });
  readonly mentionMenuOpen = computed(() => {
    const tok = this.activeMention();
    if (!tok) return false;
    return this.mentionOptions().length > 0 || this.mentionLoading() || !!this.mentionStatusText();
  });
  readonly activeMentionIndex = computed(() => {
    const len = this.mentionOptions().length;
    return len === 0 ? 0 : Math.min(this.mentionIndex(), len - 1);
  });

  readonly selectedAccount = computed(() => this.accounts().find((a) => a.id === this.selection().accountId) ?? null);
  readonly models = computed(() => this.selectedAccount()?.models ?? []);
  readonly approvalModes = computed(() => this.selectedAccount()?.approval_modes ?? []);
  readonly machineLabel = computed(() => this.fleet.workersById()[this.selection().workerId]?.name || 'the machine');
  readonly isLocalWorker = computed(() => {
    const w = this.fleet.workersById()[this.selection().workerId];
    if (!w) return false;
    return (
      w.tags?.['local'] === 'true' ||
      w.name?.toLowerCase() === 'localhost' ||
      w.host_group?.toLowerCase() === 'localhost'
    );
  });

  /** Exhausted / logged-out warnings, with a one-click switch when possible. */
  readonly warning = computed<{ kind: 'logged_out' | 'exhausted'; text: string; alternative: AgentAccount | null } | null>(() => {
    const a = this.selectedAccount();
    if (!a || this.mode() !== 'agent') return null;
    const health = accountHealth(a);
    const alt = alternativeAccounts(a, this.accounts())[0] ?? null;
    if (health === 'logged_out') {
      return { kind: 'logged_out', text: `${a.label} needs you to sign in again.`, alternative: alt };
    }
    if (health === 'exhausted') {
      const w = bindingWindow(a.usage);
      const name = windowName(w?.window);
      const until = formatResetTime(w?.resets_at);
      const countdown = formatCountdown(w?.resets_at);
      let text = `${a.label} is out of ${name ? name + ' ' : ''}usage`;
      if (until) text += ` until ${until}${countdown && countdown !== 'soon' ? ` (${countdown})` : ''}`;
      text += alt ? `. Use ${alt.label} instead?` : '. You can still send; it will likely be rejected.';
      return { kind: 'exhausted', text, alternative: alt };
    }
    return null;
  });

  readonly sendBlockedReason = computed(() => {
    if (this.blockedReason()) return this.blockedReason();
    if (this.uploadingCount() > 0) return 'Waiting for uploads';
    if (this.mode() === 'agent') {
      const a = this.selectedAccount();
      if (!a) return 'Choose an agent account';
      if (accountHealth(a) === 'logged_out') return `${a.label} is signed out`;
    }
    return '';
  });

  readonly canSend = computed(
    () =>
      !this.sendBlockedReason() &&
      (this.allowEmpty() || this.draft().trim().length > 0 || this.attachments().length > 0),
  );

  constructor() {
    // Keep unsent drafts scoped to their chat (across reloads and whenever a composer
    // instance is reused for another session, e.g. switching chats in ChatView).
    let prevSessionId: string | null = null;
    effect(() => {
      const id = this.sessionId();
      const persist = this.persistDraft();
      const switched = prevSessionId !== null && prevSessionId !== id;
      prevSessionId = id;
      untracked(() => {
        if (switched) {
          this.resetTransientState();
          const kept = persist ? loadDraft(id) : '';
          this.setDraftText(kept);
          queueMicrotask(() => {
            if (this.sessionId() === id) this.syncTextareaHeight();
          });
          return;
        }
        if (!persist || this.draft()) return;
        const kept = loadDraft(id);
        if (kept) {
          queueMicrotask(() => {
            if (this.sessionId() === id && !this.draft()) this.setDraftText(kept);
          });
        }
      });
    });
    // Live file/directory type-ahead for @mentions (local and @host:path remote files).
    effect((onCleanup) => {
      const parsed = this.parsedMention();
      const sel = this.selection();
      if (!parsed) {
        untracked(() => {
          this.mentionSeq++;
          this.mentionEntries.set([]);
          this.mentionLoading.set(false);
          this.mentionError.set('');
        });
        return;
      }
      const query = buildRemoteFSQuery(parsed, sel.workerId, sel.cwd);
      if (!query || typeof this.api.listRemoteFS !== 'function') {
        untracked(() => {
          this.mentionSeq++;
          this.mentionEntries.set([]);
          this.mentionLoading.set(false);
          this.mentionError.set('');
        });
        return;
      }
      const seq = ++this.mentionSeq;
      untracked(() => {
        this.mentionLoading.set(true);
        this.mentionError.set('');
      });
      const timer = setTimeout(() => {
        this.api
          .listRemoteFS({ ...query, dirsOnly: false })
          .then((res) => {
            if (seq !== this.mentionSeq) return;
            this.mentionLoading.set(false);
            if (res.error) {
              this.mentionError.set(res.error);
              this.mentionEntries.set([]);
              return;
            }
            const sorted = [...(res.entries ?? [])].sort((a, b) => Number(b.is_dir) - Number(a.is_dir) || a.name.localeCompare(b.name));
            this.mentionEntries.set(sorted.slice(0, 25));
          })
          .catch(() => {
            if (seq !== this.mentionSeq) return;
            this.mentionLoading.set(false);
            this.mentionEntries.set([]);
          });
      }, 90);
      onCleanup(() => clearTimeout(timer));
    });
    const unsubDrop = this.host.onFileDrop((paths) => {
      if (!this.allowAttachments() || !this.host.isDesktopApp || !this.isLocalWorker()) return;
      if (Date.now() - this.lastDragOverAt > 1500) return;
      this.dragOver.set(false);
      this.host.consumeRecentFileDrop();
      this.insertLocalPathMentions(paths);
    });
    inject(DestroyRef).onDestroy(() => {
      unsubDrop();
      this.recognition?.abort();
      this.revokePreviewUrls(this.attachments());
    });
  }

  toggleDictation(): void {
    if (this.dictating()) this.stopDictation();
    else this.startDictation();
  }

  /** Starts dictating into the prompt; interim results show live and are replaced by finals. */
  startDictation(): void {
    const Ctor = speechRecognitionCtor();
    if (!Ctor || this.recognition) return;
    this.speechError.set('');
    this.dictationBase = this.draft();
    const rec = new Ctor();
    rec.continuous = true;
    rec.interimResults = true;
    rec.lang = typeof navigator !== 'undefined' ? navigator.language || 'en-US' : 'en-US';
    rec.onresult = (ev) => {
      if (this.recognition !== rec) return;
      const { final, interim } = transcriptOf(ev);
      this.setDraftText(joinDictation(this.dictationBase, final + interim));
    };
    rec.onerror = (ev) => {
      const msg = speechErrorMessage(ev.error);
      if (msg) this.speechError.set(msg);
    };
    rec.onend = () => {
      if (this.recognition === rec) this.endDictation();
    };
    this.recognition = rec;
    this.dictating.set(true);
    try {
      rec.start();
    } catch {
      this.endDictation();
      this.speechError.set('Dictation could not start.');
    }
  }

  /** Stops listening and keeps what was dictated. */
  stopDictation(): void {
    const rec = this.recognition;
    if (!rec) return;
    // Final results for the last phrase still arrive before onend.
    rec.stop();
    this.dictating.set(false);
  }

  /** Esc: discards this dictation and restores the prompt as it was. */
  cancelDictation(): void {
    const rec = this.recognition;
    if (!rec) return;
    this.endDictation();
    rec.abort();
    this.setDraftText(this.dictationBase);
  }

  onEscape(ev: Event): void {
    if (this.previewImage()) {
      ev.preventDefault();
      ev.stopPropagation();
      this.previewImage.set(null);
      return;
    }
    if (this.slashMenuOpen()) {
      ev.preventDefault();
      ev.stopPropagation();
      this.slashDismissedFor.set(this.draft());
      return;
    }
    if (this.mentionMenuOpen()) {
      ev.preventDefault();
      ev.stopPropagation();
      const tok = this.activeMention();
      if (tok) this.mentionDismissedFor.set(tok.token);
      return;
    }
    if (!this.recognition) return;
    ev.preventDefault();
    ev.stopPropagation(); // don't also close a surrounding dialog
    this.cancelDictation();
  }

  syncCaret(ev: Event): void {
    const el = ev.target as HTMLTextAreaElement;
    this.caret.set(el.selectionStart ?? el.value.length);
  }

  pickMention(opt: AtMentionOption): void {
    const tok = this.activeMention();
    if (!tok) return;
    const { draft, caret } = applyMentionReplacement(this.draft(), tok, opt.insertText);
    this.draft.set(draft);
    this.caret.set(caret);
    this.mentionIndex.set(0);
    this.mentionDismissedFor.set(null);
    if (this.persistDraft()) saveDraft(this.sessionId(), draft);
    const el = this.textarea()?.nativeElement;
    if (el) {
      el.value = draft;
      el.style.height = 'auto';
      el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.4)}px`;
      el.focus();
      el.setSelectionRange(caret, caret);
    }
  }

  /** Shows a brief inline status/help message above the prompt. */
  showNotice(text: string): void {
    this.commandNotice.set(text);
  }

  pickSlashCommand(cmd: SlashCommandDef): void {
    if (this.busy() && !cmd.allowWhileBusy) {
      this.showNotice(`/${cmd.name} can't run while a turn is in progress. Use /stop first.`);
      return;
    }
    if (this.recognition) this.cancelDictationKeepText();
    this.commandNotice.set('');
    this.clear();
    this.command.emit({ name: cmd.name, args: '', raw: `/${cmd.name}` });
    this.focus();
  }

  private completeSlashCommand(cmd: SlashCommandDef): void {
    const next = `/${cmd.name}${cmd.argHint ? ' ' : ''}`;
    this.setDraftText(next);
    if (this.persistDraft()) saveDraft(this.sessionId(), next);
    this.slashIndex.set(0);
    this.focus();
  }

  private endDictation(): void {
    this.recognition = null;
    this.dictating.set(false);
  }

  private resetTransientState(): void {
    if (this.recognition) {
      const rec = this.recognition;
      this.endDictation();
      rec.abort();
    }
    this.speechError.set('');
    this.revokePreviewUrls(this.attachments());
    this.attachments.set([]);
    this.previewImage.set(null);
    this.uploadError.set('');
    this.dragOver.set(false);
    this.commandNotice.set('');
    this.slashIndex.set(0);
    this.slashDismissedFor.set(null);
    this.mentionSeq++;
    this.mentionIndex.set(0);
    this.mentionDismissedFor.set(null);
    this.mentionEntries.set([]);
    this.mentionLoading.set(false);
    this.mentionError.set('');
  }

  private setDraftText(text: string): void {
    this.draft.set(text);
    this.caret.set(text.length);
    const el = this.textarea()?.nativeElement;
    if (el) {
      el.value = text;
      this.syncTextareaHeight();
    }
  }

  private syncTextareaHeight(): void {
    const el = this.textarea()?.nativeElement;
    if (!el) return;
    if (!el.value) {
      el.style.height = '';
      return;
    }
    el.style.height = 'auto';
    el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.4)}px`;
  }

  /** Prefills the prompt (empty-state suggestions) and focuses it. */
  setDraft(text: string): void {
    this.setDraftText(text);
    if (this.persistDraft()) saveDraft(this.sessionId(), text);
    this.focus();
  }

  focus(): void {
    const el = this.textarea()?.nativeElement;
    if (!el) return;
    el.focus();
    const end = el.value.length;
    el.setSelectionRange?.(end, end);
  }

  chooseAccount(a: AgentAccount): void {
    const next = normalizeSelection(this.selection(), a);
    this.selection.set(next);
    this.controlChange.emit({ accountId: a.id, model: next.model, effort: next.effort, approvalMode: next.approvalMode });
  }

  chooseApproval(m: AgentApprovalMode): void {
    this.selection.update((s) => ({ ...s, approvalMode: m.id }));
    this.controlChange.emit({ approvalMode: m.id });
  }

  chooseModel(id: string): void {
    const next = selectModel(this.selection(), this.selectedAccount(), id);
    this.selection.set(next);
    const change: Partial<ComposerSelection> = { model: next.model };
    if (next.effort) change.effort = next.effort;
    this.controlChange.emit(change);
  }

  chooseEffort(id: string): void {
    const model = findModel(this.selectedAccount(), this.selection().model);
    if (!model?.efforts?.some((e) => e.id === id)) return;
    this.selection.update((s) => ({ ...s, effort: id }));
    this.controlChange.emit({ effort: id });
  }

  onContextChange(c: ContextChange): void {
    this.selection.update((s) => ({
      ...s,
      workerId: c.workerId ?? s.workerId,
      cwd: c.cwd ?? s.cwd,
      branch: c.branch ?? (c.cwd !== undefined ? '' : s.branch),
    }));
  }

  onInput(ev: Event): void {
    const el = ev.target as HTMLTextAreaElement;
    this.draft.set(el.value);
    this.caret.set(el.selectionStart ?? el.value.length);
    this.slashIndex.set(0);
    this.mentionIndex.set(0);
    if (this.slashDismissedFor() !== null && this.slashDismissedFor() !== el.value) {
      this.slashDismissedFor.set(null);
    }
    const tok = atMentionAtCursor(el.value, el.selectionStart ?? el.value.length);
    if (this.mentionDismissedFor() !== null && this.mentionDismissedFor() !== tok?.token) {
      this.mentionDismissedFor.set(null);
    }
    if (this.persistDraft()) saveDraft(this.sessionId(), el.value);
    this.syncTextareaHeight();
  }

  onKeydown(ev: KeyboardEvent): void {
    if ((ev.ctrlKey || ev.metaKey) && ev.shiftKey && ev.key.toLowerCase() === 'v') {
      this.plainPasteUntil = Date.now() + 500;
    }
    if (this.slashMenuOpen()) {
      const matches = this.slashMatches();
      if (ev.key === 'ArrowDown') {
        ev.preventDefault();
        this.slashIndex.set((this.activeSlashIndex() + 1) % matches.length);
        return;
      }
      if (ev.key === 'ArrowUp') {
        ev.preventDefault();
        this.slashIndex.set((this.activeSlashIndex() - 1 + matches.length) % matches.length);
        return;
      }
      if (ev.key === 'Tab') {
        ev.preventDefault();
        const chosen = matches[this.activeSlashIndex()];
        if (chosen) this.completeSlashCommand(chosen);
        return;
      }
      if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) {
        ev.preventDefault();
        const chosen = matches[this.activeSlashIndex()];
        if (chosen) this.pickSlashCommand(chosen);
        return;
      }
    }
    if (this.mentionMenuOpen() && this.mentionOptions().length > 0) {
      const opts = this.mentionOptions();
      if (ev.key === 'ArrowDown') {
        ev.preventDefault();
        this.mentionIndex.set((this.activeMentionIndex() + 1) % opts.length);
        return;
      }
      if (ev.key === 'ArrowUp') {
        ev.preventDefault();
        this.mentionIndex.set((this.activeMentionIndex() - 1 + opts.length) % opts.length);
        return;
      }
      if (ev.key === 'Tab' || (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing)) {
        ev.preventDefault();
        const chosen = opts[this.activeMentionIndex()];
        if (chosen) this.pickMention(chosen);
        return;
      }
    }
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) {
      ev.preventDefault();
      this.submit();
    }
  }

  submit(): void {
    const text = this.draft().trim();
    const inv = parseSlashCommand(text, this.commands());
    if (inv) {
      const cmd = this.commands().find((c) => c.name === inv.name);
      if (this.busy() && !cmd?.allowWhileBusy) {
        this.showNotice(`/${inv.name} can't run while a turn is in progress. Use /stop first.`);
        return;
      }
      if (this.recognition) this.cancelDictationKeepText();
      this.commandNotice.set('');
      this.clear();
      this.command.emit(inv);
      return;
    }
    if (!this.canSend() || this.busy()) return;
    if (this.recognition) this.cancelDictationKeepText();
    this.commandNotice.set('');
    this.submitted.emit({ text, attachments: this.attachments() });
  }

  /** Sending mid-dictation keeps the text but stops listening (no late results). */
  private cancelDictationKeepText(): void {
    const rec = this.recognition;
    this.endDictation();
    rec?.abort();
  }

  /** Called by the parent once the message was actually handed to the hub. */
  clear(): void {
    this.draft.set('');
    if (this.persistDraft()) saveDraft(this.sessionId(), '');
    this.revokePreviewUrls(this.attachments());
    this.attachments.set([]);
    this.previewImage.set(null);
    this.uploadError.set('');
    const el = this.textarea()?.nativeElement;
    if (el) el.style.height = '';
  }

  onPaste(ev: ClipboardEvent): void {
    const dt = ev.clipboardData;
    if (!dt) return;
    const files = this.allowAttachments() ? extractClipboardFiles(dt) : [];
    const plain = dt.getData('text/plain') || '';
    const html = dt.getData('text/html') || '';

    // Pasted images or copied OS files (SYR-XA8SV).
    if (files.length > 0) {
      const hasImages = files.some((f) => isImageFile(f));
      const trimmedPlain = plain.trim();
      const plainIsOnlyFilename =
        !trimmedPlain || files.some((f) => f.name && trimmedPlain === f.name);
      if (hasImages || plainIsOnlyFilename) {
        ev.preventDefault();
        const now = new Date();
        void this.uploadFiles(files.map((f) => withNormalizedPastedName(f, now)));
        return;
      }
    }

    // Smart table pasting from HTML pages / spreadsheets (SYR-EW63Z), bypassed on Ctrl/Cmd+Shift+V.
    const bypass = Date.now() <= this.plainPasteUntil;
    this.plainPasteUntil = 0;
    if (bypass) return;

    const mdTable = clipboardTableToMarkdown(html, plain);
    if (mdTable) {
      ev.preventDefault();
      this.insertAtCursor(mdTable);
    }
  }

  private insertAtCursor(inserted: string): void {
    const el = this.textarea()?.nativeElement;
    const cur = this.draft();
    const start = el?.selectionStart ?? cur.length;
    const end = el?.selectionEnd ?? start;
    const next = cur.slice(0, start) + inserted + cur.slice(end);
    const nextCaret = start + inserted.length;
    this.draft.set(next);
    this.caret.set(nextCaret);
    if (this.persistDraft()) saveDraft(this.sessionId(), next);
    if (el) {
      el.value = next;
      el.style.height = 'auto';
      el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.4)}px`;
      el.setSelectionRange(nextCaret, nextCaret);
    }
  }

  onFilesPicked(ev: Event): void {
    const input = ev.target as HTMLInputElement;
    if (input.files?.length) {
      void this.uploadFiles(Array.from(input.files));
      input.value = '';
    }
  }

  onDragOver(ev: DragEvent): void {
    ev.preventDefault();
    this.lastDragOverAt = Date.now();
    this.dragOver.set(true);
  }

  onDrop(ev: DragEvent): void {
    ev.preventDefault();
    this.dragOver.set(false);
    if (this.host.isDesktopApp && this.isLocalWorker()) {
      const localPaths = this.host.consumeRecentFileDrop();
      if (localPaths?.length) {
        this.insertLocalPathMentions(localPaths);
        return;
      }
    }
    const files = ev.dataTransfer?.files;
    if (files?.length) void this.uploadFiles(Array.from(files));
  }

  private insertLocalPathMentions(paths: string[]): void {
    const formatted = paths
      .map((p) => (/\s/.test(p) ? `@"${p}"` : `@${p}`))
      .join(' ');
    if (!formatted) return;
    const cur = this.draft();
    const el = this.textarea()?.nativeElement;
    const start = el?.selectionStart ?? cur.length;
    const needsLeadSpace = start > 0 && !/\s/.test(cur[start - 1]);
    this.insertAtCursor(`${needsLeadSpace ? ' ' : ''}${formatted} `);
  }

  private async uploadFiles(files: File[]): Promise<void> {
    const originSessionId = this.sessionId();
    this.uploadError.set('');
    this.uploadingCount.update((n) => n + files.length);
    for (const file of files) {
      const localImage = isImageFile(file);
      const previewUrl = localImage && typeof URL !== 'undefined' && typeof URL.createObjectURL === 'function'
        ? URL.createObjectURL(file)
        : undefined;
      try {
        const res = await this.api.uploadAttachment(file, {
          workerId: this.selection().workerId || undefined,
          sessionId: originSessionId || undefined,
        });
        if (this.sessionId() !== originSessionId) {
          if (previewUrl) this.revokeUrl(previewUrl);
          continue;
        }
        const isImg = Boolean(res.is_image ?? localImage);
        if (!isImg && previewUrl) this.revokeUrl(previewUrl);
        this.attachments.update((l) => [
          ...l,
          {
            filename: res.filename || file.name,
            remotePath: res.remote_path,
            size: res.size || file.size,
            workerId: res.worker_id,
            isImage: isImg,
            previewUrl: isImg ? previewUrl : undefined,
            mediaType: res.media_type || (isImg ? file.type : undefined),
          },
        ]);
      } catch (err) {
        if (previewUrl) this.revokeUrl(previewUrl);
        if (this.sessionId() === originSessionId) {
          this.uploadError.set(err instanceof Error ? err.message : `Upload failed for ${file.name}`);
        }
      } finally {
        this.uploadingCount.update((n) => Math.max(0, n - 1));
      }
    }
  }

  removeAttachment(path: string): void {
    const removed = this.attachments().filter((a) => a.remotePath === path);
    this.revokePreviewUrls(removed);
    this.attachments.update((l) => l.filter((a) => a.remotePath !== path));
  }

  private revokePreviewUrls(list: UploadedAttachment[]): void {
    for (const a of list) {
      if (a.previewUrl) this.revokeUrl(a.previewUrl);
    }
  }

  private revokeUrl(url: string): void {
    try {
      if (typeof URL !== 'undefined' && typeof URL.revokeObjectURL === 'function') URL.revokeObjectURL(url);
    } catch {
      // ignore
    }
  }

  formatBytes(size: number): string {
    if (size < 1024) return `${size}B`;
    if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)}KB`;
    return `${(size / (1024 * 1024)).toFixed(1)}MB`;
  }
}

/** Where a chat's unsent text is kept across a reload (this window only). */
function draftKey(sessionId: string): string {
  return `syre.draft.${sessionId || 'new'}`;
}

function saveDraft(sessionId: string, text: string): void {
  try {
    if (text) sessionStorage.setItem(draftKey(sessionId), text);
    else sessionStorage.removeItem(draftKey(sessionId));
  } catch {
    // storage unavailable: the draft lives in memory only
  }
}

function loadDraft(sessionId: string): string {
  try {
    return sessionStorage.getItem(draftKey(sessionId)) ?? '';
  } catch {
    return '';
  }
}
