import { Component, DestroyRef, computed, effect, inject, input, output, signal, untracked } from '@angular/core';
import { DirectiveParams, ListeningPort, MachineDaemonStatus, MachinePolicy, MachineRole, Worker } from '../core/models/syre.models';
import { isVersionMismatch } from '../core/models/version';
import { sidUrl } from '../core/routing/sid-links';
import { ApiClientService } from '../core/services/api-client.service';
import { FleetStore } from '../core/state/fleet.store';
import { IconComponent } from '../shared/icon.component';
import { ModalDialogComponent } from '../shared/modal-dialog.component';
import { TooltipDirective } from '../shared/tooltip.directive';
import { ControlStore } from '../core/state/control.store';
import { HoldsRequestsComponent } from '../features/control/holds-requests.component';
import { ActionsTimelineComponent } from '../features/control/actions-timeline.component';
import { MACHINE_ROLES, activeMachineDirectives, clockSkewText, directiveBadgeText, guardrailLabel, machineRole, offlineText, providerBadgesForWorker, spoolSummary, transportHint, transportLabel, windowsStartText } from '../views/fleet/fleet-logic';
import { MachineCredentialComponent } from './machine-credential.component';

import { MachineResourcesComponent } from './machine-resources.component';
import { diskText, formatMB, osText } from '../shared/machines/machine-specs';
import { LabelChipsComponent } from '../shared/machines/label-chips.component';
import { MachinePolicyEditorComponent } from '../features/policy/machine-policy-editor.component';
import { validateWorkspaceRoot } from '../features/policy/machine-policy';
import { DisplayIdPipe } from '../shared/display-id.pipe';
import { displayId } from '../core/models/issue-label';

