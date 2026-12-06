import { ChangeDetectionStrategy, Component, computed, effect, inject, signal, untracked } from '@angular/core';
import { Worker } from '../../core/models/syre.models';
import { FleetStore } from '../../core/state/fleet.store';
import { DisplayIdPipe } from '../../shared/display-id.pipe';
import { IconComponent } from '../../shared/icon.component';
import { allowedWork } from '../policy/machine-policy';
import { Environment, EnvironmentKind, SECRET_KEY_RE, deployStateLabel, productionTargetRefusal } from './deploy.models';
import { DeployStore } from './deploy.store';

/** A machine as a target picker offers it: whether it may be a target here, and why not. */
export interface TargetOption {
  id: string;
  name: string;
  role: string;
  /** Why it cannot be a target of this environment ('' when it can). */
  refusal: string;
}

/** The machines that may be targets of env (those already targets are left out). */
export function targetOptions(env: Pick<Environment, 'kind' | 'targets'>, workers: readonly Worker[]): TargetOption[] {
  const taken = new Set(env.targets.map((t) => t.id));
  return workers
    .filter((w) => !taken.has(w.id))
    .map((w) => {
      const role = w.policy?.role || 'dedicated';
      let refusal = '';
      if (env.kind === 'production') refusal = productionTargetRefusal(role);
      if (!refusal && !allowedWork(w.policy).includes('deploy')) refusal = 'Its policy does not allow deploy work.';
      return { id: w.id, name: w.name, role, refusal };
    })
    .sort((a, b) => Number(!!a.refusal) - Number(!!b.refusal) || a.name.localeCompare(b.name));
}

/**
 * Settings → Environments (docs/design/factory.md, "Deploys"): a project's environments in
 * promotion order, each with its kind, whether a deploy there waits for approval, its
 * target machines and its secret sets. Machines, environments and approval live here, never
 * in a repo's deploy file. A production environment takes only serving machines (the hub
 * refuses any other and says why). Secret values are write-only: once saved, only their
 * keys show.
 */
