import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import type {
  DiscoveredRepoProposal,
  DiscoveredWorkspaceRoot,
  DiscoveryApplyRequest,
  DiscoveryApplyResponse,
  DiscoveryIgnoreItem,
  IgnoredRepo,
  ProjectDiscoveryClassifyResponse,
  ProjectDiscoveryResponse,
} from '../models/discovery.models';
import type { ApiClientService } from '../services/api-client.service';
import type { FleetStore } from './fleet.store';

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
export class ProjectDiscoveryStore {
  readonly data: Accessor<ProjectDiscoveryResponse | null>;
  private readonly setData: Setter<ProjectDiscoveryResponse | null>;
  readonly loading: Accessor<boolean>;
  private readonly setLoading: Setter<boolean>;
  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;
  readonly wizardOpen: Accessor<boolean>;
  private readonly setWizardOpen: Setter<boolean>;
  readonly wizardInitialStep: Accessor<1 | 2>;
  private readonly setWizardInitialStep: Setter<1 | 2>;
  readonly dismissedOnboarding: Accessor<boolean>;
  private readonly setDismissedOnboarding: Setter<boolean>;
  readonly dismissedBanner: Accessor<boolean>;
  private readonly setDismissedBanner: Setter<boolean>;

  readonly workspaceRoots: Accessor<DiscoveredWorkspaceRoot[]>;
  readonly savedWorkspaceRoots: Accessor<string[]>;
  readonly proposals: Accessor<DiscoveredRepoProposal[]>;
  readonly ignored: Accessor<IgnoredRepo[]>;
  readonly onboardingRecommended: Accessor<boolean>;
  readonly hasSuggestions: Accessor<boolean>;

  constructor(
    private readonly api: ApiClientService,
    private readonly fleet: FleetStore,
  ) {
    const [data, setData] = createSignal<ProjectDiscoveryResponse | null>(null);
    this.data = data;
    this.setData = setData;
    const [loading, setLoading] = createSignal(false);
    this.loading = loading;
    this.setLoading = setLoading;
    const [error, setError] = createSignal('');
    this.error = error;
    this.setError = setError;
    const [wizardOpen, setWizardOpen] = createSignal(false);
    this.wizardOpen = wizardOpen;
    this.setWizardOpen = setWizardOpen;
    const [wizardInitialStep, setWizardInitialStep] = createSignal<1 | 2>(1);
    this.wizardInitialStep = wizardInitialStep;
    this.setWizardInitialStep = setWizardInitialStep;
    const [dismissedOnboarding, setDismissedOnboarding] = createSignal(
      readSessionFlag(DISMISSED_ONBOARDING_KEY),
    );
    this.dismissedOnboarding = dismissedOnboarding;
    this.setDismissedOnboarding = setDismissedOnboarding;
    const [dismissedBanner, setDismissedBanner] = createSignal(
      readSessionFlag(DISMISSED_BANNER_KEY),
    );
    this.dismissedBanner = dismissedBanner;
    this.setDismissedBanner = setDismissedBanner;

    this.workspaceRoots = createMemo(() => this.data()?.workspace_roots ?? []);
    this.savedWorkspaceRoots = createMemo(() => this.data()?.saved_workspace_roots ?? []);
    this.proposals = createMemo(() => this.data()?.proposals ?? []);
    this.ignored = createMemo(() => this.data()?.ignored ?? []);
    this.onboardingRecommended = createMemo(() => this.data()?.onboarding_recommended ?? false);
    this.hasSuggestions = createMemo(() => this.proposals().length > 0);
  }

  async refresh(opts?: { autoOpenOnboarding?: boolean }): Promise<ProjectDiscoveryResponse | null> {
    this.setLoading(true);
    this.setError('');
    try {
      const resp = await this.api.getProjectDiscovery();
      this.setData(resp);
      if (opts?.autoOpenOnboarding && resp.onboarding_recommended && !this.dismissedOnboarding()) {
        this.setWizardInitialStep(1);
        this.setWizardOpen(true);
      }
      return resp;
    } catch (e) {
      this.setError(e instanceof Error ? e.message : 'Failed to load discovered repositories');
      return null;
    } finally {
      this.setLoading(false);
    }
  }

  openWizard(step: 1 | 2 = 1): void {
    this.setWizardInitialStep(step);
    this.setWizardOpen(true);
    if (!this.data()) {
      void this.refresh();
    }
  }

  closeWizard(dismissOnboarding = true): void {
    this.setWizardOpen(false);
    if (dismissOnboarding && this.onboardingRecommended()) {
      this.setDismissedOnboarding(true);
      writeSessionFlag(DISMISSED_ONBOARDING_KEY, true);
    }
  }

  dismissBanner(): void {
    this.setDismissedBanner(true);
    writeSessionFlag(DISMISSED_BANNER_KEY, true);
  }

  async apply(req: DiscoveryApplyRequest): Promise<DiscoveryApplyResponse> {
    const resp = await this.api.applyProjectDiscovery(req);
    if (resp.projects?.length) {
      this.fleet.mergeProjects(resp.projects);
    }
    if (resp.repos?.length) {
      this.fleet.mergeRepos(resp.repos);
    }
    await this.refresh();
    return resp;
  }

  async ignoreRepo(item: DiscoveryIgnoreItem): Promise<void> {
    await this.api.ignoreDiscoveredRepo(item);
    const key = item.key || item.remote_url || item.path || '';
    this.setData((cur) => {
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
