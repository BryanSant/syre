import { PeopleStore } from '../core/state/people.store';
import { UpdateStore } from '../core/state/update.store';
import { WorkspaceFolderInputComponent } from '../shared/machines/workspace-folder-input.component';
import { BranchTemplateInputComponent } from '../shared/work-context/branch-template-input.component';
import { MachineTargetPickerComponent } from '../shared/machines/machine-target-picker.component';
import { Component, ElementRef, OnInit, computed, effect, inject, input, output, signal, viewChild } from '@angular/core';
import type { DevicesView } from '../features/auth/devices-dialog.component';
import { FormsModule } from '@angular/forms';
import { AppSettings, PermissionMode } from '../core/models/syre.models';
import { DELIVERY_MODE_OPTIONS, DeliveryMode, MERGE_STYLE_OPTIONS, MergeStyle } from '../core/models/review.models';
import { ApiClientService } from '../core/services/api-client.service';
import { AuthService } from '../core/services/auth.service';
import { NotificationService } from '../core/services/notification.service';
import { ThemePreference, ThemeService } from '../core/services/theme.service';
import { ActivityDisplayMode, ChatActivityPreferenceService } from '../core/services/chat-activity-preference.service';
import { FleetStore, DEFAULT_CHAT_FONT_SIZE, clampChatFontSize } from '../core/state/fleet.store';
import { IconComponent } from '../shared/icon.component';
import { ModalDialogComponent } from '../shared/modal-dialog.component';
import { AgentAccountsStore } from '../core/state/agent-accounts.store';
import { defaultModel, effortsFor, findModel } from '../features/chat/composer/composer-logic';
import { QuestionInsightsComponent } from '../features/questions/question-insights.component';
import { AutopilotPolicySettingsComponent } from '../features/autopilot/autopilot-policy-settings.component';
import { ForgeSettingsComponent } from './forge-settings.component';
import { CredentialVaultSettingsComponent } from './credential-vault-settings.component';
import { AgentProfilesSettingsComponent } from './agent-profiles-settings.component';
import { StorageSettingsComponent } from './storage-settings.component';
import { EnvironmentsSettingsComponent } from '../features/deploy/environments-settings.component';
import { ShellPolicySettingsComponent } from './shell-policy-settings.component';
import { StallSettingsComponent } from './stall-settings.component';
import { EditorSettingsComponent } from './editor-settings.component';
import { PolicyReportComponent } from './policy-report.component';
import { MachineCredentialsSecurityComponent } from './machine-credentials-security.component';