@Component({
  selector: 'sy-environments-settings',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [DisplayIdPipe, IconComponent],
  template: `
    <section id="settings-environments" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12" data-testid="settings-environments" aria-labelledby="sy-env-title">
      <div id="sy-env-title" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Environments</div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        Where a project's releases run. A new release goes to the first environment by itself, then on to the next once it succeeds.
        Production waits for your approval in Decisions unless you turn that off, and takes only machines with the serving role.
      </p>
      <div class="flex items-center gap-2">
        <label for="sy-env-project" class="text-[var(--sy-text)]">Project</label>
        <select id="sy-env-project" class="sy-field sy-field-sm w-64" data-testid="env-project" [value]="projectId()" (change)="pickProject($any($event.target).value)">
          @for (p of fleet.projects(); track p.id) {
            <option [value]="p.id" [selected]="p.id === projectId()">{{ p.name }}</option>
          }
        </select>
      </div>

      @for (env of environments(); track env.id; let first = $first; let last = $last) {
        <div class="rounded-[var(--sy-radius)] bg-[var(--sy-surface-2)] p-3 space-y-2" data-testid="env" [attr.data-env]="env.name">
          <div class="flex flex-wrap items-center gap-2">
            <span class="fs-13 font-semibold text-[var(--sy-text)]">{{ env.name }}</span>
            <span class="rounded-full px-2 py-0.5 fs-10.5 font-semibold uppercase tracking-wide" [class]="env.kind === 'production' ? 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]' : 'bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]'" [attr.data-kind]="env.kind">{{ env.kind === 'production' ? 'Production' : 'Staging' }}</span>
            <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">{{ env.sid | displayId }}</span>
            <span class="flex-1"></span>
            <button type="button" class="sy-icon-btn sy-icon-btn-sm" [disabled]="first" aria-label="Move earlier" (click)="move(env, -1)">
              <app-icon name="arrow-up" [size]="12" />
            </button>
            <button type="button" class="sy-icon-btn sy-icon-btn-sm" [disabled]="last" aria-label="Move later" (click)="move(env, 1)">
              <app-icon name="arrow-down" [size]="12" />
            </button>
            <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-red)]" data-testid="env-delete" (click)="remove(env)">Delete</button>
          </div>
          <div class="fs-11.5 text-[var(--sy-text-secondary)]" data-testid="env-status">
            Runs {{ env.current_release_sid ? (env.current_release_sid | displayId) : 'nothing yet' }}
            @if (env.last_deploy; as d) {
              · last deploy {{ d.sid | displayId }}: {{ stateLabel(d.state) }}
            }
          </div>
          <label class="flex items-center gap-2 text-[var(--sy-text)]">
            <input type="checkbox" data-testid="env-approval" [checked]="env.requires_approval" (change)="setApproval(env, $any($event.target).checked)" />
            A deploy here waits for a person's approval
          </label>

          <div class="space-y-1">
            <div class="fs-11 font-semibold text-[var(--sy-text-muted)]">Machines</div>
            <div class="flex flex-wrap gap-1.5" data-testid="env-targets">
              @for (t of env.targets; track t.id) {
                <span class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-raised)] h-6 pl-2.5 pr-0.5" [attr.data-target]="t.name">
                  {{ t.name }} <span class="text-[var(--sy-text-muted)]">{{ t.role || 'dedicated' }}</span>
                  <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Remove ' + t.name" (click)="removeTarget(env, t.id)"><app-icon name="x" [size]="10" /></button>
                </span>
              } @empty {
                <span class="text-[var(--sy-text-muted)]">None yet: a deploy here fails until you add one.</span>
              }
            </div>
            <select class="sy-field sy-field-sm w-64" data-testid="env-add-target" [attr.aria-label]="'Add a machine to ' + env.name" (change)="addTarget(env, $any($event.target))">
              <option value="">Add a machine…</option>
              @for (o of options(env); track o.id) {
                <option [value]="o.id" [disabled]="!!o.refusal" [title]="o.refusal">{{ o.name }} ({{ o.role }}){{ o.refusal ? ' — ' + o.refusal : '' }}</option>
              }
            </select>
          </div>

          <div class="space-y-1">
            <div class="fs-11 font-semibold text-[var(--sy-text-muted)]">Secret sets</div>
            @for (set of env.secret_sets; track set.id) {
              <div class="flex flex-wrap items-center gap-1.5" data-testid="env-secret-set" [attr.data-set]="set.name">
                <span class="font-semibold text-[var(--sy-text)]">{{ set.name }}</span>
                @for (k of set.keys; track k) {
                  <span class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-raised)] h-6 pl-2.5 pr-0.5 font-mono-ide" [attr.data-key]="k">
                    {{ k }}
                    <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Remove ' + k" (click)="removeKey(env, set.name, k)"><app-icon name="x" [size]="10" /></button>
                  </span>
                }
                <button type="button" class="sy-btn sy-btn-sm" (click)="deleteSet(env, set.name)">Delete set</button>
              </div>
            } @empty {
              <div class="text-[var(--sy-text-muted)]">None. A service's deploy file names the set it reads (secrets = "…").</div>
            }
            <form class="flex flex-wrap items-center gap-1.5" data-testid="env-secret-form" (submit)="$event.preventDefault(); saveSecret(env)">
              <input class="sy-field sy-field-sm w-28" placeholder="set" aria-label="Secret set" data-testid="secret-set"
                [value]="draft(env).set" (input)="setDraft(env, 'set', $any($event.target).value)" />
              <input class="sy-field sy-field-sm w-40 font-mono-ide" placeholder="KEY" aria-label="Key" data-testid="secret-key"
                [value]="draft(env).key" (input)="setDraft(env, 'key', $any($event.target).value)" />
              <input class="sy-field sy-field-sm w-48" type="password" autocomplete="off" placeholder="value" aria-label="Value" data-testid="secret-value"
                [value]="draft(env).value" (input)="setDraft(env, 'value', $any($event.target).value)" />
              <button type="submit" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="secret-save" [disabled]="!canSave(env)">Save value</button>
            </form>
            <p class="m-0 fs-11 text-[var(--sy-text-muted)]">Values are sealed and never shown again; they reach only the target machines, when they apply a release.</p>
          </div>
        </div>
      } @empty {
        <p class="m-0 text-[var(--sy-text-muted)]" data-testid="env-none">This project has no environments yet.</p>
      }

      <form class="flex flex-wrap items-center gap-2" data-testid="env-create" (submit)="$event.preventDefault(); create()">
        <input class="sy-field sy-field-sm w-40" placeholder="staging" aria-label="New environment name" data-testid="env-name"
          [value]="newName()" (input)="newName.set($any($event.target).value)" />
        <select class="sy-field sy-field-sm" aria-label="Kind" data-testid="env-kind" [value]="newKind()" (change)="newKind.set($any($event.target).value)">
          <option value="staging">Staging</option>
          <option value="production">Production</option>
        </select>
        <button type="submit" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="env-add" [disabled]="!newName().trim() || !projectId()">Add environment</button>
      </form>
      @if (store.error()) {
        <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="env-error">{{ store.error() }}</p>
      }
    </section>
  `,
})
export class EnvironmentsSettingsComponent {
  readonly fleet = inject(FleetStore);
  readonly store = inject(DeployStore);

