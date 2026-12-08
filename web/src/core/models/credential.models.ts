export type CredentialProviderId = 'claude' | 'codex' | 'copilot' | 'grok' | 'agy' | 'muse' | 'opencode' | 'kiro' | 'pi';
export type CredentialAuthType = 'oauth_bundle' | 'device_flow' | 'api_key';
export type CredentialStatus = 'active' | 'cooling_down' | 'expired' | 'disabled';

export const VAULT_PROVIDERS: ReadonlyArray<{ id: CredentialProviderId; label: string }> = [
  { id: 'claude', label: 'Claude' },
  { id: 'codex', label: 'Codex' },
  { id: 'copilot', label: 'Copilot' },
  { id: 'grok', label: 'Grok' },
  { id: 'agy', label: 'Antigravity' },
  { id: 'muse', label: 'Muse' },
  { id: 'opencode', label: 'OpenCode' },
  { id: 'kiro', label: 'Kiro' },
  { id: 'pi', label: 'Pi' },
];

/**
 * The providers whose browser sign-in the vault can harvest or import (the hub's
 * providers.SignInUnsupported). Kiro keeps its sign-in in a database, so a Kiro
 * subscription is added with an API key.
 */
export const SIGN_IN_VAULT_PROVIDERS: ReadonlyArray<{ id: CredentialProviderId; label: string }> = VAULT_PROVIDERS.filter(
  (p) => p.id !== 'kiro',
);

export interface CredentialProfileMeta {
  id: string;
  name: string;
  provider: CredentialProviderId;
  auth_type: CredentialAuthType;
  expires_at?: string;
  refresh_supported: boolean;
  status: CredentialStatus;
  cooldown_until?: string;
  cooldown_reason?: string;
  max_concurrent_slots: number;
  active_slots: number;
  created_at: string;
  updated_at: string;
}

export interface CreateCredentialRequest {
  name: string;
  provider: CredentialProviderId;
  auth_type?: CredentialAuthType;
  api_key?: string;
  max_concurrent_slots?: number;
}

export interface UpdateCredentialRequest {
  name?: string;
  status?: CredentialStatus;
  clear_cooldown?: boolean;
  max_concurrent_slots?: number;
  api_key?: string;
}

export interface ImportCredentialRequest {
  worker_id?: string;
  provider: CredentialProviderId;
  name: string;
  max_concurrent_slots?: number;
}
