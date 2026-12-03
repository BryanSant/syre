import {
  ChangeDetectionStrategy,
  Component,
  OnDestroy,
  OnInit,
  computed,
  inject,
  input,
  output,
  signal,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  DiscoveredGuest,
  HostGuestDiscovery,
  LocalHostInfo,
  SSHBootstrapResult,
  SSHHost,
  SSHHostKey,
  SSH_STAGE_HOST_KEY_CONFIRMATION,
  Worker,
} from '../core/models/syre.models';
import { ApiClientService, GuestBootstrapEvent, SSHBootstrapEvent } from '../core/services/api-client.service';
import { FleetStore } from '../core/state/fleet.store';
import { SetupStore } from '../core/state/setup.store';
import { IconComponent } from '../shared/icon.component';
import { TooltipDirective } from '../shared/tooltip.directive';
import { ManualJoinComponent } from './manual-join.component';

/** Matches an ~/.ssh/config host to a registered machine (by name, host group or hostname). */
export function workerMatchesHost(w: Worker, host: SSHHost): boolean {
  const alias = host.alias.toLowerCase();
  // A machine the hub installed over ssh is exactly its target (aliases may share a HostName).
  if (w.ssh_target) return w.ssh_target.toLowerCase() === alias;
  return (
    w.name.toLowerCase() === alias ||
    w.host_group.toLowerCase() === alias ||
    (!!host.hostname && w.name.toLowerCase() === host.hostname.toLowerCase())
  );
}

function needsHostKeyConfirmation(r: SSHBootstrapResult): boolean {
  return (
    !r.ok &&
    (!!r.host_key_confirmation_required || r.stage === SSH_STAGE_HOST_KEY_CONFIRMATION) &&
    (r.host_keys?.length ?? 0) > 0
  );
}

/** What adding this machine will do, shown under its name. */
export function localHostSummary(local: LocalHostInfo): string {
  if (local.connected) return local.added ? 'syred is running · added' : 'syred is running — will attach';
  if (!local.syred_found) return `syred not found: ${local.fix || 'install syred next to syre or on PATH'}`;
  if (local.error) return local.error;
  if (local.launch_state === 'failed') return `Could not start syred: ${local.launch_error || 'unknown error'}`;
  return 'Will start syred (installed to start at login)';
}

function isAbort(err: unknown): boolean {
  return err instanceof DOMException && err.name === 'AbortError';
}

/**
 * Add a machine: this machine, hosts from ~/.ssh/config with one-click bootstrap, or a
 * one-time join code. The Machines dialog's add pane (SYR-FJA2T).
 */