@Component({
  selector: 'app-settings-modal',
  standalone: true,
  imports: [FormsModule, IconComponent, ModalDialogComponent, MachineTargetPickerComponent, WorkspaceFolderInputComponent, BranchTemplateInputComponent, QuestionInsightsComponent, AutopilotPolicySettingsComponent, MachineCredentialsSecurityComponent, ForgeSettingsComponent, CredentialVaultSettingsComponent, AgentProfilesSettingsComponent, StorageSettingsComponent, EnvironmentsSettingsComponent, ShellPolicySettingsComponent, StallSettingsComponent, EditorSettingsComponent, PolicyReportComponent],
  template: `
    <app-modal-dialog labelledBy="settings-title" panelClass="w-full max-w-lg md:max-w-3xl lg:max-w-5xl xl:max-w-6xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] backdrop-blur-xl max-h-[88vh] flex flex-col overflow-hidden" (close)="close.emit()">
      <div data-dialog-header class="shrink-0 flex items-center justify-between px-6 pt-6 pb-4">
        <div>
          <h3 class="fs-15 font-semibold text-[var(--sy-text)]" id="settings-title">Settings</h3>
          <p class="fs-12 text-[var(--sy-text-muted)]">
            Saved on the hub and applied right away.
          </p>
        </div>
        <button type="button" class="sy-icon-btn shrink-0" aria-label="Close dialog" (click)="close.emit()">
          <app-icon name="close" [size]="13" />
        </button>
      </div>

      <form (ngSubmit)="save()" class="flex-1 min-h-0 flex flex-col fs-12">
       <div class="flex-1 min-h-0 flex">
        <!-- Section nav: md and up; phones keep the single scrolling column (SYR-KD02Y) -->
        <nav aria-label="Settings sections" class="hidden md:block w-44 shrink-0 overflow-y-auto pl-4 pr-2 pb-4" data-testid="settings-nav">
          <ul class="m-0 p-0 list-none space-y-0.5">
            @for (s of navSections(); track s.id) {
              <li>
                <button
                  type="button"
                  class="sy-hit w-full text-left rounded-[var(--sy-radius-md)] px-2.5 py-1.5 fs-12.5 cursor-pointer transition-colors"
                  [class]="activeSection() === s.id ? 'bg-[var(--sy-raised)] text-[var(--sy-text)]' : 'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]'"
                  [attr.aria-current]="activeSection() === s.id ? 'true' : null"
                  [attr.data-section]="s.id"
                  (click)="goToSection(s.id)"
                >{{ s.label }}</button>
              </li>
            }
          </ul>
        </nav>

        <div #scroller data-dialog-focus tabindex="-1" role="region" aria-label="Settings content" class="flex-1 min-w-0 overflow-y-auto px-6 md:pl-2 pb-4 space-y-4 focus-visible:outline-none" data-testid="settings-sections" (scroll)="onScroll()">
        <!-- Appearance: prominent at the top of Settings; defaults to Dark mode -->
        <div id="settings-appearance" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3" data-testid="settings-appearance">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div>
              <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]" id="settings-theme-label">
                Appearance
              </div>
              <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
                @if (theme.preference() === 'system') {
                  Matches your OS ({{ theme.isDark() ? 'Dark' : 'Light' }}). Saved on this device.
                } @else {
                  Always uses {{ theme.preference() === 'dark' ? 'Dark' : 'Light' }} mode on this device.
                }
              </p>
            </div>
            <div
              role="radiogroup"
              aria-labelledby="settings-theme-label"
              class="inline-flex items-center gap-0.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1"
              data-testid="theme-toggle"
            >
              @for (opt of themeOptions; track opt.value) {
                <button
                  type="button"
                  role="radio"
                  class="sy-hit inline-flex items-center gap-1.5 rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors"
                  [class]="theme.preference() === opt.value
                    ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]'
                    : 'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]'"
                  [attr.aria-checked]="theme.preference() === opt.value"
                  [attr.data-theme-option]="opt.value"
                  (click)="theme.setPreference(opt.value)"
                >
                  <app-icon [name]="opt.icon" [size]="13" />
                  <span>{{ opt.label }}</span>
                </button>
              }
            </div>
          </div>

          <div class="border-t border-[var(--sy-hairline)] pt-3 flex flex-wrap items-center justify-between gap-3" data-testid="settings-activity-display">
            <div class="min-w-0 flex-1">
              <div class="fs-12 font-medium text-[var(--sy-text)]" id="settings-activity-label">
                Chat activity display
              </div>
              <p class="m-0 mt-0.5 fs-11.5 text-[var(--sy-text-secondary)]">
                @if (chatActivity.isPreview()) {
                  Shows a compact 3-line faded preview of recent steps &amp; thinking while working, collapsing smoothly when the reply starts. Saved on this device.
                } @else {
                  Single-line live status ticker with zero vertical layout shift; click any turn to inspect the full trace. Saved on this device.
                }
              </p>
            </div>
            <div
              role="radiogroup"
              aria-labelledby="settings-activity-label"
              class="inline-flex items-center gap-0.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1 shrink-0"
              data-testid="activity-display-toggle"
            >
              @for (opt of activityDisplayOptions; track opt.value) {
                <button
                  type="button"
                  role="radio"
                  class="sy-hit inline-flex items-center gap-1.5 rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors"
                  [class]="chatActivity.mode() === opt.value
                    ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]'
                    : 'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]'"
                  [attr.aria-checked]="chatActivity.mode() === opt.value"
                  [attr.data-activity-option]="opt.value"
                  (click)="chatActivity.setMode(opt.value)"
                >
                  <app-icon [name]="opt.icon" [size]="13" />
                  <span>{{ opt.label }}</span>
                </button>
              }
            </div>
          </div>
        </div>

        <!-- Session, Terminal & Fleet Defaults -->
        <div id="settings-session" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3.5">
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Session Defaults &amp; Notifications
          </div>

          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div>
              <label for="settings-modal-default-account" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Default agent account</label>
              <select id="settings-modal-default-account"
                name="defaultAccount"
                [ngModel]="defaultAccountKey()"
                (ngModelChange)="onAccountChange($event)"
                class="sy-field w-full"
              >
                <option value="">Auto (last used)</option>
                @for (o of accountOptions(); track o.key) {
                  <option [value]="o.key">{{ o.label }}</option>
                }
              </select>
            </div>

            <div>
              <label for="settings-modal-default-model" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Default model</label>
              <select id="settings-modal-default-model"
                name="defaultModel"
                [ngModel]="defaultModel()"
                (ngModelChange)="onModelChange($event)"
                [disabled]="modelOptions().length === 0"
                class="sy-field w-full disabled:opacity-50"
              >
                <option value="">Account default</option>
                @for (m of modelOptions(); track m.id) {
                  <option [value]="m.id">{{ m.display_name }}</option>
                }
              </select>
            </div>
          </div>

          @if (effortOptions().length > 0) {
            <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label for="settings-modal-default-effort" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Default effort</label>
                <select id="settings-modal-default-effort"
                  name="defaultEffort"
                  [ngModel]="defaultEffort()"
                  (ngModelChange)="defaultEffort.set($event)"
                  class="sy-field w-full"
                >
                  <option value="">Model default</option>
                  @for (e of effortOptions(); track e.id) {
                    <option [value]="e.id">{{ e.label }}</option>
                  }
                </select>
              </div>
            </div>
          }

          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div>
              <label for="settings-modal-default-permission-mode" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Default Permission Mode</label>
              <select id="settings-modal-default-permission-mode"
                name="perm"
                [ngModel]="defaultPerm()"
                (ngModelChange)="defaultPerm.set($event)"
                class="sy-field w-full"
              >
                <option value="full_access">Full Access (Default)</option>
                <option value="sandboxed">Sandboxed (Opt-In)</option>
              </select>
            </div>
          </div>

          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div>
              <label for="settings-modal-chat-font-size" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Chat Font Size ({{ chatFontSize() }}px)</label>
              <input id="settings-modal-chat-font-size"
                type="range"
                name="chatFontSize"
                data-testid="settings-chat-font-size"
                min="12"
                max="20"
                [ngModel]="chatFontSize()"
                (ngModelChange)="chatFontSize.set(+$event)"
                class="w-full accent-[#4a668a] mt-2"
              />
            </div>

            <div>
              <label for="settings-modal-terminal-font-size-fonts" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Terminal Font Size ({{ fontSize() }}px)</label>
              <input id="settings-modal-terminal-font-size-fonts"
                type="range"
                name="fontSize"
                min="11"
                max="18"
                [ngModel]="fontSize()"
                (ngModelChange)="fontSize.set(+$event)"
                class="w-full accent-[#4a668a] mt-2"
              />
            </div>
          </div>

          <div class="flex items-center gap-5 pt-1">
            <label class="inline-flex items-center gap-2 text-[var(--sy-text)] cursor-pointer">
              <input type="checkbox" name="notifySound" [ngModel]="notifySound()" (ngModelChange)="notifySound.set($event)" class="accent-[#4a668a]" />
              <span>Subtle sound alerts</span>
            </label>
            <label class="inline-flex items-center gap-2 text-[var(--sy-text)] cursor-pointer">
              <input type="checkbox" name="notifyDesktop" [ngModel]="notifyDesktop()" (ngModelChange)="onToggleDesktop($event)" class="accent-[#4a668a]" />
              <span>Desktop notifications</span>
            </label>
          </div>
        </div>

        <!-- Delivery Defaults (SYR-H50YW) -->
        <div id="settings-delivery" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3">
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Delivery Defaults
          </div>
          <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
            What Approve does with finished work. Projects and repos can override these in Projects &amp; repos.
          </p>
          <div class="grid grid-cols-1 sm:grid-cols-[1.7fr_1fr] gap-3">
            <div>
              <label for="settings-modal-delivery-mode" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Default delivery mode</label>
              <select id="settings-modal-delivery-mode"
                name="defaultDeliveryMode"
                data-testid="settings-delivery-mode"
                [ngModel]="defaultDeliveryMode()"
                (ngModelChange)="defaultDeliveryMode.set($event)"
                class="sy-field w-full"
              >
                @for (opt of deliveryModeOptions; track opt.value) {
                  <option [value]="opt.value">{{ opt.label }}</option>
                }
              </select>
            </div>
            <div>
              <label for="settings-modal-merge-style" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Default merge style</label>
              <select id="settings-modal-merge-style"
                name="defaultMergeStyle"
                data-testid="settings-merge-style"
                [ngModel]="defaultMergeStyle()"
                (ngModelChange)="defaultMergeStyle.set($event)"
                class="sy-field w-full"
              >
                @for (opt of mergeStyleOptions; track opt.value) {
                  <option [value]="opt.value">{{ opt.label }}</option>
                }
              </select>
            </div>
          </div>
        </div>

        <!-- Forges (SYR-CK7S2) -->
        <sy-forge-settings class="block" />
        <sy-credential-vault-settings class="block" />
        <sy-agent-profiles-settings class="block" />

        <!-- Sign-in & devices -->
        <div id="settings-devices" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3">
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Sign-in &amp; devices</div>
          <div class="flex flex-wrap gap-2">
            <button type="button" class="sy-btn sy-btn-sm" data-testid="settings-devices" (click)="openDevices.emit('list')">Devices…</button>
            <button type="button" class="sy-btn sy-btn-sm" (click)="openDevices.emit('add')">Add a device…</button>
            <button type="button" class="sy-btn sy-btn-sm" (click)="openDevices.emit('mcp')">Connect an MCP client…</button>
          </div>
          <div class="flex items-center gap-2">
            <label for="settings-modal-device-idle-days" class="text-[var(--sy-text)]">Keep devices signed in while used every</label>
            <input id="settings-modal-device-idle-days" type="number" name="deviceIdleDays" min="1" max="3650"
              [ngModel]="deviceIdleDays()" (ngModelChange)="deviceIdleDays.set(+$event)"
              class="sy-field w-20 font-mono-ide" />
            <span class="text-[var(--sy-text)]">days</span>
          </div>
        </div>

        <!-- Where the Orchestrator runs (SYR-CNMDK) -->
        <div id="settings-orchestrator" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2" data-testid="settings-orchestrator-host">
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Orchestrator</div>
          <div class="flex flex-wrap items-center gap-2 fs-12 text-[var(--sy-text)]">
            <span>Runs on</span>
            <sy-machine-target-picker mode="host" emptyLabel="The hub's machine" [workerId]="orchestratorHost()" (workerChange)="orchestratorHost.set($event)" />
            @if (orchestratorHost()) {
              <button type="button" class="fs-11.5 text-[var(--sy-blue)] hover:underline" data-testid="orchestrator-host-default" (click)="orchestratorHost.set('')">Use the hub's machine</button>
            }
          </div>
          <p class="fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
            The machine the Orchestrator's own agent runs on, not where it sends work (each chat picks that under its composer). Applies to new Orchestrator chats; open ones keep their machine. If it is offline, new chats start on the hub's machine.
          </p>
        </div>

        <!-- Your name (SYR-98VFV) -->
        @if (ownerLogin()) {
          <div id="settings-name" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2" data-testid="settings-your-name">
            <label for="settings-display-name" class="block fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Your name</label>
            <input
              id="settings-display-name"
              type="text"
              maxlength="80"
              class="sy-field w-full max-w-sm"
              data-testid="settings-display-name"
              [placeholder]="detectedName() || ownerLogin()"
              [value]="myName()"
              (input)="myName.set($any($event.target).value)"
            />
            <p class="fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
              Shown instead of your login ({{ ownerLogin() }}), which appears on hover. Empty uses {{ detectedName() ? '"' + detectedName() + '", found in your git config or account' : 'your login' }}.
            </p>
          </div>
        }

        <!-- Fleet workspace folder (SYR-W3SVZ) -->
        <div id="settings-workspace" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2" data-testid="settings-workspace-folder">
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Fleet</div>
          <label class="block fs-12 text-[var(--sy-text)]">Workspace folder</label>
          <sy-workspace-folder-input [value]="workspaceFolder()" (valueChange)="workspaceFolder.set($event)" />
          <p class="fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
            One folder in each machine's home. An Orchestrator chat that may use several machines starts its work there; it is created on a machine the first time work lands on it. Each chat can pick another under its composer.
          </p>
          <!-- Branch names (SYR-3XZER) -->
          <label class="block fs-12 text-[var(--sy-text)] pt-2">Branch names</label>
          <sy-branch-template-input
            testId="settings-branch-template"
            placeholder="{type}/{ref}-{slug}"
            [value]="branchTemplate()"
            [user]="branchUser()"
            (valueChange)="branchTemplate.set($event)"
          />
          <p class="fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
            The branch Syre suggests for new work, and the one Autopilot works on. A project can set its own in Projects. Empty: Syre's default.
          </p>
        </div>

        <!-- Two-Track Autopilot Policy (SYR-8D5WZ) -->
        <sy-autopilot-policy-settings id="settings-autopilot" class="block" />

        <!-- Stalled sessions: the stall ladder's thresholds -->
        <sy-stall-settings id="settings-stall" class="block" />

        <!-- Orchestrator policy writes (SYR-P3H92) -->
        <div id="settings-policy" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2">
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Orchestrator policy</div>
          <label for="settings-orchestrator-policy-writes" class="block fs-12 text-[var(--sy-text)]">When the Orchestrator sets policy</label>
          <select
            id="settings-orchestrator-policy-writes"
            name="orchestratorPolicyWrites"
            data-testid="settings-orchestrator-policy-writes"
            [ngModel]="orchestratorPolicyWrites()"
            (ngModelChange)="orchestratorPolicyWrites.set($event)"
            class="sy-field w-full"
          >
            <option value="tighten">Tighten immediately (default)</option>
            <option value="confirm">Ask me to approve every change</option>
            <option value="none">Read-only</option>
          </select>
          <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
            Tightening (pause, throttle, drain, disable a provider) applies at once, attributed to you via Orchestrator, with Undo on the receipt. Ending a directive or raising a cap still needs your approval. Confirm turns every tightening change into a Decisions card.
          </p>
          <label class="flex items-start gap-2 pt-1 fs-12 text-[var(--sy-text)]">
            <input type="checkbox" class="mt-0.5" data-testid="settings-override-self-approve" [ngModel]="overrideSelfApprove()" (ngModelChange)="overrideSelfApprove.set($event)" name="overrideSelfApprove" />
            <span>Let the Orchestrator approve its own overrides<span class="block fs-11.5 text-[var(--sy-text-muted)]">Off by default: every break-glass request (a lifted hold, a suspended machine rule) waits for you. On, the Orchestrator's requests take effect at once and are reported as its own decision.</span></span>
          </label>
        </div>

        <!-- Weekly policy report: blocks and the overrides that followed (SYR-ADQZX) -->
        <sy-policy-report class="block" />

        <!-- Environments, their machines and secret sets (docs/design/factory.md, "Deploys") -->
        <sy-environments-settings class="block" />

        <!-- Shells left running by finished sessions (SYR-DCEZV) -->
        <sy-shell-policy-settings id="settings-shells" class="block" />
        <sy-editor-settings id="settings-editor" class="block" />

        <!-- Storage: size, breakdown, retention, Compact now (SYR-CSCWP) -->
        <sy-storage-settings id="settings-storage" class="block" />

        <!-- Orchestrator LLM Section -->
        <details id="settings-llm" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] group" [open]="apiKeySet()">
          <summary class="cursor-pointer list-none px-3.5 py-3 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] flex items-center justify-between">
            <span><span class="font-semibold">Advanced:</span> API-key orchestrator (optional)</span>
            <span class="fs-10.5 text-[var(--sy-text-muted)]">{{ apiKeySet() ? 'Configured' : 'Not needed for subscription agents' }}</span>
          </summary>
          <div class="px-3.5 pb-3.5 space-y-3">
          <p class="fs-11.5 text-[var(--sy-text-muted)]">
            Chats run on your signed-in agent CLIs by default. Configure a provider API key only if you want the API-key orchestrator as an extra backend.
          </p>

          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div>
              <label for="settings-modal-provider" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Provider</label>
              <select id="settings-modal-provider"
                name="provider"
                [ngModel]="provider()"
                (ngModelChange)="onProviderChange($event)"
                class="sy-field w-full"
              >
                <option value="openai">OpenAI / Compatible</option>
                <option value="anthropic">Anthropic</option>
                <option value="gemini">Google Gemini</option>
              </select>
            </div>

            <div>
              <label for="settings-modal-model" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Model</label>
              <input id="settings-modal-model"
                type="text"
                name="model"
                [ngModel]="model()"
                (ngModelChange)="model.set($event)"
                placeholder="model id (required)"
                class="sy-field w-full font-mono-ide"
              />
            </div>
          </div>

          <div>
            <label for="settings-modal-custom-base-url-optional" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Custom Base URL (optional — OpenRouter, Ollama, vLLM)</label>
            <input id="settings-modal-custom-base-url-optional"
              type="text"
              name="baseUrl"
              [ngModel]="baseUrl()"
              (ngModelChange)="baseUrl.set($event)"
              placeholder="https://api.openai.com/v1 or http://127.0.0.1:11434/v1"
              class="sy-field w-full font-mono-ide"
            />
          </div>

          <div>
            <div class="flex items-center justify-between mb-1">
              <label for="settings-modal-api-key" class="fs-11 text-[var(--sy-text-muted)]">API Key</label>
              @if (apiKeySet()) {
                <span class="inline-flex items-center gap-2 fs-10">
                  <span class="text-[#69b879]">● Configured</span>
                  <button type="button" (click)="clearKey()" class="text-[var(--sy-text-muted)] hover:text-[#f09595] underline cursor-pointer">
                    Clear
                  </button>
                </span>
              }
            </div>
            <input id="settings-modal-api-key"
              type="password"
              name="apiKey"
              [ngModel]="apiKey()"
              (ngModelChange)="apiKey.set($event)"
              [placeholder]="apiKeySet() ? '•••••••••••••••• (enter new key to replace)' : 'sk-...'"
              class="sy-field w-full font-mono-ide"
            />
          </div>
        </div>
        </details>

        <sy-question-insights id="settings-questions" class="block" />

        <app-machine-credentials-security id="settings-security" class="block" />

        <!-- Software update (SYR-AXR9K) -->
        <div id="settings-updates" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 flex items-center gap-3" data-testid="settings-updates">
          <div class="flex-1 min-w-0">
            <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Software update</div>
            <p class="mt-1 fs-12 text-[var(--sy-text-secondary)]">Syre {{ updates.status()?.current || '' }}. Syre updates itself and every machine when a new version is published.</p>
          </div>
          <button type="button" class="sy-btn sy-btn-sm" data-testid="settings-check-updates" (click)="openUpdates.emit()">Check for Updates…</button>
        </div>
        </div>
       </div>

       <div class="shrink-0 space-y-2 border-t border-[var(--sy-hairline)] px-6 py-3">
        @if (error()) {
          <div class="rounded-md bg-[#e05d5d]/10 px-3 py-2.5 text-[var(--sy-red)]">
            {{ error() }}
          </div>
        }
        @if (savedNotice()) {
          <div class="rounded-md bg-[#69b879]/10 px-3 py-2.5 text-[var(--sy-green)]">
            Settings saved and applied.
          </div>
        }

        <div class="flex justify-end gap-2">
          <button
            type="button"
            (click)="close.emit()"
            class="sy-btn sy-btn-sm"
          >
            Close
          </button>
          <button
            type="submit"
            data-testid="settings-save"
            [disabled]="saving() || !dirty()"
            class="sy-btn sy-btn-primary"
          >
            {{ saving() ? 'Saving...' : 'Save Settings' }}
          </button>
        </div>
       </div>
      </form>
    </app-modal-dialog>
  `,
})
export class SettingsModalComponent implements OnInit {
  readonly focusSection = input<'forges' | 'orchestrator' | 'autopilot' | 'environments' | null>(null);
  readonly close = output<void>();
  /** Opens Settings → Devices on a view. */
  readonly openDevices = output<DevicesView>();
  /** Check for Updates… (SYR-AXR9K). */
  readonly openUpdates = output<void>();
  readonly updates = inject(UpdateStore);
  /** How long machine vitals and load are kept (fixed tiers on the hub). */