@Component({
  selector: 'app-machine-detail-modal',
  standalone: true,
  imports: [DisplayIdPipe, IconComponent, ModalDialogComponent, TooltipDirective, HoldsRequestsComponent, ActionsTimelineComponent, MachineCredentialComponent, MachineResourcesComponent, LabelChipsComponent, MachinePolicyEditorComponent],
  template: `
    <app-modal-dialog labelledBy="machine-detail-title" panelClass="w-full max-w-[580px] rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-6 space-y-5 max-h-[88vh] overflow-y-auto" (close)="close.emit()">
      <!-- Header -->
      <div data-dialog-header class="flex items-start justify-between gap-3">
        <div class="flex items-start gap-3 min-w-0">
          <div class="h-9 w-9 rounded-lg bg-[var(--sy-surface-1)] flex items-center justify-center shrink-0">
            <app-icon
              [name]="worker().isolation === 'container' ? 'container' : worker().os === 'darwin' ? 'monitor' : 'server'"
              [size]="16"
              class="text-[var(--sy-text-secondary)]"
            />
          </div>
          <div class="min-w-0">
            <div class="flex items-center gap-2 flex-wrap">
              <h3 class="fs-15 font-semibold text-[var(--sy-text)] truncate" id="machine-detail-title">{{ worker().name }}</h3>
              <span
                class="inline-flex items-center gap-1 rounded-full px-2 py-0.5 fs-10.5 font-medium"
                [class.bg-[#69b879]/15]="worker().status === 'online'"
                [class.text-[#8fd49d]]="worker().status === 'online'"
                [class.bg-[#2a2c34]]="worker().status !== 'online'"
                [class.text-[#8e9098]]="worker().status !== 'online'"
              >
                <span
                  class="h-1.5 w-1.5 rounded-full"
                  [class.bg-[#69b879]]="worker().status === 'online'"
                  [class.bg-[#686a72]]="worker().status !== 'online'"
                ></span>
                {{ worker().status }}
              </span>
            </div>
            <div class="fs-11.5 text-[var(--sy-text-muted)] font-mono-ide mt-0.5 truncate">
              {{ worker().os }}/{{ worker().arch }} · {{ worker().isolation }} · {{ worker().host_group }}
            </div>
            <div class="mt-1.5" data-testid="machine-labels">
              <sy-label-chips
                [labels]="worker().labels ?? []"
                [editable]="true"
                [suggestions]="fleet.allLabels()"
                [busy]="labelBusy()"
                (add)="addLabel($event)"
                (remove)="removeLabel($event)"
              />
            </div>
            @if (labelError()) {
              <div role="alert" class="fs-11 text-[var(--sy-red)] mt-1">{{ labelError() }}</div>
            }
          </div>
        </div>

        <button
          type="button"
          (click)="close.emit()"
          aria-label="Close dialog"
          class="sy-icon-btn shrink-0"
        >
          <app-icon name="close" [size]="13" />
        </button>
      </div>

      <!-- Core Identity & Runtime Grid -->
      <div class="grid grid-cols-2 sm:grid-cols-4 gap-2 fs-11">
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5">
          <div class="text-[var(--sy-text-muted)] fs-10">Permission</div>
          <div
            class="font-mono-ide mt-0.5 font-medium"
            [class.text-[#d9a043]]="worker().permission_mode === 'full_access'"
            [class.text-[#8fd49d]]="worker().permission_mode !== 'full_access'"
          >
            {{ worker().permission_mode }}
          </div>
        </div>
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5">
          <div class="text-[var(--sy-text-muted)] fs-10">Active Sessions</div>
          <div class="font-mono-ide mt-0.5 text-[var(--sy-text)]" data-testid="machine-active-sessions">
            {{ activeSessionsCount() }}
          </div>
        </div>
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5">
          <div class="text-[var(--sy-text-muted)] fs-10">Last Seen</div>
          <div class="font-mono-ide mt-0.5 text-[var(--sy-text)] truncate">{{ lastSeenLabel() }}</div>
        </div>
      </div>

      <!-- Worker ID row -->
      <div class="flex items-center justify-between gap-2 rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11">
        <div class="min-w-0">
          <span class="text-[var(--sy-text-muted)] mr-2">Worker ID</span>
          <span class="font-mono-ide text-[var(--sy-text)] break-all" [syTooltip]="worker().id">{{ (worker().sid | displayId) || worker().id }}</span>
        </div>
        <div class="flex items-center gap-1.5 shrink-0">
          @if (worker().sid) {
            <button
              type="button"
              (click)="copyMachineLink()"
              data-testid="copy-machine-link"
              class="inline-flex items-center gap-1 rounded bg-[#22242b] hover:bg-[#2b2e37] px-2 py-0.5 fs-10.5 text-[var(--sy-text)] transition cursor-pointer"
            >
              <app-icon [name]="copiedLink() ? 'check' : 'link'" [size]="10" />
              <span>{{ copiedLink() ? 'Copied' : 'Copy link' }}</span>
            </button>
          }
          <button
            type="button"
            (click)="copyWorkerId()"
            class="inline-flex items-center gap-1 rounded bg-[#22242b] hover:bg-[#2b2e37] px-2 py-0.5 fs-10.5 text-[var(--sy-text)] transition cursor-pointer"
          >
            <app-icon name="copy" [size]="10" />
            <span>{{ copiedId() ? 'Copied' : 'Copy' }}</span>
          </button>
        </div>
      </div>

      <!-- Machine control: drain, suspend all, stop all; holds and requests here (PRD §5.8a) -->
      <section class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-2.5" aria-labelledby="machine-control-heading" data-testid="machine-control">
        <div class="flex items-center justify-between gap-2 flex-wrap">
          <div class="flex items-center gap-2">
            <h4 id="machine-control-heading" class="text-[var(--sy-text-muted)]">Control</h4>
            @if (worker().drained) {
              <span class="rounded-full px-2 py-0.5 fs-10.5 font-medium bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]" data-testid="machine-drained">
                Drained: no new work
              </span>
            }
            @for (b of directiveRows(); track b.id) {
              <span class="rounded-full px-2 py-0.5 fs-10.5 font-medium" style="color:#9ec5ff;box-shadow:inset 0 0 0 1px var(--sy-blue)" data-badge="DIRECTIVE" data-testid="directive-badge">{{ b.text }}</span>
            }
          </div>
          <div class="flex items-center gap-1 flex-wrap">
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="machine-drain"
              [attr.aria-pressed]="!!worker().drained"
              [disabled]="control.isBusy(worker().id)"
              (click)="control.setDrained(worker().id, !worker().drained)"
              [syTooltip]="worker().drained ? 'Accept new work again' : 'Finish current work and accept nothing new'"
            >
              <app-icon name="drain" [size]="11" />
              {{ worker().drained ? 'Undrain' : 'Drain' }}
            </button>
            <button type="button" class="sy-btn sy-btn-sm" data-testid="machine-suspend-all" [disabled]="control.isBusy(worker().id)" (click)="control.workerBulk(worker().id, 'suspend-all')" syTooltip="Suspend every managed session on this machine">
              <app-icon name="pause" [size]="11" />
              Suspend all
            </button>
            <button type="button" class="sy-btn sy-btn-sm" data-testid="machine-resume-all" [disabled]="control.isBusy(worker().id)" (click)="control.workerBulk(worker().id, 'resume-all')" syTooltip="Resume suspended sessions on this machine">
              <app-icon name="play" [size]="11" />
              Resume all
            </button>
            <button type="button" class="sy-btn sy-btn-sm sy-btn-danger" data-testid="machine-stop-all" [disabled]="control.isBusy(worker().id)" (click)="openStopConfirm()" syTooltip="Gracefully stop every managed session on this machine with a grace period">
              <app-icon name="stop" [size]="10" />
              Stop…
            </button>
          </div>
        </div>
        @if (confirmingStop()) {
          <div class="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] border border-[var(--sy-red)]/40 bg-[var(--sy-red-soft)] px-3 py-2 fs-12" data-testid="machine-stop-confirm-panel">
            <span class="text-[#f6c0c0]">Stop every managed session on <strong>{{ worker().name }}</strong>?</span>
            <div class="flex items-center gap-2">
              <label class="flex items-center gap-1.5 text-[#f6c0c0]">
                <span>Grace</span>
                <select
                  class="sy-field sy-field-sm"
                  data-testid="machine-stop-grace"
                  [value]="stopGraceS()"
                  (change)="stopGraceS.set(+$any($event.target).value)"
                >
                  <option value="5">5s</option>
                  <option value="10">10s</option>
                  <option value="30">30s</option>
                  <option value="60">60s</option>
                  <option value="300">300s</option>
                </select>
              </label>
              <button type="button" class="sy-btn sy-btn-sm" data-testid="machine-stop-cancel" (click)="confirmingStop.set(false)">Cancel</button>
              <button type="button" class="sy-btn sy-btn-sm sy-btn-danger" data-testid="machine-stop-confirm" (click)="confirmStopAll()">Stop sessions</button>
            </div>
          </div>
        }
        @for (b of directiveRows(); track b.id) {
          <div class="flex items-center justify-between gap-2">
            <span class="text-[var(--sy-text)]">{{ b.text }}</span>
            <button type="button" class="sy-btn sy-btn-sm" data-testid="directive-end" [disabled]="directiveBusy()" (click)="endDirective(b.id)">End</button>
          </div>
        }
        <form class="flex flex-wrap items-end gap-2" (submit)="$event.preventDefault(); createDirective()">
          <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
            <span>Policy</span>
            <select class="sy-field sy-field-sm" data-testid="directive-kind" [value]="directiveKind()" (change)="directiveKind.set($any($event.target).value)">
              <option value="machine.pause">Pause</option>
              <option value="machine.throttle">Throttle</option>
              <option value="machine.drain">Drain</option>
              <option value="machine.guardrails">Guardrails</option>
            </select>
          </label>
          @if (directiveKind() === 'machine.guardrails') {
            <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
              <span>Mode</span>
              <select class="sy-field sy-field-sm" data-testid="directive-guardrails" [value]="directiveGuardrails()" (change)="directiveGuardrails.set($any($event.target).value)">
                <option value="adaptive_strict">Strict</option>
                <option value="adaptive">Adaptive</option>
                <option value="passthrough">Passthrough</option>
                <option value="hermetic_container" title="Every agent session runs in a container (Linux with Podman or Docker)">Container</option>
              </select>
            </label>
          }
          @if (directiveKind() === 'machine.pause') {
            <label class="flex items-center gap-1 text-[var(--sy-text)] pb-1">
              <input type="checkbox" data-testid="directive-suspend" [checked]="directiveSuspend()" (change)="directiveSuspend.set($any($event.target).checked)" />
              Suspend running
            </label>
          }
          @if (directiveKind() === 'machine.throttle') {
            <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
              <span>Max</span>
              <input type="number" min="0" class="sy-field sy-field-sm w-16" data-testid="directive-max" [value]="directiveMax()" (input)="directiveMax.set($any($event.target).value)" />
            </label>
          }
          <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
            <span>Until</span>
            <input type="datetime-local" class="sy-field sy-field-sm" data-testid="directive-until" [value]="directiveUntil()" (input)="directiveUntil.set($any($event.target).value)" />
          </label>
          <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)] min-w-[8rem] flex-1">
            <span>Reason</span>
            <input type="text" class="sy-field sy-field-sm w-full" data-testid="directive-reason" [value]="directiveReason()" (input)="directiveReason.set($any($event.target).value)" />
          </label>
          <button type="submit" class="sy-btn sy-btn-sm" data-testid="directive-create" [disabled]="directiveBusy()">Set</button>
        </form>
        @if (directiveError()) {
          <div role="alert" class="text-[var(--sy-red)]">{{ directiveError() }}</div>
        }
        <div class="flex flex-wrap items-center gap-2" data-testid="machine-role-row">
          <label class="flex items-center gap-1.5 text-[var(--sy-text-muted)]" for="machine-role-select">Role</label>
          <select
            id="machine-role-select"
            class="sy-field sy-field-sm"
            data-testid="machine-role"
            [value]="role()"
            [disabled]="roleBusy()"
            (change)="setRole($any($event.target).value)"
          >
            @for (r of roles; track r.id) {
              <option [value]="r.id" [selected]="r.id === role()">{{ r.label }}</option>
            }
          </select>
          <span class="text-[var(--sy-text-muted)] min-w-0 flex-1" data-testid="machine-role-hint">{{ roleHint() }}</span>
        </div>
        @if (roleError()) {
          <div role="alert" class="text-[var(--sy-red)]" data-testid="machine-role-error">{{ roleError() }}</div>
        }
        @if (worker().policy_refusing; as r) {
          <div class="rounded-md bg-[var(--sy-amber-soft)] px-2.5 py-1.5 text-[var(--sy-amber)]" role="status" data-testid="machine-policy-refusing">Policy refuses new work: {{ r.message }}</div>
        }
        <details class="rounded-md bg-white/[0.02] px-2.5 py-2" data-testid="machine-policy-section">
          <summary class="cursor-pointer text-[var(--sy-text)]">Policy: limits, quiet hours, allowed work</summary>
          <div class="pt-2">
            <sy-machine-policy-editor [worker]="worker()" />
          </div>
        </details>
        <div class="rounded-md bg-white/[0.02] px-2.5 py-2 space-y-2" data-testid="machine-workspace-roots">
          <div class="flex items-center justify-between gap-2">
            <span class="text-[var(--sy-text)] font-medium">Workspace roots</span>
            <span class="fs-10 text-[var(--sy-text-muted)]">Auto-mode sandbox boundary</span>
          </div>
          <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
            Override or add workspace directories on {{ worker().name }} (never $HOME, /, or a drive root). Auto mode allows edits, sibling worktrees, and safe commands inside the matching root.
          </p>
          @if (workspaceRoots().length > 0) {
            <div class="flex flex-wrap gap-1.5" data-testid="workspace-root-list">
              @for (root of workspaceRoots(); track root) {
                <span class="inline-flex items-center gap-1 rounded bg-[#22242b] px-2 py-0.5 font-mono-ide fs-10.5 text-[var(--sy-text)]" data-testid="workspace-root-chip">
                  <span>{{ root }}</span>
                  <button
                    type="button"
                    class="text-[var(--sy-text-muted)] hover:text-[var(--sy-red)] cursor-pointer leading-none"
                    [attr.aria-label]="'Remove workspace root ' + root"
                    data-testid="workspace-root-remove"
                    [disabled]="workspaceRootsBusy()"
                    (click)="removeWorkspaceRoot(root)"
                  >×</button>
                </span>
              }
            </div>
          }
          <form class="flex items-center gap-1.5" (submit)="$event.preventDefault(); addWorkspaceRoot()">
            <input
              type="text"
              class="sy-field sy-field-sm flex-1 font-mono-ide"
              data-testid="workspace-root-input"
              [placeholder]="workspaceRootPlaceholder()"
              [value]="workspaceRootDraft()"
              [disabled]="workspaceRootsBusy()"
              (input)="workspaceRootDraft.set($any($event.target).value); workspaceRootsError.set('')"
            />
            <button type="submit" class="sy-btn sy-btn-sm" data-testid="workspace-root-add" [disabled]="workspaceRootsBusy() || !workspaceRootDraft().trim()">
              {{ workspaceRootsBusy() ? 'Saving…' : 'Add' }}
            </button>
          </form>
          @if (workspaceRootsError()) {
            <div role="alert" class="fs-10.5 text-[var(--sy-red)]" data-testid="workspace-root-error">{{ workspaceRootsError() }}</div>
          }
          @if (detectedWorkspaceRoots().length > 0 || worker().facts?.workdir_root) {
            <div class="flex flex-wrap items-center gap-1.5 fs-10 text-[var(--sy-text-muted)]" data-testid="detected-workspace-roots">
              <span>Detected:</span>
              @if (worker().facts?.workdir_root; as wr) {
                <span class="rounded bg-white/[0.04] px-1.5 py-0.5 font-mono-ide text-[var(--sy-text-secondary)]" title="Managed Autopilot workdir root">{{ wr }}</span>
              }
              @for (d of detectedWorkspaceRoots(); track d.path) {
                <span class="rounded bg-white/[0.04] px-1.5 py-0.5 font-mono-ide text-[var(--sy-text-secondary)]">~/{{ d.path }}</span>
              }
            </div>
          }
        </div>
        <sy-holds-requests [workerId]="worker().id" />
        <sy-actions-timeline [workerId]="worker().id" [limit]="8" />
      </section>

      <!-- How the hub starts syred here, and the last attempt -->
      @if (worker().launch; as launch) {
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-1.5" data-testid="worker-launch">
          <div class="flex items-center justify-between gap-2">
            <div class="min-w-0">
              <span class="text-[var(--sy-text-muted)] mr-2">Started by the hub</span>
              <span class="font-mono-ide text-[var(--sy-text)] break-all">{{ launchLabel() }}</span>
            </div>
            @if (worker().status !== 'online') {
              @if (worker().launch_state === 'starting') {
                <span class="inline-flex items-center gap-1.5 fs-10.5 text-[var(--sy-text)] shrink-0" data-testid="worker-launch-starting">
                  <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin"></span>
                  Starting syred...
                </span>
              } @else {
                <button
                  type="button"
                  (click)="retryStart()"
                  class="sy-btn sy-btn-sm shrink-0"
                  [syTooltip]="launch === 'ssh' ? 'Install and start syred over ssh again' : 'Start syred on this machine again'"
                  data-testid="worker-launch-retry"
                >
                  <app-icon name="refresh" [size]="11" />
                  <span>{{ worker().launch_state === 'failed' ? 'Retry' : 'Start' }}</span>
                </button>
              }
            }
          </div>
          @if (windowsStart()) {
            <div class="fs-11 text-[var(--sy-text-muted)] break-words" data-testid="worker-windows-start">{{ windowsStart() }}</div>
          }
          @if (worker().status !== 'online' && worker().restart) {
            <div class="fs-11 text-[var(--sy-amber)] break-words" data-testid="worker-restart-state">{{ restartText() }}</div>
          }
          @if (worker().status !== 'online' && worker().launch_state === 'failed' && worker().launch_error) {
            <div role="alert" class="rounded-md bg-[var(--sy-red-soft)] px-2.5 py-1.5 fs-11 text-[var(--sy-red)] break-words" data-testid="worker-launch-error">
              {{ worker().launch_error }}
            </div>
          }
        </div>
      }

      <!-- Why syred is not running: asked on demand when the detail of an offline machine opens -->
      @if (worker().status !== 'online') {
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-1.5" data-testid="worker-daemon-status">
          <div class="flex items-center justify-between gap-2">
            <span class="text-[var(--sy-text-muted)]">Why syred is not running</span>
            <button
              type="button"
              (click)="loadDaemonStatus(worker().id, true)"
              class="sy-btn sy-btn-sm shrink-0"
              [disabled]="daemonStatusBusy()"
              syTooltip="Ask the machine again"
              data-testid="worker-daemon-status-ask"
            >
              <app-icon name="refresh" [size]="11" />
              <span>{{ daemonStatusBusy() ? 'Asking...' : 'Ask again' }}</span>
            </button>
          </div>
          @if (daemonStatus(); as ds) {
            <div
              class="break-words"
              [class.text-[var(--sy-red)]]="!!ds.report?.failure"
              [class.text-[var(--sy-text-muted)]]="!ds.report?.failure"
              data-testid="worker-daemon-summary"
            >{{ ds.summary }}</div>
            @if (ds.report?.failure?.log_tail?.length) {
              <div class="font-mono-ide fs-10.5 break-all text-[var(--sy-text-muted)]" data-testid="worker-daemon-log">
                @for (line of ds.report?.failure?.log_tail ?? []; track $index) {
                  <div>{{ line }}</div>
                }
              </div>
            }
          } @else if (daemonStatusError()) {
            <div class="text-[var(--sy-red)] break-words" data-testid="worker-daemon-error">{{ daemonStatusError() }}</div>
          } @else if (daemonStatusBusy()) {
            <div class="text-[var(--sy-text-muted)]">Asking the machine...</div>
          }
        </div>
      }

      <!-- syred version row -->
      <div
        class="flex items-center justify-between gap-2 rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11"
        data-testid="worker-version"
      >
        <div class="min-w-0">
          <span class="text-[var(--sy-text-muted)] mr-2">syred version</span>
          <span class="font-mono-ide text-[var(--sy-text)] break-all">{{ versionLabel() }}</span>
        </div>
        @if (versionMismatch()) {
          <span
            class="inline-flex items-center gap-1 rounded-full bg-[#d9a043]/15 px-2 py-0.5 fs-10.5 font-medium text-[#e6b566] shrink-0"
            [syTooltip]="mismatchText()"
            data-testid="worker-version-mismatch"
          >
            Differs from hub {{ fleet.controllerVersion() }}
          </span>
        }
      </div>

      <!-- Clock against the hub's (SYR-Q73K8) -->
      @if (worker().clock_skew_ms != null) {
        <div
          class="flex items-center justify-between gap-2 rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11"
          data-testid="worker-clock-skew"
        >
          <div class="min-w-0">
            <span class="text-[var(--sy-text-muted)] mr-2" syTooltip="This machine's clock against the hub's, measured from the messages syred sends">Clock</span>
            <span class="font-mono-ide text-[var(--sy-text)]">{{ clockSkewLabel() }}</span>
          </div>
          @if (worker().clock_skew_warn) {
            <span
              role="alert"
              class="inline-flex items-center gap-1 rounded-full bg-[#d9a043]/15 px-2 py-0.5 fs-10.5 font-medium text-[#e6b566] shrink-0"
              syTooltip="Liveness and transfer grants are corrected for it, but logs and other deadlines are not: fix this machine's time sync (NTP, or w32time on Windows)"
              data-testid="worker-clock-skew-warn"
            >
              Fix time sync
            </span>
          }
        </div>
      }

      <!-- Outbound spool: what syred keeps for the hub until it is applied -->
      @if (spoolLine(); as line) {
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-1.5" data-testid="worker-spool">
          <div class="min-w-0">
            <span class="text-[var(--sy-text-muted)] mr-2" syTooltip="syred keeps transcripts, task events, statuses, usage and vitals on disk until the hub applied them, so nothing is lost while the hub sleeps">Spool</span>
            <span class="font-mono-ide text-[var(--sy-text)] break-words">{{ line }}</span>
          </div>
          @if (worker().reconnecting_after_sleep) {
            <div class="text-[var(--sy-text)]" data-testid="worker-reconnecting">The hub just woke from sleep: reconnecting…</div>
          }
          @if (worker().spool?.full) {
            <div role="alert" class="rounded-md bg-[var(--sy-red-soft)] px-2.5 py-1.5 fs-11 text-[var(--sy-red)] break-words" data-testid="worker-spool-full">
              Spool full ({{ worker().spool?.full_reason }}): vitals and activity are no longer kept ({{ worker().spool?.dropped ?? 0 }} dropped). Transcripts, task events, statuses and questions still are.
            </div>
          }
        </div>
      }

      <!-- Live Telemetry Metrics -->
      @if (worker().metrics; as m) {
        <div class="rounded-lg bg-[var(--sy-surface-1)] p-3 space-y-2 fs-11.5">
          <div class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Live Telemetry</div>
          <div class="grid grid-cols-2 sm:grid-cols-4 gap-2 font-mono-ide fs-11">
            <div>
              <span class="text-[var(--sy-text-muted)] block fs-10">CPU</span>
              <span class="text-[var(--sy-text)]">{{ m.cpu_percent.toFixed(0) }}%</span>
            </div>
            <div>
              <span class="text-[var(--sy-text-muted)] block fs-10">Memory</span>
              <span class="text-[var(--sy-text)]">{{ formatMB(m.mem_used_mb) }} / {{ formatMB(m.mem_total_mb) }}</span>
            </div>
            @if (m.disk_total_gb) {
              <div>
                <span class="text-[var(--sy-text-muted)] block fs-10">Disk Free</span>
                <span class="text-[var(--sy-text)]">{{ m.disk_free_gb ?? 0 }} / {{ m.disk_total_gb }} GB</span>
              </div>
            }
            <div>
              <span class="text-[var(--sy-text-muted)] block fs-10">Load Avg</span>
              <span class="text-[var(--sy-text)]">{{ m.loadavg.toFixed(2) }}</span>
            </div>
            <div>
              <span class="text-[var(--sy-text-muted)] block fs-10">Open Ports</span>
              <span class="text-[var(--sy-text)]">{{ ports() === null ? '…' : ports()!.length }}</span>
            </div>
          </div>
        </div>
      }

      <!-- What uses the machine: agents vs other, per session, history (SYR-V2GGM) -->
      <sy-machine-resources [worker]="worker()" />

      @if (ports()?.length) {
        <div class="rounded-lg bg-[var(--sy-surface-1)] p-3 space-y-1.5 fs-11.5" data-testid="machine-ports">
          <div class="flex items-center justify-between gap-2">
            <span class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Listening ports</span>
            <span class="fs-10 text-[var(--sy-text-muted)]" [syTooltip]="'Listed on the machine when Details opens, then every 5 minutes'">{{ portsNote() }}</span>
          </div>
          <ul class="m-0 p-0 list-none flex flex-wrap gap-1.5 font-mono-ide">
            @for (p of ports()!; track p.port + (p.address ?? '')) {
              <li class="rounded bg-[var(--sy-raised)] px-1.5 py-0.5 text-[var(--sy-text)]">{{ p.port }}@if (p.process) {<span class="text-[var(--sy-text-muted)]"> {{ p.process }}</span>}</li>
            }
          </ul>
        </div>
      }

      <!-- How syred reaches the hub; only an outbound machine has a credential -->
      <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11" data-testid="worker-transport">
        <span class="text-[var(--sy-text-muted)] mr-2">Transport</span>
        <span class="font-mono-ide text-[var(--sy-text)]">{{ transport() }}</span>
        <div class="text-[var(--sy-text-muted)] mt-1">{{ transportHint() }}</div>
      </div>
      @if (transport() === 'outbound') {
        <app-machine-credential [worker]="worker()" />
      }

      <!-- Cached Machine Facts -->
      @if (worker().facts; as f) {
        <div class="rounded-lg bg-[var(--sy-surface-1)] p-3 space-y-2 fs-11.5">
          <div class="flex items-center justify-between">
            <span class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Machine Facts</span>
            <span class="font-mono-ide fs-10 text-[var(--sy-text-muted)]">{{ f.virtualization || worker().isolation }}</span>
          </div>
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-1.5 fs-11">
            @if (f.os_name || f.os_version) {
              <div class="truncate">
                <span class="text-[var(--sy-text-muted)]">OS: </span>
                <span class="text-[var(--sy-text)]">{{ osText(worker()) }}</span>
              </div>
            }
            @if (f.cpu_model || f.cpu_cores) {
              <div class="truncate">
                <span class="text-[var(--sy-text-muted)]">CPU: </span>
                <span class="text-[var(--sy-text)]">{{ f.cpu_cores }}c {{ f.cpu_model }}</span>
              </div>
            }
            @if (diskText(worker())) {
              <div>
                <span class="text-[var(--sy-text-muted)]">Disk: </span>
                <span class="font-mono-ide text-[var(--sy-text)]">{{ diskText(worker()) }}</span>
              </div>
            }
            @if (f.ram_total_mb) {
              <div>
                <span class="text-[var(--sy-text-muted)]">RAM / Swap: </span>
                <span class="font-mono-ide text-[var(--sy-text)]">{{ formatMB(f.ram_total_mb) }} / {{ formatMB(f.swap_total_mb) }}</span>
              </div>
            }
            @if (f.guardrail_mode) {
              <div class="truncate" data-testid="machine-guardrails" title="Agent work may use RAM down to the survival reserve; the newest session is shed if the machine drops below it.">
                <span class="text-[var(--sy-text-muted)]">Guardrails: </span>
                <span class="text-[var(--sy-text)]">{{ guardrailLabel(f.guardrail_mode) }}</span>
                <span class="text-[var(--sy-text-muted)]"> ({{ f.guardrail_mode_source }}, {{ f.guardrail_mechanism }}) · reserve </span>
                <span class="font-mono-ide text-[var(--sy-text)]">{{ formatMB(f.survival_reserve_mb || 0) }}</span>
              </div>
            }
          </div>
          @if (toolEntries().length > 0) {
            <div class="flex flex-wrap gap-1 pt-1">
              @for (entry of toolEntries(); track entry.name) {
                <span class="rounded bg-[#1e2027] px-1.5 py-0.5 fs-10 font-mono-ide text-[var(--sy-text-secondary)]">
                  {{ entry.name }}@if (entry.version) { <span class="text-[var(--sy-text-muted)]"> {{ entry.version }}</span> }
                </span>
              }
            </div>
          }
        </div>
      }

      <!-- Terminal Shell Default -->
      @if (availableShells().length > 0) {
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11.5 space-y-1.5" data-testid="machine-shell-section">
          <div class="flex items-center justify-between gap-3">
            <div>
              <label for="machine-default-shell" class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] block">
                Default Terminal Shell
              </label>
              <span class="fs-11 text-[var(--sy-text-muted)]">Used when opening a new terminal on this machine.</span>
            </div>
            <select
              id="machine-default-shell"
              data-testid="machine-default-shell"
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-2.5 py-1.5 fs-12 text-[var(--sy-text)] focus:outline-none focus-visible:bg-[var(--sy-focus-bg)] disabled:opacity-50"
              [disabled]="savingShell()"
              [value]="worker().default_shell || ''"
              (change)="onDefaultShellChange($any($event.target).value)"
            >
              <option value="" [selected]="!(worker().default_shell || '')">Automatic</option>
              @for (sh of availableShells(); track sh.id) {
                <option [value]="sh.id" [selected]="sh.id === (worker().default_shell || '')">{{ sh.label }}</option>
              }
            </select>
          </div>
          @if (hasGitBash()) {
            <div class="flex items-center justify-between gap-3 pt-2 border-t border-[var(--sy-border-subtle)]">
              <div>
                <label for="machine-agents-use-git-bash" class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] block">
                  Agents use Git Bash
                </label>
                <span class="fs-11 text-[var(--sy-text-muted)]">Point supported Windows agent CLIs (Claude, Grok) at Git Bash instead of PowerShell.</span>
              </div>
              <input
                id="machine-agents-use-git-bash"
                type="checkbox"
                data-testid="machine-agents-use-git-bash"
                class="h-4 w-4 rounded accent-[var(--sy-accent)] cursor-pointer disabled:opacity-50"
                [disabled]="savingGitBash()"
                [checked]="agentsUseGitBash()"
                (change)="onAgentsUseGitBashChange($any($event.target).checked)"
              />
            </div>
          }
          @if (shellError()) {
            <div role="alert" class="fs-11 text-[#fca5a5]">{{ shellError() }}</div>
          }
        </div>
      }

      <!-- Installed Agents -->
      <div class="space-y-1.5">
        <div class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Installed Agents</div>
        <div class="flex flex-wrap gap-1.5">
          @for (a of worker().agents; track a) {
            <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-surface-1)] px-2 py-1 fs-11 font-mono-ide text-[var(--sy-text)]">
              <app-icon [name]="a" [size]="11" />
              <span>{{ a }}</span>
            </span>
          }
        </div>
      </div>

      <!-- Inline "Are you sure?" Remove Confirmation -->
      @if (confirmRemove()) {
        <div class="rounded-lg bg-[#e05d5d]/10 p-3.5 space-y-3">
          <div class="space-y-1">
            <div class="fs-12.5 font-semibold text-[#f5b4b4]">
              Are you sure you want to remove "{{ worker().name }}"?
            </div>
            <p class="fs-11.5 text-[#e6b8b8]/85 leading-relaxed">
              This uninstalls its <code class="font-mono-ide">syred</code> daemon (its service, and the agent hooks unless another syred on the same account still uses them) and removes its saved spaces and repo links. Task history is preserved. The result appears in the audit log.
            </p>
          </div>
          @if (removeError()) {
            <div class="fs-11.5 text-[#fca5a5]">{{ removeError() }}</div>
          }
          <div class="flex items-center justify-end gap-2">
            <button
              type="button"
              (click)="confirmRemove.set(false)"
              [disabled]="removing()"
              class="sy-btn sy-btn-sm sy-btn-soft"
            >
              Cancel
            </button>
            <button
              type="button"
              (click)="confirmDeleteMachine()"
              [disabled]="removing()"
              class="rounded-md bg-[#c94a4a] hover:bg-[#d85555] disabled:opacity-50 px-3.5 py-1.5 fs-11.5 font-medium text-white transition cursor-pointer"
            >
              {{ removing() ? 'Removing...' : 'Yes, Remove Machine' }}
            </button>
          </div>
        </div>
      } @else {
        <!-- Footer Actions -->
        <div class="flex items-center justify-between gap-2 pt-2 border-t border-[var(--sy-border-subtle)]">
          <button
            type="button"
            (click)="confirmRemove.set(true)"
            class="sy-btn sy-btn-sm sy-btn-danger"
          >
            <app-icon name="trash" [size]="12" />
            <span>Remove Machine</span>
          </button>

          <div class="flex items-center gap-2">
            @if (worker().status === 'online') {
              <button
                type="button"
                data-testid="machine-terminal"
                class="sy-btn sy-btn-sm sy-btn-soft"
                syTooltip="Open a shell in the home folder on this machine"
                (click)="startTerminal.emit(worker())"
              >
                <app-icon name="shell" [size]="12" />
                <span>Terminal</span>
              </button>
              <button
                type="button"
                (click)="startChat.emit(worker())"
                class="sy-btn sy-btn-primary"
              >
                <app-icon name="orchestrator" [size]="12" />
                <span>New Chat</span>
              </button>
            } @else {
              <button
                type="button"
                (click)="close.emit()"
                class="sy-btn sy-btn-soft"
              >
                Close
              </button>
            }
          </div>
        </div>
      }
    </app-modal-dialog>
  `,
})
export class MachineDetailModalComponent {
  readonly worker = input.required<Worker>();
  readonly close = output<void>();
  readonly removed = output<string>();
  readonly startChat = output<Worker>();
  /** Terminal: a shell in the home folder on this machine, at once. */
  readonly startTerminal = output<Worker>();