@Component({
  selector: 'sy-add-machine-panel',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [TooltipDirective, FormsModule, IconComponent, ManualJoinComponent],
  template: `
    <div class="space-y-5">
      <div class="flex items-start justify-between gap-3">
        <div>
          <h3 class="fs-15 font-semibold text-[var(--sy-text)]" id="add-machine-title">
            {{ firstRun() ? 'Add your first machine' : 'Add a machine' }}
          </h3>
          <p class="fs-12 text-[var(--sy-text-muted)] mt-1 leading-relaxed">
            @if (firstRun()) {
              Agents run on machines you connect. Start with this one, add others over ssh, or close this to use
              Syre as a control plane only.
            } @else {
              A VPS, a Mac mini, a box at home: Syre reaches it over ssh, or it joins with a one-time code. Agents
              there keep running while your laptop sleeps.
            }
          </p>
        </div>
      </div>

      <div class="flex items-center gap-1 rounded-lg bg-[var(--sy-surface-well)] p-1 fs-12" role="tablist" aria-label="How to add the machine">
        <button
          type="button"
          role="tab"
          id="add-machine-tab-auto"
          [attr.aria-selected]="tab() === 'auto'"
          (click)="tab.set('auto')"
          class="flex-1 rounded-md px-3 py-1.5 transition cursor-pointer"
          [class]="tab() === 'auto'
            ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)] font-medium shadow-[var(--sy-shadow-raised)]'
            : 'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]'"
          data-testid="add-machine-tab-auto"
        >
          This machine &amp; ssh
        </button>
        <button
          type="button"
          role="tab"
          id="add-machine-tab-manual"
          [attr.aria-selected]="tab() === 'manual'"
          (click)="tab.set('manual')"
          class="flex-1 rounded-md px-3 py-1.5 transition cursor-pointer"
          [class]="tab() === 'manual'
            ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)] font-medium shadow-[var(--sy-shadow-raised)]'
            : 'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]'"
          data-testid="add-machine-tab-manual"
        >
          Manual
        </button>
      </div>

      @if (tab() === 'manual') {
        <div role="tabpanel" aria-labelledby="add-machine-tab-manual">
          <app-manual-join />
        </div>
      } @else {
      <!-- This machine (the hub's host) -->
      <div class="space-y-2" data-testid="local-host">
        <div class="fs-11 text-[var(--sy-text-muted)]">This machine</div>
        @if (setup.loading() && !local()) {
          <div class="rounded-lg bg-[var(--sy-surface-card)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">Looking for syred...</div>
        } @else if (local(); as lh) {
          <div class="flex items-center justify-between gap-3 rounded-lg px-2 py-1.5 hover:bg-[var(--sy-raised)] transition">
            <div class="flex items-center gap-2.5 min-w-0">
              <app-icon name="monitor" [size]="14" class="text-[var(--sy-text-muted)]" />
              <div class="min-w-0">
                <div class="fs-12.5 font-medium text-[var(--sy-text)] truncate">This machine ({{ lh.hostname }})</div>
                <div
                  class="fs-11.5 truncate"
                  [class.text-[var(--sy-text-muted)]]="lh.syred_found && !lh.error && lh.launch_state !== 'failed'"
                  [class.text-[var(--sy-red)]]="!lh.syred_found || !!lh.error || lh.launch_state === 'failed'"
                  [syTooltip]="localSummary()"
                  data-testid="local-host-state"
                >
                  {{ localSummary() }}
                </div>
              </div>
            </div>
            <div class="shrink-0">
              @if (localPhase() === 'online' || (lh.added && lh.connected)) {
                <span class="inline-flex items-center gap-1.5 px-2 py-1 fs-11 text-[var(--sy-green)]">
                  <app-icon name="check-circle" [size]="13" />
                  <span>Online</span>
                </span>
              } @else if (localPhase() === 'starting') {
                <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-3 py-1 fs-11 text-[var(--sy-text)]">
                  <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin"></span>
                  <span>Starting syred...</span>
                </span>
              } @else if (lh.syred_found || lh.connected) {
                <button
                  type="button"
                  [disabled]="localBusy() || (!lh.connected && !lh.worker_id)"
                  (click)="addLocal()"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="add-local"
                >
                  {{ lh.connected ? 'Attach' : localPhase() === 'failed' || lh.launch_state === 'failed' ? 'Retry' : 'Add' }}
                </button>
              }
            </div>
          </div>
        } @else if (setup.error()) {
          <div class="rounded-lg bg-[var(--sy-surface-card)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">Could not check this machine: {{ setup.error() }}</div>
        }
        @if (localMsg()) {
          <div class="rounded-lg bg-[var(--sy-green-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-green)]">{{ localMsg() }}</div>
        }
        @if (localError()) {
          <div role="alert" class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-red)] break-words">{{ localError() }}</div>
        }
        @if (localWSLDefault(); as wsl) {
          <div class="flex items-center justify-between gap-3 rounded-lg px-2 py-1.5 hover:bg-[var(--sy-raised)] transition" data-testid="local-wsl-default">
            <div class="flex items-center gap-2.5 min-w-0">
              <app-icon name="terminal" [size]="14" class="text-[var(--sy-text-muted)]" />
              <div class="min-w-0">
                <div class="fs-12.5 font-medium text-[var(--sy-text)] truncate">WSL · {{ wsl.distro }}</div>
                <div class="fs-11.5 text-[var(--sy-text-muted)] truncate">
                  {{ wsl.added ? (wsl.connected ? 'Default local WSL · online' : 'Default local WSL · added') : 'Default local WSL distro — proxied without SSH' }}
                </div>
              </div>
            </div>
            <div class="shrink-0">
              @if (wsl.added && wsl.worker_id) {
                <button type="button" (click)="inspectMachine.emit(wsl.worker_id)" class="sy-btn sy-btn-sm">
                  <app-icon name="check-circle" [size]="13" />
                  <span>{{ wsl.connected ? 'Online · Details' : 'Added · Details' }}</span>
                </button>
              } @else if (bootstrappingGuestKey() === guestKey('', 'wsl', wsl.distro)) {
                <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-3 py-1 fs-11 text-[var(--sy-text)]">
                  <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin"></span>
                  <span>{{ guestStageLabel() || 'Installing...' }}</span>
                </span>
              } @else {
                <button
                  type="button"
                  [disabled]="!!bootstrappingGuestKey()"
                  (click)="bootstrapGuest('', 'wsl', wsl.distro)"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="add-local-wsl"
                >
                  Add
                </button>
              }
            </div>
          </div>
        }
      </div>

      <!-- Discovered WSL distros, VMs & containers on connected hosts (Tier 2 on-demand) -->
      @if (guestsLoading() || visibleGuestHosts().length > 0) {
        <div class="space-y-2" data-testid="discovered-guests">
          <div class="flex items-center justify-between">
            <div class="fs-11 text-[var(--sy-text-muted)]">WSL, VMs &amp; containers</div>
            <button
              type="button"
              [disabled]="guestsLoading()"
              (click)="loadGuests(true)"
              class="fs-11 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] transition cursor-pointer"
            >
              {{ guestsLoading() ? 'Scanning...' : 'Refresh' }}
            </button>
          </div>
          @for (host of visibleGuestHosts(); track host.host_worker_id || host.host_name) {
            <div class="space-y-1 rounded-lg bg-[var(--sy-surface-card)] p-2">
              <div class="fs-11 font-medium text-[var(--sy-text-secondary)] px-1">{{ host.is_local ? 'This machine' : host.host_name }}</div>
              @for (g of hostVMs(host); track g.kind + ':' + g.target) {
                <div class="flex items-center justify-between gap-3 rounded-md px-2 py-1 hover:bg-[var(--sy-raised)] transition" data-testid="guest-vm-row">
                  <div class="min-w-0">
                    <div class="fs-12 font-medium text-[var(--sy-text)] truncate">
                      {{ g.label }}
                      <span class="ml-1 fs-10.5 text-[var(--sy-text-muted)] uppercase">{{ g.kind }}</span>
                    </div>
                    <div class="fs-11 text-[var(--sy-text-muted)] truncate">{{ g.is_default ? 'Default · ' : '' }}{{ g.state }}</div>
                  </div>
                  <div class="shrink-0">
                    @if (g.added && g.worker_id) {
                      <button type="button" (click)="inspectMachine.emit(g.worker_id)" class="sy-btn sy-btn-sm">
                        <app-icon name="check-circle" [size]="13" />
                        <span>Added · Details</span>
                      </button>
                    } @else if (bootstrappingGuestKey() === guestKey(host.host_worker_id || '', g.kind, g.target)) {
                      <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-2.5 py-1 fs-11 text-[var(--sy-text)]">
                        <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin"></span>
                        <span>{{ guestStageLabel() || 'Installing...' }}</span>
                      </span>
                    } @else {
                      <button
                        type="button"
                        [disabled]="!!bootstrappingGuestKey()"
                        (click)="bootstrapGuest(host.host_worker_id || '', g.kind, g.target)"
                        class="sy-btn sy-btn-sm sy-btn-soft"
                      >
                        Add
                      </button>
                    }
                  </div>
                </div>
              }
              @if (hostContainers(host).length > 0) {
                <div class="pt-1">
                  <button
                    type="button"
                    (click)="toggleContainers(host.host_worker_id || host.host_name)"
                    class="w-full flex items-center justify-between px-2 py-1 fs-11 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
                    data-testid="toggle-containers"
                  >
                    <span>Containers ({{ hostContainers(host).length }})</span>
                    <span>{{ containersExpanded(host.host_worker_id || host.host_name) ? 'Hide' : 'Show' }}</span>
                  </button>
                  @if (containersExpanded(host.host_worker_id || host.host_name)) {
                    <div class="space-y-1 pt-1">
                      <input
                        type="text"
                        [ngModel]="containerFilter()"
                        (ngModelChange)="containerFilter.set($event)"
                        placeholder="Filter containers..."
                        class="sy-field w-full fs-11.5"
                      />
                      @for (c of filteredContainers(host); track c.kind + ':' + c.target) {
                        <div class="flex items-center justify-between gap-3 rounded-md px-2 py-1 hover:bg-[var(--sy-raised)] transition" data-testid="guest-container-row">
                          <div class="min-w-0">
                            <div class="fs-12 text-[var(--sy-text)] truncate">
                              {{ c.label }}
                              @if (c.is_dev_container) {
                                <span class="ml-1 fs-10 text-[var(--sy-blue)]">devcontainer</span>
                              }
                            </div>
                            <div class="fs-11 text-[var(--sy-text-muted)]">{{ c.kind }} · {{ c.state }}</div>
                          </div>
                          <div class="shrink-0">
                            @if (c.added && c.worker_id) {
                              <button type="button" (click)="inspectMachine.emit(c.worker_id)" class="sy-btn sy-btn-sm">Added</button>
                            } @else if (bootstrappingGuestKey() === guestKey(host.host_worker_id || '', c.kind, c.target)) {
                              <span class="fs-11 text-[var(--sy-text-muted)]">{{ guestStageLabel() || 'Installing...' }}</span>
                            } @else {
                              <button
                                type="button"
                                [disabled]="!!bootstrappingGuestKey()"
                                (click)="bootstrapGuest(host.host_worker_id || '', c.kind, c.target)"
                                class="sy-btn sy-btn-sm sy-btn-soft"
                              >
                                Add
                              </button>
                            }
                          </div>
                        </div>
                      }
                    </div>
                  }
                </div>
              }
            </div>
          }
          @if (bootstrappingGuestKey() && guestStageDetail()) {
            <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2 flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
              <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin shrink-0"></span>
              <span class="font-medium text-[var(--sy-text)]">{{ guestStageLabel() }}:</span>
              <span class="truncate">{{ guestStageDetail() }}</span>
            </div>
          }
          @if (guestStatusMsg()) {
            <div class="rounded-lg bg-[var(--sy-green-soft)] px-3 py-2 fs-11.5 text-[var(--sy-green)]">{{ guestStatusMsg() }}</div>
          }
          @if (guestErrorMsg()) {
            <div role="alert" class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2 fs-11.5 text-[var(--sy-red)] break-words">{{ guestErrorMsg() }}</div>
          }
        </div>
      }

      <!-- From your ssh config -->
      <div class="space-y-2">
        <div class="fs-11 text-[var(--sy-text-muted)]">From your ssh config</div>

        @if (sshHostsLoading()) {
          <div class="py-6 text-center fs-12 text-[var(--sy-text-muted)]">Reading ~/.ssh/config...</div>
        } @else if (sshHosts().length === 0) {
          <div class="rounded-lg bg-[var(--sy-surface-card)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
            No hosts found in <code class="font-mono-ide text-[var(--sy-text-secondary)]">~/.ssh/config</code>. Enter an SSH target below or use the manual command.
          </div>
        } @else {
          <div class="max-h-[290px] overflow-y-auto -mx-1 px-1 space-y-1">
            @for (host of sshHosts(); track host.alias) {
              <div class="flex items-center justify-between gap-3 rounded-lg px-2 py-1.5 hover:bg-[var(--sy-raised)] transition">
                <div class="flex items-center gap-2.5 min-w-0">
                  <app-icon name="server" [size]="14" class="text-[var(--sy-text-muted)]" />
                  <span class="fs-12.5 font-medium text-[var(--sy-text)] shrink-0">{{ host.alias }}</span>
                  <span class="fs-12 text-[var(--sy-text-muted)] truncate">{{ host.display }}</span>
                </div>

                <div class="shrink-0">
                  @if (host.added) {
                    <button
                      type="button"
                      (click)="inspectSSHHostMachine(host)"
                      class="sy-btn sy-btn-sm"
                      syTooltip="View machine details or remove"
                    >
                      <app-icon name="check-circle" [size]="13" />
                      <span>Added · Details</span>
                    </button>
                  } @else if (bootstrappingTarget() === host.alias) {
                    <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-3 py-1 fs-11 text-[var(--sy-text)]">
                      <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin"></span>
                      <span>{{ sshStageLabel() || 'Connecting...' }}</span>
                    </span>
                  } @else {
                    <button
                      type="button"
                      [disabled]="!!bootstrappingTarget()"
                      (click)="bootstrapSSHHost(host.alias)"
                      class="sy-btn sy-btn-sm sy-btn-soft"
                    >
                      Add
                    </button>
                  }
                </div>
              </div>
            }
          </div>
        }
      </div>

      <!-- Or type how ssh reaches it -->
      <div class="pt-1 space-y-1.5">
        <div class="fs-11 text-[var(--sy-text-muted)]">Or type how ssh reaches it</div>
        <form (ngSubmit)="bootstrapCustomSSH()" class="flex items-center gap-2">
          <input
            type="text"
            name="customSshTarget"
            [ngModel]="customSshTarget()"
            (ngModelChange)="customSshTarget.set($event)"
            placeholder="user@host"
            autocomplete="off"
            spellcheck="false"
            class="sy-field flex-1 fs-12.5"
          />
          <button
            type="submit"
            [disabled]="!customSshTarget().trim() || !!bootstrappingTarget()"
            class="sy-btn sy-btn-soft shrink-0"
          >
            {{ bootstrappingTarget() && bootstrappingTarget() === customSshTarget().trim() ? 'Adding...' : 'Add' }}
          </button>
        </form>
      </div>

      @if (bootstrappingTarget() && sshStageDetail()) {
        <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
          <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin shrink-0"></span>
          <span class="font-medium text-[var(--sy-text)]">{{ sshStageLabel() }}:</span>
          <span class="truncate">{{ sshStageDetail() }}</span>
        </div>
      }
      @if (sshStatusMsg()) {
        <div class="rounded-lg bg-[var(--sy-green-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-green)]">
          {{ sshStatusMsg() }}
        </div>
      }
      @if (hostKeyPrompt(); as prompt) {
        <div
          role="alertdialog"
          aria-labelledby="sy-hostkey-title"
          aria-describedby="sy-hostkey-desc"
          class="rounded-lg bg-[var(--sy-amber-soft)] px-3 py-3 space-y-2.5 fs-11.5 text-[var(--sy-text-secondary)]"
        >
          <div id="sy-hostkey-title" class="fs-12.5 font-semibold text-[var(--sy-amber)]">
            Verify the host key for {{ prompt.target }}
          </div>
          <p id="sy-hostkey-desc" class="leading-relaxed">
            Syre has never connected to this machine. Before trusting it, check that a fingerprint
            below matches the one on the machine itself (for example
            <code class="font-mono-ide text-[var(--sy-text)]">ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub</code>).
            If it does not match, do not continue.
          </p>
          <ul class="space-y-1.5">
            @for (key of prompt.keys; track key.fingerprint) {
              <li class="flex items-center justify-between gap-2 rounded-md bg-[var(--sy-surface-well)] px-3 py-1.5">
                <div class="min-w-0">
                  <div class="fs-10.5 text-[var(--sy-text-muted)]">{{ key.type }}</div>
                  <code class="font-mono-ide fs-11 text-[var(--sy-text)] break-all">{{ key.fingerprint }}</code>
                </div>
                <button
                  type="button"
                  (click)="confirmHostKey(key)"
                  [attr.aria-label]="'Fingerprint matches; trust ' + key.type + ' key and continue'"
                  class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
                >
                  It matches, trust it
                </button>
              </li>
            }
          </ul>
          <div class="flex justify-end">
            <button type="button" (click)="hostKeyPrompt.set(null)" class="rounded-md px-2.5 py-1 fs-11 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] cursor-pointer">
              Cancel
            </button>
          </div>
        </div>
      }
      @if (sshErrorMsg()) {
        @if (hostKeyChanged()) {
          <div role="alert" class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2.5 fs-12 text-[var(--sy-red)] break-words space-y-1">
            <div class="fs-13 font-semibold text-[var(--sy-red)]">Host key changed: possible man-in-the-middle</div>
            <div>{{ sshErrorMsg() }}</div>
          </div>
        } @else {
          <div role="alert" class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-red)] break-words">
            {{ sshErrorMsg() }}
          </div>
        }
      }

      <div class="flex items-center gap-3 pt-1 fs-11">
        <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)] cursor-pointer">
          <input type="checkbox" [ngModel]="sandbox()" (ngModelChange)="sandbox.set($event)" class="accent-[var(--sy-blue)]" />
          <span>Opt-in sandboxed mode</span>
        </label>
        <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)] cursor-pointer">
          <input type="checkbox" [ngModel]="enableMock()" (ngModelChange)="enableMock.set($event)" class="accent-[var(--sy-blue)]" />
          <span>Include mock driver</span>
        </label>
      </div>
      }
    </div>
  `,
})
export class AddMachinePanelComponent implements OnInit, OnDestroy {
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  readonly setup = inject(SetupStore);

