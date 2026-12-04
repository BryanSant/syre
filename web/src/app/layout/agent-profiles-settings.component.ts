import { Component, OnInit, computed, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { AgentProfile, AgentSetupMode } from '../core/models/agent-profile.models';
import { AgentProfilesStore } from '../core/state/agent-profiles.store';

@Component({
  selector: 'sy-agent-profiles-settings',
  standalone: true,
  imports: [FormsModule],
  template: `
    <div id="settings-agent-profiles" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4" data-testid="settings-agent-profiles">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Isolated Agent Profiles
          </div>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
            Write directives, tag-filtered skills, managed MCP servers, and provider plugins once. Syre compiles them into each CLI's native layout in <code>managed</code>, <code>layered</code>, or <code>host_specific</code> mode.
          </p>
        </div>
        <button type="button" class="sy-btn sy-btn-secondary fs-11.5" (click)="openNew()">
          {{ editing() ? 'Close Editor' : '+ New Profile' }}
        </button>
      </div>

      @if (errorMsg()) {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-danger-bg)] text-[var(--sy-danger)] px-3 py-2 fs-12">
          {{ errorMsg() }}
        </div>
      }

      <!-- Global Default Setup Mode & Profile -->
      <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 flex flex-wrap items-end gap-3">
        <label class="space-y-1 flex-1 min-w-[160px]">
          <span class="fs-11 text-[var(--sy-text-muted)]">Global Default Mode</span>
          <select class="sy-input w-full" [ngModel]="globalMode()" (ngModelChange)="globalMode.set($event)" name="ap_global_mode">
            <option value="managed">managed (hermetic fleet default)</option>
            <option value="layered">layered (host config allowlist + Syre overlay)</option>
            <option value="host_specific">host_specific (native host dotfiles)</option>
          </select>
        </label>
        <label class="space-y-1 flex-1 min-w-[180px]">
          <span class="fs-11 text-[var(--sy-text-muted)]">Global Default Profile</span>
          <select class="sy-input w-full" [ngModel]="globalProfileId()" (ngModelChange)="globalProfileId.set($event)" name="ap_global_profile">
            <option value="">None</option>
            @for (p of store.profiles(); track p.id) {
              <option [value]="p.id">{{ p.name }}</option>
            }
          </select>
        </label>
        <button type="button" class="sy-btn sy-btn-primary fs-11.5" [disabled]="busy()" (click)="saveGlobalDefault()">
          Save Default
        </button>
      </div>

      @if (editing()) {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="fs-12 font-medium text-[var(--sy-text)]">
            {{ editingId() ? 'Edit Agent Profile' : 'Create Agent Profile' }}
          </div>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">Profile Name</span>
            <input class="sy-input w-full" type="text" placeholder="e.g. Default Fleet Setup" [ngModel]="formName()" (ngModelChange)="formName.set($event)" name="ap_name" />
          </label>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">Global Directives (compiled to CLAUDE.md / AGENTS.md / CLI flags)</span>
            <textarea class="sy-input w-full font-mono fs-11.5" rows="4" placeholder="# Fleet coding guidelines..." [ngModel]="formDirectives()" (ngModelChange)="formDirectives.set($event)" name="ap_directives"></textarea>
          </label>
          <div class="grid grid-cols-1 md:grid-cols-2 gap-2">
            <label class="block space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Skills JSON (array of name, tags, skill_md)</span>
              <textarea class="sy-input w-full font-mono fs-11" rows="4" [ngModel]="formSkillsJson()" (ngModelChange)="formSkillsJson.set($event)" name="ap_skills"></textarea>
            </label>
            <label class="block space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">MCP Servers JSON (map of server name to command/args/url)</span>
              <textarea class="sy-input w-full font-mono fs-11" rows="4" [ngModel]="formMcpJson()" (ngModelChange)="formMcpJson.set($event)" name="ap_mcp"></textarea>
            </label>
          </div>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">Provider-Keyed Plugins JSON (map of provider id to plugin list)</span>
            <textarea class="sy-input w-full font-mono fs-11" rows="2" [ngModel]="formPluginsJson()" (ngModelChange)="formPluginsJson.set($event)" name="ap_plugins"></textarea>
          </label>
          <div class="flex justify-end gap-2">
            <button type="button" class="sy-btn sy-btn-secondary fs-12" (click)="editing.set(false)">Cancel</button>
            <button type="button" class="sy-btn sy-btn-primary fs-12" [disabled]="busy()" (click)="saveProfile()">
              {{ busy() ? 'Saving…' : 'Save Profile' }}
            </button>
          </div>
        </div>
      }

      @if (store.profiles().length === 0) {
        <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
          No canonical Agent Profiles defined yet.
        </p>
      } @else {
        <div class="divide-y divide-[var(--sy-hairline)] rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)]">
          @for (p of store.profiles(); track p.id) {
            <div class="flex flex-wrap items-center justify-between gap-2 px-3 py-2.5">
              <div class="min-w-0">
                <div class="flex items-center gap-2">
                  <span class="fs-12.5 font-medium text-[var(--sy-text)]">{{ p.name }}</span>
                  <span class="px-1.5 py-0.5 rounded bg-[var(--sy-surface-well)] font-mono fs-10 text-[var(--sy-text-muted)]">{{ p.content_hash.slice(0, 8) }}</span>
                </div>
                <div class="fs-11 text-[var(--sy-text-muted)] mt-0.5">
                  {{ p.skills.length }} skills · {{ mcpCount(p) }} MCP servers
                </div>
              </div>
              <div class="flex items-center gap-1.5">
                <button type="button" class="sy-btn sy-btn-secondary fs-11" (click)="editProfile(p)">Edit</button>
                <button type="button" class="sy-btn sy-btn-secondary fs-11 text-[var(--sy-danger)]" (click)="deleteProfile(p)">Delete</button>
              </div>
            </div>
          }
        </div>
      }
    </div>
  `,
})
export class AgentProfilesSettingsComponent implements OnInit {
  readonly store = inject(AgentProfilesStore);

  readonly editing = signal(false);
  readonly editingId = signal<string | null>(null);
  readonly busy = signal(false);
  readonly errorMsg = signal<string | null>(null);

  readonly globalMode = signal<AgentSetupMode>('managed');
  readonly globalProfileId = signal('');

  readonly formName = signal('');
  readonly formDirectives = signal('');
  readonly formSkillsJson = signal('[]');
  readonly formMcpJson = signal('{}');
  readonly formPluginsJson = signal('{}');

  readonly globalBinding = computed(() =>
    this.store.bindings().find((b) => b.scope_type === 'global' && b.scope_id === 'default')
  );

  async ngOnInit(): Promise<void> {
    await this.store.refresh();
    const gb = this.globalBinding();
    if (gb?.setup_mode) this.globalMode.set(gb.setup_mode);
    if (gb?.profile_id) this.globalProfileId.set(gb.profile_id);
  }

  openNew(): void {
    this.errorMsg.set(null);
    if (this.editing()) {
      this.editing.set(false);
      return;
    }
    this.editingId.set(null);
    this.formName.set('');
    this.formDirectives.set('');
    this.formSkillsJson.set('[]');
    this.formMcpJson.set('{}');
    this.formPluginsJson.set('{}');
    this.editing.set(true);
  }

  editProfile(p: AgentProfile): void {
    this.errorMsg.set(null);
    this.editingId.set(p.id);
    this.formName.set(p.name);
    this.formDirectives.set(p.directives_md ?? '');
    this.formSkillsJson.set(JSON.stringify(p.skills ?? [], null, 2));
    this.formMcpJson.set(JSON.stringify(p.mcp_servers ?? {}, null, 2));
    this.formPluginsJson.set(JSON.stringify(p.plugins ?? {}, null, 2));
    this.editing.set(true);
  }

  async saveProfile(): Promise<void> {
    this.errorMsg.set(null);
    const name = this.formName().trim();
    if (!name) {
      this.errorMsg.set('Profile name is required.');
      return;
    }
    let skills: AgentProfile['skills'];
    let mcpServers: AgentProfile['mcp_servers'];
    let plugins: AgentProfile['plugins'];
    try {
      skills = JSON.parse(this.formSkillsJson() || '[]');
      mcpServers = JSON.parse(this.formMcpJson() || '{}');
      plugins = JSON.parse(this.formPluginsJson() || '{}');
    } catch (err) {
      this.errorMsg.set('Invalid JSON in skills, MCP servers, or plugins: ' + (err instanceof Error ? err.message : String(err)));
      return;
    }

    this.busy.set(true);
    try {
      const payload = {
        name,
        directives_md: this.formDirectives(),
        skills,
        mcp_servers: mcpServers,
        plugins,
      };
      const id = this.editingId();
      if (id) {
        await this.store.update(id, payload);
      } else {
        await this.store.create(payload);
      }
      this.editing.set(false);
    } catch (err) {
      this.errorMsg.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.busy.set(false);
    }
  }

  async saveGlobalDefault(): Promise<void> {
    this.errorMsg.set(null);
    this.busy.set(true);
    try {
      await this.store.upsertBinding({
        scope_type: 'global',
        scope_id: 'default',
        setup_mode: this.globalMode(),
        profile_id: this.globalProfileId() || undefined,
      });
    } catch (err) {
      this.errorMsg.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.busy.set(false);
    }
  }

  async deleteProfile(p: AgentProfile): Promise<void> {
    await this.store.remove(p.id);
  }

  mcpCount(p: AgentProfile): number {
    return Object.keys(p.mcp_servers ?? {}).length;
  }
}