  private readonly api = inject(ApiClientService);

  // --- role (SYR-FSQP8) ---------------------------------------------------------------
  readonly roles = MACHINE_ROLES;
  readonly role = computed(() => machineRole(this.worker()));
  readonly roleHint = computed(() => MACHINE_ROLES.find((r) => r.id === this.role())?.hint ?? '');
  readonly roleBusy = signal(false);
  readonly roleError = signal('');

  // --- per-machine workspace roots (SYR-QMZXW) ----------------------------------------
  readonly workspaceRoots = computed(() => this.worker().policy?.workspace_roots ?? []);
  readonly detectedWorkspaceRoots = computed(() => this.worker().facts?.workspace_roots ?? []);
  readonly workspaceRootPlaceholder = computed(() => {
    const os = this.worker().os;
    if (os === 'windows') return 'e.g. D:\\code or ~/src';
    if (os === 'darwin') return 'e.g. ~/Projects';
    return 'e.g. ~/src or /srv/code';
  });
  readonly workspaceRootDraft = signal('');
  readonly workspaceRootsBusy = signal(false);
  readonly workspaceRootsError = signal('');

  async addWorkspaceRoot(): Promise<void> {
    const raw = this.workspaceRootDraft().trim();
    const err = validateWorkspaceRoot(raw);
    if (err) {
      this.workspaceRootsError.set(err);
      return;
    }
    const existing = this.workspaceRoots();
    if (existing.includes(raw)) {
      this.workspaceRootDraft.set('');
      this.workspaceRootsError.set('');
      return;
    }
    await this.saveWorkspaceRoots([...existing, raw]);
    if (!this.workspaceRootsError()) {
      this.workspaceRootDraft.set('');
    }
  }