  /** Opened automatically on a hub's first run. */
  readonly firstRun = input(false);
  /** User asked to see an already-added machine. */
  readonly inspectMachine = output<string>();

  readonly sshHosts = signal<SSHHost[]>([]);
  readonly sshHostsLoading = signal(false);
  readonly customSshTarget = signal('');
  readonly bootstrappingTarget = signal('');
  readonly sshStageLabel = signal('');
  readonly sshStageDetail = signal('');
  readonly sshStatusMsg = signal('');
  readonly sshErrorMsg = signal('');
  /** Which way to add: this machine and ssh hosts, or a manual join code. */
  readonly tab = signal<'auto' | 'manual'>('auto');
  readonly sandbox = signal(false);
  readonly enableMock = signal(false);
  /** Unknown host key awaiting the operator's fingerprint confirmation. */
  readonly hostKeyPrompt = signal<{ target: string; keys: SSHHostKey[] } | null>(null);
  /** The hub refuses changed host keys outright; flag that error prominently. */
  readonly hostKeyChanged = computed(() => /host key .* has changed/i.test(this.sshErrorMsg()));

  readonly local = this.setup.local;
  readonly localWSLDefault = this.setup.localWSLDefault;
  readonly guestHosts = signal<HostGuestDiscovery[]>([]);
  readonly guestsLoading = signal(false);
  readonly bootstrappingGuestKey = signal('');
  readonly guestStageLabel = signal('');
  readonly guestStageDetail = signal('');
  readonly guestStatusMsg = signal('');
  readonly guestErrorMsg = signal('');
  readonly expandedContainers = signal<Record<string, boolean>>({});
  readonly containerFilter = signal('');
  readonly visibleGuestHosts = computed(() =>
    this.guestHosts().filter((h) => this.hostVMs(h).length > 0 || this.hostContainers(h).length > 0),
  );
  readonly localSummary = computed(() => {
    const lh = this.local();
    return lh ? localHostSummary(lh) : '';
  });
  /** The local machine being added (by worker id), followed until it is online. */
  readonly localAddId = signal('');
  readonly localBusy = signal(false);
  readonly localMsg = signal('');
  readonly localError = signal('');
  readonly localPhase = computed<'idle' | 'starting' | 'online' | 'failed'>(() => {
    const id = this.localAddId();
    if (!id) return 'idle';
    const w = this.fleet.workersById()[id];
    if (w?.status === 'online') return 'online';
    if (w?.launch_state === 'failed') return 'failed';
    return 'starting';
  });

