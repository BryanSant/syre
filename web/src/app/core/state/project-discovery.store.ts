import { Injectable, computed, inject, signal } from '@angular/core';
import {
  DiscoveredRepoProposal,
  DiscoveryApplyRequest,
  DiscoveryApplyResponse,
  DiscoveryIgnoreItem,
  ProjectDiscoveryClassifyResponse,
  ProjectDiscoveryResponse,
} from '../models/discovery.models';
import { ApiClientService } from '../services/api-client.service';
import { FleetStore } from './fleet.store';

const DISMISSED_ONBOARDING_KEY = 'syre.discovery.onboarding.dismissed';
const DISMISSED_BANNER_KEY = 'syre.discovery.banner.dismissed';

function readSessionFlag(key: string): boolean {
  try {
    return sessionStorage.getItem(key) === '1';
  } catch {
    return false;
  }
}

function writeSessionFlag(key: string, value: boolean): void {
  try {
    if (value) sessionStorage.setItem(key, '1');
    else sessionStorage.removeItem(key);
  } catch {
    // ignore storage failures
  }
}

/**
 * Shared state for workspace project/repo discovery, first-run onboarding,
 * ongoing unregistered-repo suggestions, and optional AI smart-grouping.
 */
@Injectable({ providedIn: 'root' })
export class ProjectDiscoveryStore {
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);

  readonly data = signal<ProjectDiscoveryResponse | null>(null);
  readonly loading = signal(false);
  readonly error = signal('');
  readonly wizardOpen = signal(false);
  readonly wizardInitialStep = signal<1 | 2>(1);
  readonly dismissedOnboarding = signal(readSessionFlag(DISMISSED_ONBOARDING_KEY));
  readonly dismissedBanner = signal(readSessionFlag(DISMISSED_BANNER_KEY));

  readonly workspaceRoots = computed(() => this.data()?.workspace_roots ?? []);
  readonly savedWorkspaceRoots = computed(() => this.data()?.saved_workspace_roots ?? []);
  readonly proposals = computed(() => this.data()?.proposals ?? []);
  readonly ignored = computed(() => this.data()?.ignored ?? []);
  readonly onboardingRecommended = computed(() => this.data()?.onboarding_recommended ?? false);
  readonly hasSuggestions = computed(() => this.proposals().length > 0);

  async refresh(opts?: { autoOpenOnboarding?: boolean }): Promise<ProjectDiscoveryResponse | null> {
    if (typeof this.api.getProjectDiscovery !== 'function') return null;
    this.loading.set(true);
    this.error.set('');
    try {
      const resp = await this.api.getProjectDiscovery();
      this.data.set(resp);
      if (opts?.autoOpenOnboarding && resp.onboarding_recommended && !this.dismissedOnboarding()) {
        this.wizardInitialStep.set(1);
        this.wizardOpen.set(true);
      }
      return resp;
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Failed to load discovered repositories');
      return null;
    } finally {
      this.loading.set(false);
    }
  }

  openWizard(step: 1 | 2 = 1): void {
    this.wizardInitialStep.set(step);
    this.wizardOpen.set(true);
    if (!this.data()) {
      void this.refresh();
    }
  }

  closeWizard(dismissOnboarding = true): void {
    this.wizardOpen.set(false);
    if (dismissOnboarding && this.onboardingRecommended()) {
      this.dismissedOnboarding.set(true);
      writeSessionFlag(DISMISSED_ONBOARDING_KEY, true);
    }
  }

  dismissBanner(): void {
    this.dismissedBanner.set(true);
    writeSessionFlag(DISMISSED_BANNER_KEY, true);
  }

  async apply(req: DiscoveryApplyRequest): Promise<DiscoveryApplyResponse> {
    const resp = await this.api.applyProjectDiscovery(req);
    if (resp.projects?.length) {
      this.fleet.projects.update((list) => {
        const byId = new Map(list.map((p) => [p.id, p]));
        for (const p of resp.projects) byId.set(p.id, p);
        return Array.from(byId.values());
      });
    }
    if (resp.repos?.length) {
      this.fleet.repos.update((list) => {
        const byId = new Map(list.map((r) => [r.id, r]));
        for (const r of resp.repos) byId.set(r.id, r);
        return Array.from(byId.values());
      });
    }
    await this.refresh();
    return resp;
  }

  async ignoreRepo(item: DiscoveryIgnoreItem): Promise<void> {
    await this.api.ignoreDiscoveredRepo(item);
    const key = item.key || item.remote_url || item.path || '';
    this.data.update((cur) => {
      if (!cur) return cur;
      return {
        ...cur,
        proposals: cur.proposals.filter((p) => p.key !== key && p.remote_url !== item.remote_url),
      };
    });
    await this.refresh();
  }

  async unignoreRepo(key: string): Promise<void> {
    await this.api.unignoreDiscoveredRepo(key);
    await this.refresh();
  }

  async classify(proposals?: DiscoveredRepoProposal[]): Promise<ProjectDiscoveryClassifyResponse> {
    return this.api.classifyProjectDiscovery(proposals);
  }
}