  async removeWorkspaceRoot(root: string): Promise<void> {
    const next = this.workspaceRoots().filter((r) => r !== root);
    await this.saveWorkspaceRoots(next);
  }

  private async saveWorkspaceRoots(roots: string[]): Promise<void> {
    this.workspaceRootsBusy.set(true);
    this.workspaceRootsError.set('');
    try {
      const { policy } = await this.api.getWorkerPolicy(this.worker().id);
      const next: MachinePolicy = { ...policy };
      if (roots.length > 0) {
        next.workspace_roots = roots;
      } else {
        delete next.workspace_roots;
      }
      await this.api.setWorkerPolicy(this.worker().id, next);
    } catch (e) {
      this.workspaceRootsError.set(e instanceof Error ? e.message : String(e));
    } finally {
      this.workspaceRootsBusy.set(false);
    }
  }

  /**
   * Sets the machine's role, keeping the rest of its policy but its allowed work: that
   * was chosen against the old role's defaults, so the new role's defaults apply.
   */
  async setRole(role: MachineRole): Promise<void> {
    if (role === this.role()) return;
    this.roleBusy.set(true);
    this.roleError.set('');
    try {
      const { policy } = await this.api.getWorkerPolicy(this.worker().id);
      const next: MachinePolicy = { ...policy, role: role === 'dedicated' ? undefined : role };
      if (!next.role) delete next.role;
      delete next.allowed_work;
      await this.api.setWorkerPolicy(this.worker().id, next);
    } catch (e) {
      this.roleError.set(e instanceof Error ? e.message : String(e));
    } finally {
      this.roleBusy.set(false);
    }
  }
  readonly fleet = inject(FleetStore);
  readonly control = inject(ControlStore);