  /** Aborts an in-flight bootstrap stream when the panel goes away. */
  private bootstrapAbort: AbortController | null = null;
  private readonly timers = new Set<ReturnType<typeof setTimeout>>();
  private destroyed = false;

  async ngOnInit(): Promise<void> {
    void this.setup.load();
    void this.loadGuests(false);
    this.sshHostsLoading.set(true);
    try {
      const res = await this.api.listSSHHosts();
      this.sshHosts.set(res.hosts ?? []);
    } catch {
      this.sshHosts.set([]);
    } finally {
      this.sshHostsLoading.set(false);
    }
  }

  ngOnDestroy(): void {
    this.destroyed = true;
    this.bootstrapAbort?.abort();
    for (const t of this.timers) clearTimeout(t);
  }

  /** Adds this machine: attaches its running syred, or has the hub start one. */
  async addLocal(): Promise<void> {
    if (this.localBusy()) return;
    this.localBusy.set(true);
    this.localMsg.set('');
    this.localError.set('');
    try {
      const res = await this.api.addLocalWorker();
      this.setup.markCompleted();
      this.localAddId.set(res.worker_id);
      await this.fleet.refresh();
      if (res.state === 'connected') {
        this.localMsg.set(`Attached the syred running on ${this.local()?.hostname ?? 'this machine'}.`);
      }
      this.watchLocal();
    } catch (err) {
      this.localError.set(err instanceof Error ? err.message : 'Could not add this machine');
    } finally {
      this.localBusy.set(false);
    }
  }