  private readonly hostEl = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  private readonly auth = inject(AuthService);
  private readonly people = inject(PeopleStore);
  /** The name the user set (empty: the detected one); what detection found. */
  readonly myName = signal('');
  readonly detectedName = signal('');
  /** The login of the account the hub runs as: whose name this is. */
  readonly ownerLogin = signal('');
  private readonly savedMyName = signal('');
  private readonly notifications = inject(NotificationService);
  private readonly agentAccounts = inject(AgentAccountsStore);
  readonly theme = inject(ThemeService);
  readonly chatActivity = inject(ChatActivityPreferenceService);
  readonly themeOptions: ReadonlyArray<{ value: ThemePreference; label: string; icon: string }> = [
    { value: 'system', label: 'System', icon: 'monitor' },
    { value: 'light', label: 'Light', icon: 'sun' },
    { value: 'dark', label: 'Dark', icon: 'moon' },
  ];
  readonly activityDisplayOptions: ReadonlyArray<{ value: ActivityDisplayMode; label: string; icon: string }> = [
    { value: 'preview', label: 'Live preview', icon: 'list-todo' },
    { value: 'compact', label: 'Compact', icon: 'activity' },
  ];

  constructor() {
    effect(() => {
      const section = this.focusSection();
      if (section) {
        this.activeSection.set(section);
        this.spyPausedUntil = Date.now() + 600;
        queueMicrotask(() => {
          this.hostEl.nativeElement.querySelector(`#settings-${section}`)?.scrollIntoView({ block: 'start' });
        });
      }
    });
    effect(() => {
      if (this.dirty()) this.savedNotice.set(false);
    });
  }