  readonly confirmRemove = signal(false);
  readonly removing = signal(false);
  readonly removeError = signal('');
  readonly copiedId = signal(false);
  readonly copiedLink = signal(false);
  readonly savingShell = signal(false);
  readonly savingGitBash = signal(false);
  readonly shellError = signal('');
  readonly directiveKind = signal('machine.pause');
  readonly directiveSuspend = signal(false);
  readonly directiveMax = signal('1');
  readonly directiveGuardrails = signal('adaptive_strict');
  readonly guardrailLabel = guardrailLabel;
  readonly directiveUntil = signal('');
  readonly directiveReason = signal('');
  readonly directiveBusy = signal(false);
  readonly directiveError = signal('');
  readonly directiveRows = computed(() => [
    ...activeMachineDirectives(this.fleet.directives(), this.worker().id).map((d) => ({ id: d.id, text: directiveBadgeText(d) })),
    ...providerBadgesForWorker(this.fleet.directives(), this.worker()),
  ]);

  readonly availableShells = computed(() => this.worker().facts?.shells ?? []);
  readonly hasGitBash = computed(
    () => this.worker().os === 'windows' && this.availableShells().some((s) => s.id === 'git-bash'),
  );
  readonly agentsUseGitBash = computed(() => this.worker().agents_use_git_bash ?? true);