  private readonly picked = signal('');
  /** The project shown: the one picked, else the first non-default one, else the first. */
  readonly projectId = computed(() => {
    const projects = this.fleet.projects();
    if (projects.some((p) => p.id === this.picked())) return this.picked();
    return (projects.find((p) => !p.is_default) ?? projects[0])?.id ?? '';
  });
  readonly environments = computed(() => this.store.environmentsFor(this.projectId()));
  readonly newName = signal('');
  readonly newKind = signal<EnvironmentKind>('staging');
  private readonly drafts = signal<Record<string, { set: string; key: string; value: string }>>({});

  constructor() {
    effect(() => {
      const id = this.projectId();
      if (id) untracked(() => void this.store.loadEnvironments(id));
    });
  }

  stateLabel = deployStateLabel;

  pickProject(id: string): void {
    this.picked.set(id);
  }

  options(env: Environment): TargetOption[] {
    return targetOptions(env, this.fleet.workers());
  }

  async create(): Promise<void> {
    if (await this.store.createEnvironment(this.projectId(), { name: this.newName().trim(), kind: this.newKind() })) this.newName.set('');
  }

  setApproval(env: Environment, on: boolean): void {
    void this.store.updateEnvironment(env.id, { requires_approval: on });
  }

  /** Swaps env with its neighbour in promotion order. */
  async move(env: Environment, delta: number): Promise<void> {
    const list = this.environments();
    const i = list.findIndex((e) => e.id === env.id);
    const other = list[i + delta];
    if (!other) return;
    const a = env.position === other.position ? i : env.position;
    const b = env.position === other.position ? i + delta : other.position;
    if (await this.store.updateEnvironment(env.id, { position: b })) await this.store.updateEnvironment(other.id, { position: a });
  }

  remove(env: Environment): void {
    if (typeof confirm === 'function' && !confirm(`Delete ${env.name}, its secret sets and its deploys?`)) return;
    void this.store.deleteEnvironment(env);
  }

  addTarget(env: Environment, select: HTMLSelectElement): void {
    const id = select.value;
    select.value = '';
    if (id) void this.store.addTarget(env.id, id);
  }

  removeTarget(env: Environment, machine: string): void {
    void this.store.removeTarget(env.id, machine);
  }

  draft(env: Environment): { set: string; key: string; value: string } {
    return this.drafts()[env.id] ?? { set: env.secret_sets[0]?.name ?? '', key: '', value: '' };
  }

  setDraft(env: Environment, field: 'set' | 'key' | 'value', v: string): void {
    this.drafts.update((d) => ({ ...d, [env.id]: { ...this.draft(env), [field]: v } }));
  }

  canSave(env: Environment): boolean {
    const d = this.draft(env);
    return !!d.set.trim() && SECRET_KEY_RE.test(d.key.trim()) && d.value !== '';
  }

  /** Saves one value; the form forgets it at once (it is never shown again). */
  async saveSecret(env: Environment): Promise<void> {
    const d = this.draft(env);
    if (!this.canSave(env)) return;
    if (await this.store.putSecretSet(env, d.set.trim(), { [d.key.trim()]: d.value })) {
      this.drafts.update((m) => ({ ...m, [env.id]: { set: d.set.trim(), key: '', value: '' } }));
    }
  }

  removeKey(env: Environment, set: string, key: string): void {
    void this.store.putSecretSet(env, set, {}, [key]);
  }

  deleteSet(env: Environment, set: string): void {
    void this.store.deleteSecretSet(env, set);
  }
}