  /** The section column: it scrolls, while the nav and the Save bar stay put. */
  private readonly scroller = viewChild<ElementRef<HTMLElement>>('scroller');
  /** Sections in the left nav (md and up); each id is `settings-<id>` in the column. */
  readonly navSections = computed(() => [
    { id: 'appearance', label: 'Appearance' },
    { id: 'session', label: 'Session' },
    { id: 'delivery', label: 'Delivery' },
    { id: 'forges', label: 'Forges' },
    { id: 'credentials', label: 'Credentials' },
    { id: 'agent-profiles', label: 'Agent Profiles' },
    { id: 'devices', label: 'Devices' },
    { id: 'orchestrator', label: 'Orchestrator' },
    ...(this.ownerLogin() ? [{ id: 'name', label: 'Your name' }] : []),
    { id: 'workspace', label: 'Fleet' },
    { id: 'autopilot', label: 'Autopilot' },
    { id: 'policy', label: 'Policy' },
    { id: 'environments', label: 'Environments' },
    { id: 'shells', label: 'Shells' },
    { id: 'editor', label: 'Editor' },
    { id: 'storage', label: 'Storage' },
    { id: 'llm', label: 'API key' },
    { id: 'questions', label: 'Questions' },
    { id: 'security', label: 'Security' },
    { id: 'updates', label: 'Updates' },
  ]);
  /** The section the column is showing, highlighted in the nav. */
  readonly activeSection = signal('appearance');
  /** While a nav click or deep link scrolls, the scroll position doesn't pick the section. */
  private spyPausedUntil = 0;