  /** Listening ports, asked of the machine when Details opens and every 5 minutes after (null until known). */
  readonly ports = signal<ListeningPort[] | null>(null);
  readonly portsFresh = signal(true);
  readonly portsNote = computed(() => (this.portsFresh() ? 'live' : 'last reported'));
  private portsFor = '';

  // --- why syred is not running (asked on demand, never polled) ------------------------
  readonly daemonStatus = signal<MachineDaemonStatus | null>(null);
  readonly daemonStatusBusy = signal(false);
  readonly daemonStatusError = signal('');
  private daemonStatusFor = '';

  async loadDaemonStatus(id: string, fresh = false): Promise<void> {
    this.daemonStatusBusy.set(true);
    this.daemonStatusError.set('');
    try {
      const res = await this.api.getWorkerDaemon(id, fresh);
      if (id !== this.worker().id) return;
      this.daemonStatus.set(res);
    } catch (err) {
      if (id !== this.worker().id) return;
      this.daemonStatus.set(null);
      this.daemonStatusError.set(err instanceof Error ? err.message : 'The hub could not say');
    } finally {
      this.daemonStatusBusy.set(false);
    }
  }

  constructor() {
    effect(() => {
      // An offline machine's detail asks once why its syred is not running.
      const w = this.worker();
      if (w.status === 'online') {
        this.daemonStatusFor = '';
        return;
      }
      if (w.id === this.daemonStatusFor) return;
      this.daemonStatusFor = w.id;
      untracked(() => {
        this.daemonStatus.set(null);
        void this.loadDaemonStatus(w.id);
      });
    });
    effect(() => {
      const w = this.worker();
      if (w.status !== 'online' || w.id === this.portsFor) return;
      this.portsFor = w.id;
      untracked(() => void this.loadPorts(w.id));
    });
    const timer = setInterval(() => {
      if (this.portsFor) void this.loadPorts(this.portsFor);
    }, 5 * 60_000);
    inject(DestroyRef).onDestroy(() => clearInterval(timer));
  }