  /** Follows a starting local daemon; the socket usually reports first, this is a fallback. */
  private watchLocal(): void {
    if (this.destroyed) return;
    const phase = this.localPhase();
    if (phase === 'online' || phase === 'failed') {
      void this.setup.load();
      return;
    }
    this.later(() => {
      void this.fleet.refresh().then(() => this.watchLocal());
    }, 2000);
  }

  inspectSSHHostMachine(host: SSHHost): void {
    const match = this.fleet.workers().find((w) => workerMatchesHost(w, host));
    if (match) {
      this.inspectMachine.emit(match.id);
    }
  }

  async bootstrapSSHHost(target: string, acceptHostKey?: string): Promise<void> {
    const clean = target.trim();
    if (!clean || this.bootstrappingTarget()) return;
    this.hostKeyPrompt.set(null);
    this.bootstrappingTarget.set(clean);
    this.sshStageLabel.set('Connecting');
    this.sshStageDetail.set(`Reaching ${clean} over SSH...`);
    this.sshStatusMsg.set('');
    this.sshErrorMsg.set('');
    const abort = new AbortController();
    this.bootstrapAbort = abort;
    try {
      const result = await this.api.bootstrapSSH(
        {
          target: clean,
          sandbox: this.sandbox(),
          enable_mock: this.enableMock(),
          accept_host_key: acceptHostKey || undefined,
        },
        { signal: abort.signal, onEvent: (ev) => this.onBootstrapEvent(ev) },
      );
      if (needsHostKeyConfirmation(result)) {
        this.hostKeyPrompt.set({ target: clean, keys: result.host_keys ?? [] });
        return;
      }
      if (!result.ok) {
        this.sshErrorMsg.set(result.error || `Failed to add ${clean}`);
        return;
      }
      this.setup.markCompleted();
      this.sshStatusMsg.set(result.message || `syred ready on ${clean}.`);
      this.sshHosts.update((list) =>
        list.map((h) => (h.alias === clean || h.display === clean ? { ...h, added: true } : h)),
      );
      this.later(() => void this.fleet.refresh(), 1200);
    } catch (err) {
      if (isAbort(err)) return;
      this.sshErrorMsg.set(err instanceof Error ? err.message : `SSH bootstrap failed for ${clean}`);
    } finally {
      if (this.bootstrapAbort === abort) this.bootstrapAbort = null;
      this.bootstrappingTarget.set('');
      this.sshStageLabel.set('');
      this.sshStageDetail.set('');
    }
  }