  goToSection(id: string): void {
    const el = this.hostEl.nativeElement.querySelector<HTMLElement>(`#settings-${id}`);
    if (!el) return;
    this.activeSection.set(id);
    this.spyPausedUntil = Date.now() + 1000;
    const reduce = typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches;
    el.scrollIntoView({ block: 'start', behavior: reduce ? 'auto' : 'smooth' });
    // Move keyboard focus to the section, so Tab continues inside it.
    if (!el.hasAttribute('tabindex')) el.setAttribute('tabindex', '-1');
    el.classList.add('outline-none');
    el.focus({ preventScroll: true });
  }

  onScroll(): void {
    if (Date.now() < this.spyPausedUntil) return;
    const box = this.scroller()?.nativeElement;
    if (!box) return;
    const ids = this.navSections().map((s) => s.id);
    if (box.scrollTop + box.clientHeight >= box.scrollHeight - 2) {
      this.activeSection.set(ids[ids.length - 1]);
      return;
    }
    const top = box.getBoundingClientRect().top + 80;
    let active = ids[0];
    for (const id of ids) {
      const el = box.querySelector<HTMLElement>(`#settings-${id}`);
      if (el && el.getBoundingClientRect().top <= top) active = id;
    }
    this.activeSection.set(active);
  }