  async createDirective(): Promise<void> {
    this.directiveError.set('');
    const kind = this.directiveKind();
    const params: DirectiveParams = {};
    if (kind === 'machine.pause') params.suspend_running = this.directiveSuspend();
    if (kind === 'machine.guardrails') params.guardrails = this.directiveGuardrails();
    if (kind === 'machine.throttle') {
      const n = Number(this.directiveMax());
      if (!Number.isFinite(n) || n < 0) {
        this.directiveError.set('Max concurrency must be 0 or more');
        return;
      }
      params.max_concurrency = Math.trunc(n);
    }
    let until: string | undefined;
    const local = this.directiveUntil().trim();
    if (local) {
      const t = new Date(local);
      if (Number.isNaN(t.getTime())) {
        this.directiveError.set('Until is not a valid time');
        return;
      }
      until = t.toISOString();
    }
    this.directiveBusy.set(true);
    try {
      const d = await this.api.createDirective({
        kind,
        target: this.worker().id,
        until,
        reason: this.directiveReason().trim() || undefined,
        params,
      });
      this.fleet.applyDirective(d);
      this.directiveReason.set('');
      this.directiveUntil.set('');
    } catch (err) {
      this.directiveError.set(err instanceof Error ? err.message : 'Could not set the directive');
    } finally {
      this.directiveBusy.set(false);
    }
  }

