import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import type { LocalHostInfo, LocalWSLInfo, SetupStatus } from '../models/syre.models';
import type { ApiClientService } from '../services/api-client.service';

/**
 * First-run state, persisted by the hub (GET /api/setup): a hub with no machines whose
 * Add Machine dialog was never completed or dismissed opens it on load. Closing the
 * dialog dismisses setup for good; adding any machine completes it on the hub.
 */
export class SetupStore {
  readonly status: Accessor<SetupStatus | null>;
  private readonly setStatus: Setter<SetupStatus | null>;
  readonly loading: Accessor<boolean>;
  private readonly setLoading: Setter<boolean>;
  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;

  readonly needsSetup: Accessor<boolean>;
  readonly local: Accessor<LocalHostInfo | null>;
  readonly localWSLDefault: Accessor<LocalWSLInfo | null>;

  constructor(private readonly api: ApiClientService) {
    const [status, setStatus] = createSignal<SetupStatus | null>(null);
    this.status = status;
    this.setStatus = setStatus;
    const [loading, setLoading] = createSignal(false);
    this.loading = loading;
    this.setLoading = setLoading;
    const [error, setError] = createSignal('');
    this.error = error;
    this.setError = setError;

    this.needsSetup = createMemo(() => !!this.status()?.needs_setup);
    this.local = createMemo(() => this.status()?.local ?? null);
    this.localWSLDefault = createMemo(() => this.status()?.local_wsl_default ?? null);
  }

  async load(): Promise<SetupStatus | null> {
    this.setLoading(true);
    try {
      const s = await this.api.getSetup();
      this.setStatus(s);
      this.setError('');
      return s;
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Could not check this machine');
      return null;
    } finally {
      this.setLoading(false);
    }
  }

  /** The hub recorded setup as complete (a machine was added). */
  markCompleted(): void {
    this.setStatus((s) => (s ? { ...s, needs_setup: false } : s));
  }

  /** Closing the first-run dialog: remember it so it does not reopen on every load. */
  async dismiss(): Promise<void> {
    if (!this.needsSetup()) return;
    this.markCompleted();
    try {
      await this.api.dismissSetup();
    } catch {
      // Best effort: the next load asks again.
    }
  }
}