  readonly provider = signal('openai');
  readonly model = signal<string>('');
  readonly baseUrl = signal('');
  readonly apiKey = signal('');
  readonly apiKeySet = signal(false);
  readonly clearApiKey = signal(false);
  readonly defaultAgent = signal('');
  readonly defaultAccountId = signal('');
  readonly defaultModel = signal('');
  readonly defaultEffort = signal('');

  /** The fleet's subscriptions that can chat, one entry each. */
  readonly accountOptions = computed(() =>
    this.agentAccounts
      .accounts()
      .filter((a) => a.chat_supported !== false)
      .map((a) => ({ key: `${a.agent}:${a.id}`, label: a.label, agent: a.agent, id: a.id })),
  );
  readonly defaultAccountKey = computed(() =>
    this.defaultAccountId() ? `${this.defaultAgent()}:${this.defaultAccountId()}` : '',
  );
  private readonly selectedAccount = computed(() => {
    const id = this.defaultAccountId();
    if (!id) return null;
    const a = this.agentAccounts.find(id);
    return a && a.agent === this.defaultAgent() ? a : null;
  });
  readonly modelOptions = computed(() => this.selectedAccount()?.models ?? []);
  readonly effortOptions = computed(() =>
    effortsFor(findModel(this.selectedAccount(), this.defaultModel()) ?? defaultModel(this.selectedAccount())),
  );
  readonly defaultPerm = signal<PermissionMode>('full_access');
  readonly fontSize = signal(13);
  readonly chatFontSize = signal(DEFAULT_CHAT_FONT_SIZE);
  readonly notifySound = signal(true);
  readonly notifyDesktop = signal(false);
  readonly deviceIdleDays = signal(90);
  readonly defaultDeliveryMode = signal<DeliveryMode>('');
  readonly defaultMergeStyle = signal<MergeStyle>('squash');
  readonly orchestratorPolicyWrites = signal('tighten');
  /** The fleet workspace folder ('' = the top suggestion). */
  readonly workspaceFolder = signal('');
  /** The fleet's branch-name template ('' = Syre's default; SYR-3XZER). */
  readonly branchTemplate = signal('');
  readonly branchUser = signal('');
  /** The machine new Orchestrator chats run on ('' = the hub's own). */
  readonly orchestratorHost = signal('');
  readonly overrideSelfApprove = signal(false);
  readonly deliveryModeOptions = DELIVERY_MODE_OPTIONS;
  readonly mergeStyleOptions = MERGE_STYLE_OPTIONS;