  async endDirective(id: string): Promise<void> {
    this.directiveError.set('');
    this.directiveBusy.set(true);
    try {
      const d = await this.api.endDirective(id);
      this.fleet.applyDirective(d);
    } catch (err) {
      this.directiveError.set(err instanceof Error ? err.message : 'Could not end the directive');
    } finally {
      this.directiveBusy.set(false);
    }
  }

  private async loadPorts(id: string): Promise<void> {
    try {
      const res = await this.api.getWorkerPorts(id);
      if (id !== this.worker().id) return;
      this.ports.set(res.ports ?? []);
      this.portsFresh.set(res.fresh);
    } catch {
      // Offline or unreachable: leave whatever we had.
    }
  }

  readonly activeSessionsCount = computed(() => {
    const wid = this.worker().id;
    return this.fleet
      .tasks()
      .filter((t) => t.worker_id === wid && (t.status === 'running' || t.status === 'waiting_input' || t.status === 'assigned' || t.status === 'suspended'))
      .length;
  });

  /** The reported version, or "unknown" when the worker sent none. */
  readonly versionLabel = computed(() => this.worker().version?.trim() || 'unknown');
  readonly spoolLine = computed(() => spoolSummary(this.worker(), Date.now()));
  readonly clockSkewLabel = computed(() => clockSkewText(this.worker().clock_skew_ms ?? 0));

  readonly versionMismatch = computed(() =>
    isVersionMismatch(this.fleet.controllerVersion(), this.worker().version),
  );

  readonly mismatchText = computed(
    () =>
      `syred version ${this.worker().version} differs from the hub version ${this.fleet.controllerVersion()}`,
  );

  readonly toolEntries = computed(() => {
    const tools = this.worker().facts?.tools;
    if (!tools) return [];
    return Object.entries(tools)
      .map(([name, version]) => ({ name, version }))
      .sort((a, b) => a.name.localeCompare(b.name))
      .slice(0, 14);
  });

  readonly lastSeenLabel = computed(() => {
    const raw = this.worker().last_seen_at;
    if (!raw) return '—';
    const d = new Date(raw);
    if (isNaN(d.getTime())) return raw;
    const secs = Math.max(0, Math.floor((Date.now() - d.getTime()) / 1000));
    if (secs < 10) return 'just now';
    if (secs < 60) return `${secs}s ago`;
    const mins = Math.floor(secs / 60);
    if (mins < 60) return `${mins}m ago`;
    return `${Math.floor(mins / 60)}h ago`;
  });

  readonly transport = computed(() => transportLabel(this.worker()));
  readonly transportHint = computed(() => transportHint(this.worker()));

  /** When a Windows machine's syred starts (S4U task, service or logon task). */
  readonly windowsStart = computed(() => windowsStartText(this.worker()));
  /** The hub's restart (or re-dial) state of this machine's syred. */
  readonly restartText = computed(() => offlineText(this.worker(), Date.now()));
  readonly launchLabel = computed(() => {
    const w = this.worker();
    return w.launch === 'ssh' ? `over ssh (${w.ssh_target || w.name})` : 'on the hub\'s machine';
  });

  readonly confirmingStop = signal(false);
  readonly stopGraceS = signal(10);

  openStopConfirm(): void {
    this.stopGraceS.set(10);
    this.confirmingStop.set(true);
  }

  confirmStopAll(): void {
    const grace = this.stopGraceS();
    this.confirmingStop.set(false);
    void this.control.workerBulk(this.worker().id, 'stop-all', grace);
  }

  retryStart(): void {
    void this.fleet.retryStart(this.worker().id);
  }

  readonly formatMB = formatMB;
  readonly osText = osText;
  readonly diskText = diskText;

  // --- operator labels (SYR-FJA2T) -----------------------------------------------------
  readonly labelBusy = signal(false);
  readonly labelError = signal('');

  async addLabel(label: string): Promise<void> {
    await this.labelOp(() => this.fleet.addLabel(this.worker().id, label));
  }

  async removeLabel(label: string): Promise<void> {
    await this.labelOp(() => this.fleet.removeLabel(this.worker().id, label));
  }

  private async labelOp(fn: () => Promise<void>): Promise<void> {
    this.labelBusy.set(true);
    this.labelError.set('');
    try {
      await fn();
    } catch (err) {
      this.labelError.set(err instanceof Error ? err.message : 'Could not change the label');
    } finally {
      this.labelBusy.set(false);
    }
  }

  async copyWorkerId(): Promise<void> {
    try {
      await navigator.clipboard.writeText(displayId(this.worker().sid) || this.worker().id); // as shown; lookups take any case
      this.copiedId.set(true);
      setTimeout(() => this.copiedId.set(false), 1600);
    } catch {
      // ignore
    }
  }

  async copyMachineLink(): Promise<void> {
    const sid = this.worker().sid;
    if (!sid) return;
    try {
      await navigator.clipboard.writeText(sidUrl(sid));
      this.copiedLink.set(true);
      setTimeout(() => this.copiedLink.set(false), 1600);
    } catch {
      // ignore
    }
  }

  async onDefaultShellChange(shellId: string): Promise<void> {
    const w = this.worker();
    this.savingShell.set(true);
    this.shellError.set('');
    try {
      const res = await this.api.setWorkerDefaultShell(w.id, shellId);
      if (res.worker) {
        this.fleet.upsertWorker(res.worker);
      }
    } catch (err) {
      this.shellError.set(err instanceof Error ? err.message : 'Failed to update default shell');
    } finally {
      this.savingShell.set(false);
    }
  }

  async onAgentsUseGitBashChange(enabled: boolean): Promise<void> {
    const w = this.worker();
    this.savingGitBash.set(true);
    this.shellError.set('');
    try {
      const res = await this.api.setWorkerAgentsUseGitBash(w.id, enabled);
      if (res.worker) {
        this.fleet.upsertWorker(res.worker);
      }
    } catch (err) {
      this.shellError.set(err instanceof Error ? err.message : 'Failed to update Git Bash setting');
    } finally {
      this.savingGitBash.set(false);
    }
  }

  async confirmDeleteMachine(): Promise<void> {
    const w = this.worker();
    this.removing.set(true);
    this.removeError.set('');
    try {
      await this.api.deleteWorker(w.id);
      this.fleet.removeWorker(w.id);
      this.removed.emit(w.id);
      this.close.emit();
    } catch (err) {
      this.removeError.set(err instanceof Error ? err.message : 'Failed to remove machine');
    } finally {
      this.removing.set(false);
    }
  }
}