  /** Operator confirmed a fingerprint: retry the same bootstrap trusting that key. */
  async confirmHostKey(key: SSHHostKey): Promise<void> {
    const prompt = this.hostKeyPrompt();
    if (!prompt) return;
    await this.bootstrapSSHHost(prompt.target, key.fingerprint);
  }

  /** Handles one streamed bootstrap frame. Extend here for new interactive steps. */
  private onBootstrapEvent(ev: SSHBootstrapEvent): void {
    switch (ev.type) {
      case 'stage': {
        const stage = ev as { label?: string; detail?: string };
        this.sshStageLabel.set(stage.label || 'Working');
        this.sshStageDetail.set(stage.detail || '');
        break;
      }
      default:
        // 'done' is consumed by ApiClientService; unknown frames are ignored for now.
        break;
    }
  }

  async bootstrapCustomSSH(): Promise<void> {
    const target = this.customSshTarget().trim();
    if (!target) return;
    await this.bootstrapSSHHost(target);
    if (!this.sshErrorMsg() && !this.hostKeyPrompt()) {
      this.customSshTarget.set('');
    }
  }

  guestKey(hostId: string, kind: string, target: string): string {
    return `${hostId}:${kind}:${target}`;
  }

  hostVMs(host: HostGuestDiscovery): DiscoveredGuest[] {
    const localWSL = this.localWSLDefault()?.distro.toLowerCase() ?? '';
    return (host.guests ?? []).filter((g) => {
      if (g.is_container) return false;
      // Avoid duplicating the local default WSL distro already shown under "This machine".
      if (host.is_local && g.kind === 'wsl' && localWSL && g.target.toLowerCase() === localWSL) {
        return false;
      }
      return true;
    });
  }