  readonly saving = signal(false);
  readonly error = signal('');
  readonly savedNotice = signal(false);

  private readonly payload = computed(() => ({
    llm_provider: this.provider(),
    llm_model: this.model().trim(),
    llm_base_url: this.baseUrl().trim(),
    llm_api_key: this.apiKey().trim() || undefined,
    clear_api_key: this.clearApiKey(),
    default_agent: this.defaultAgent().trim(),
    default_account_id: this.defaultAccountId(),
    default_model: this.defaultModel().trim(),
    default_effort: this.defaultEffort(),
    default_permission_mode: this.defaultPerm(),
    terminal_font_size: this.fontSize(),
    chat_font_size: this.chatFontSize(),
    notify_sound: this.notifySound(),
    notify_desktop: this.notifyDesktop(),
    device_idle_days: Math.min(3650, Math.max(1, Math.round(this.deviceIdleDays() || 90))),
    default_delivery_mode: this.defaultDeliveryMode(),
    default_merge_style: this.defaultMergeStyle(),
    orchestrator_policy_writes: this.orchestratorPolicyWrites(),
    orchestrator_worker_id: this.orchestratorHost(),
    workspace_folder: this.workspaceFolder(),
    branch_template: this.branchTemplate(),
    override_self_approve: this.overrideSelfApprove(),
  }));
  private readonly baseline = signal<string | null>(null);
  readonly dirty = computed(
    () =>
      this.baseline() !== null &&
      (JSON.stringify(this.payload()) !== this.baseline() || this.myName().trim() !== this.savedMyName()),
  );

