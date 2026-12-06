import { createSignal, type Accessor, type Setter } from 'solid-js';
import type { Device } from '../models/device.models';
import type { ApiClientService } from './api-client.service';

export const SESSION_EXPIRED_MESSAGE =
  'This device is signed out (revoked or unused for too long). Sign in again with a new link.';

export class AuthService {
  readonly loading: Accessor<boolean>;
  private readonly setLoading: Setter<boolean>;

  readonly authenticated: Accessor<boolean>;
  private readonly setAuthenticated: Setter<boolean>;

  readonly authRequired: Accessor<boolean>;
  private readonly setAuthRequired: Setter<boolean>;

  readonly user: Accessor<string>;
  private readonly setUser: Setter<string>;

  /** This browser's device credential (null for the recovery key, Tailscale or --no-auth). */
  readonly device: Accessor<Device | null>;
  private readonly setDevice: Setter<Device | null>;

  readonly provider: Accessor<string>;
  private readonly setProvider: Setter<string>;

  readonly model: Accessor<string>;
  private readonly setModel: Setter<string>;

  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;

  private isAuthenticated = false;

  constructor(private readonly api: ApiClientService) {
    const [loading, setLoading] = createSignal(true);
    const [authenticated, setAuthenticated] = createSignal(false);
    const [authRequired, setAuthRequired] = createSignal(false);
    const [user, setUser] = createSignal('');
    const [device, setDevice] = createSignal<Device | null>(null);
    const [provider, setProvider] = createSignal('openai');
    const [model, setModel] = createSignal('');
    const [error, setError] = createSignal('');
    this.loading = loading;
    this.setLoading = setLoading;
    this.authenticated = authenticated;
    this.setAuthenticated = setAuthenticated;
    this.authRequired = authRequired;
    this.setAuthRequired = setAuthRequired;
    this.user = user;
    this.setUser = setUser;
    this.device = device;
    this.setDevice = setDevice;
    this.provider = provider;
    this.setProvider = setProvider;
    this.model = model;
    this.setModel = setModel;
    this.error = error;
    this.setError = setError;

    // Any 401 from the hub (outside of login itself) means the cookie expired or the
    // secret rotated: drop back to the login screen. Leaving `authenticated` tears
    // down the app shell, which disconnects the WebSocket.
    this.api.setUnauthorizedHandler(() => this.handleSessionExpired());
  }

  async checkAuth(): Promise<void> {
    this.setLoading(true);
    this.setError('');
    try {
      const me = await this.api.getMe();
      this.isAuthenticated = me.authenticated;
      this.setAuthenticated(me.authenticated);
      this.setAuthRequired(me.auth_required);
      this.setUser(me.user);
      this.setDevice(me.device ?? null);
      this.setProvider(me.provider || 'openai');
      this.setModel(me.model || '');
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Unable to reach Syre controller');
      this.isAuthenticated = false;
      this.setAuthenticated(false);
    } finally {
      this.setLoading(false);
    }
  }

  /**
   * Re-validates the session without toggling the loading screen (used after repeated
   * WebSocket handshake failures, which carry no status code). Returns false when the
   * hub says the session is no longer valid. Network errors are treated as "unknown"
   * and leave the session alone.
   */
  async verifySession(): Promise<boolean> {
    if (!this.isAuthenticated) return false;
    try {
      const me = await this.api.getMe();
      if (!me.authenticated) {
        this.handleSessionExpired();
        return false;
      }
      return true;
    } catch {
      return true;
    }
  }

  /**
   * Checks quietly whether this browser has been signed in elsewhere (another tab of the
   * same origin redeemed a launcher link), and if so takes that session. No loading
   * screen, and errors are ignored: it is polled while the login page waits.
   */
  async refreshSignedIn(): Promise<boolean> {
    try {
      const me = await this.api.getMe();
      if (!me.authenticated) return false;
      this.setError('');
      this.setUser(me.user);
      this.setDevice(me.device ?? null);
      this.setProvider(me.provider || 'openai');
      this.setModel(me.model || '');
      this.isAuthenticated = true;
      this.setAuthenticated(true);
      return true;
    } catch {
      return false;
    }
  }

  handleSessionExpired(): void {
    if (!this.isAuthenticated) return;
    this.isAuthenticated = false;
    this.setAuthenticated(false);
    this.setUser('');
    this.setDevice(null);
    this.setError(SESSION_EXPIRED_MESSAGE);
  }

  /** The "Use recovery key" fallback: signs this browser in as a new device. */
  async login(token: string, name = ''): Promise<boolean> {
    this.setError('');
    try {
      const res = await this.api.login(token, name);
      this.isAuthenticated = res.authenticated;
      this.setAuthenticated(res.authenticated);
      this.setUser(res.user);
      this.setDevice(res.device ?? null);
      return res.authenticated;
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Authentication failed');
      return false;
    }
  }

  /** Redeems a pairing code: this browser becomes a signed-in device. */
  async pair(code: string, name: string): Promise<boolean> {
    this.setError('');
    try {
      const res = await this.api.pair(code, name);
      this.isAuthenticated = res.authenticated;
      this.setAuthenticated(res.authenticated);
      this.setUser(res.user);
      this.setDevice(res.device ?? null);
      return res.authenticated;
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Sign-in failed');
      return false;
    }
  }

  async logout(): Promise<void> {
    try {
      await this.api.logout();
    } finally {
      this.isAuthenticated = false;
      this.setAuthenticated(false);
      this.setUser('');
    }
  }
}