  hostContainers(host: HostGuestDiscovery): DiscoveredGuest[] {
    return (host.guests ?? []).filter((g) => !!g.is_container);
  }

  filteredContainers(host: HostGuestDiscovery): DiscoveredGuest[] {
    const q = this.containerFilter().trim().toLowerCase();
    const list = this.hostContainers(host);
    if (!q) return list;
    return list.filter((c) => c.label.toLowerCase().includes(q) || c.target.toLowerCase().includes(q));
  }

  toggleContainers(hostKey: string): void {
    this.expandedContainers.update((m) => ({ ...m, [hostKey]: !m[hostKey] }));
  }

  containersExpanded(hostKey: string): boolean {
    return !!this.expandedContainers()[hostKey];
  }

  async loadGuests(refresh: boolean): Promise<void> {
    this.guestsLoading.set(true);
    try {
      const res = await this.api.discoverGuests({ refresh });
      this.guestHosts.set(res.hosts ?? []);
    } catch {
      this.guestHosts.set([]);
    } finally {
      this.guestsLoading.set(false);
    }
  }

  async bootstrapGuest(hostWorkerId: string, kind: string, target: string): Promise<void> {
    const key = this.guestKey(hostWorkerId, kind, target);
    if (this.bootstrappingGuestKey()) return;
    this.bootstrappingGuestKey.set(key);
    this.guestStageLabel.set('Probing guest');
    this.guestStageDetail.set(`Preparing ${target}...`);
    this.guestStatusMsg.set('');
    this.guestErrorMsg.set('');
    const abort = new AbortController();
    this.bootstrapAbort = abort;
    try {
      const result = await this.api.bootstrapGuest(
        {
          host_worker_id: hostWorkerId || undefined,
          kind,
          target,
          sandbox: this.sandbox(),
          enable_mock: this.enableMock(),
        },
        {
          signal: abort.signal,
          onEvent: (ev: GuestBootstrapEvent) => {
            if (ev.type === 'stage') {
              const st = ev as { label?: string; detail?: string };
              this.guestStageLabel.set(st.label || 'Working');
              this.guestStageDetail.set(st.detail || '');
            }
          },
        },
      );
      if (!result.ok) {
        this.guestErrorMsg.set(result.error || `Failed to add ${target}`);
        return;
      }
      this.setup.markCompleted();
      this.guestStatusMsg.set(`syred ready on ${result.name || target}.`);
      await Promise.all([this.setup.load(), this.loadGuests(true), this.fleet.refresh()]);
    } catch (err) {
      if (isAbort(err)) return;
      this.guestErrorMsg.set(err instanceof Error ? err.message : `Guest bootstrap failed for ${target}`);
    } finally {
      if (this.bootstrapAbort === abort) this.bootstrapAbort = null;
      this.bootstrappingGuestKey.set('');
      this.guestStageLabel.set('');
      this.guestStageDetail.set('');
    }
  }

  private later(fn: () => void, ms: number): void {
    const t = setTimeout(() => {
      this.timers.delete(t);
      fn();
    }, ms);
    this.timers.add(t);
  }
}