  private async loadMyName(): Promise<void> {
    try {
      const { people, owner } = await this.api.getPeople();
      this.ownerLogin.set(owner ?? '');
      const me = people.find((p) => p.login === owner);
      const saved = me?.override ?? '';
      this.savedMyName.set(saved);
      this.myName.set(saved);
      this.detectedName.set(me && !me.override ? (me.display_name ?? '') : '');
    } catch {
      // Leave the field empty.
    }
  }

  private apply(s: AppSettings): void {
    this.provider.set(s.llm_provider || 'openai');
    this.model.set(s.llm_model || '');
    this.baseUrl.set(s.llm_base_url || '');
    this.apiKeySet.set(!!s.llm_api_key_set);
    this.defaultAgent.set(s.default_agent || '');
    this.defaultAccountId.set(s.default_account_id || '');
    this.defaultModel.set(s.default_model || '');
    this.defaultEffort.set(s.default_effort || '');
    this.defaultPerm.set(s.default_permission_mode || 'full_access');
    this.fontSize.set(s.terminal_font_size || 13);
    this.chatFontSize.set(clampChatFontSize(s.chat_font_size));
    this.notifySound.set(!!s.notify_sound);
    this.notifyDesktop.set(!!s.notify_desktop);
    this.deviceIdleDays.set(s.device_idle_days || 90);
    this.defaultDeliveryMode.set(s.default_delivery_mode || '');
    this.defaultMergeStyle.set(s.default_merge_style || 'squash');
    this.orchestratorPolicyWrites.set(s.orchestrator_policy_writes || 'tighten');
    this.orchestratorHost.set(s.orchestrator_worker_id || '');
    this.workspaceFolder.set(s.workspace_folder || '');
    this.branchTemplate.set(s.branch_template || '');
    this.branchUser.set(s.branch_user || '');
    this.overrideSelfApprove.set(!!s.override_self_approve);
  }

  async ngOnInit(): Promise<void> {
    void this.loadMyName();
    try {
      const s = await this.api.getSettings();
      this.fleet.settings.set(s);
      this.apply(s);
      this.baseline.set(JSON.stringify(this.payload()));
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Failed to load settings');
    }
  }

  onProviderChange(next: string): void {
    this.provider.set(next);
  }

  onAccountChange(key: string): void {
    const opt = this.accountOptions().find((o) => o.key === key);
    this.defaultAgent.set(opt?.agent ?? '');
    this.defaultAccountId.set(opt?.id ?? '');
    if (!this.modelOptions().some((m) => m.id === this.defaultModel())) this.defaultModel.set('');
    this.defaultEffort.set('');
  }

  onModelChange(id: string): void {
    this.defaultModel.set(id);
    if (!this.effortOptions().some((e) => e.id === this.defaultEffort())) this.defaultEffort.set('');
  }

  onToggleDesktop(enabled: boolean): void {
    this.notifyDesktop.set(enabled);
    if (enabled) {
      void this.notifications.requestDesktopPermission();
    }
  }

  clearKey(): void {
    this.clearApiKey.set(true);
    this.apiKeySet.set(false);
    this.apiKey.set('');
  }

  async save(): Promise<void> {
    if (this.saving() || !this.dirty()) return;
    this.saving.set(true);
    this.error.set('');
    this.savedNotice.set(false);
    try {
      const updated = await this.api.updateSettings(this.payload());
      this.fleet.settings.set(updated);
      this.apply(updated);
      this.auth.provider.set(updated.llm_provider);
      this.auth.model.set(updated.llm_model);
      this.apiKey.set('');
      this.clearApiKey.set(false);
      this.baseline.set(JSON.stringify(this.payload()));
      if (this.myName().trim() !== this.savedMyName()) {
        const me = await this.api.setMyName(this.myName().trim());
        this.people.apply(me);
        const saved = me.override ?? '';
        this.savedMyName.set(saved);
        this.myName.set(saved);
      }
      this.savedNotice.set(true);
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Failed to save settings');
    } finally {
      this.saving.set(false);
    }
  }
}
