/** Device sign-in (SYR-W0P8B, SYR-V5JZB, SYR-A29CT). Mirrors internal/controller/devices.go. */

export type DeviceKind = 'browser' | 'phone' | 'cli' | 'mcp';

/** A signed-in browser, phone, CLI or MCP client with its own revocable credential. */
export interface Device {
  id: string;
  sid: string;
  name: string;
  kind: DeviceKind;
  created_at: string;
  /** How it was issued: "pairing code pc…", "recovery key", or the device that made it. */
  created_by?: string;
  last_used_at: string;
  last_ip?: string;
  /** "Chrome on macOS", "syre/1.2" (never the raw User-Agent). */
  last_user_agent?: string;
  /** Sliding expiry: last use plus the idle period. */
  expires_at: string;
  /** Set only in lists: the credential this browser is using. */
  current: boolean;
  expired: boolean;
  revoked_at?: string;
}

export interface DevicesResponse {
  devices: Device[];
  current_device_id: string;
  idle_days: number;
  auth_required: boolean;
}

/** A QR code as an SVG path over a size×size viewBox. */
export interface QrSvg {
  size: number;
  path: string;
}

/** One reachable address + QR code for a newly minted pairing code. */
export interface PairingCandidate {
  kind: 'public_url' | 'request' | 'lan' | 'tailscale' | 'public_ip' | string;
  label: string;
  base_url: string;
  url: string;
  qr: QrSvg;
  insecure_public?: boolean;
}

/** A fresh single-use pairing code (POST /api/pairing-codes). */
export interface PairingCode {
  code: string;
  sid: string;
  url: string;
  expires_at: string;
  qr: QrSvg;
  loopback_only: boolean;
  insecure_public?: boolean;
  candidates?: PairingCandidate[];
}

export interface ReachableCandidate {
  kind: string;
  label: string;
  base_url: string;
  insecure_public: boolean;
}

export interface FirewallStatus {
  os: string;
  firewall: string;
  state: 'allowed' | 'blocked' | 'inactive' | 'unknown';
  port: number;
  summary: string;
  open_command?: string;
}

/** GET /api/network and POST /api/network/access. */
export interface NetworkStatus {
  listen_addr: string;
  loopback_only: boolean;
  network_enabled: boolean;
  can_toggle: boolean;
  public_url?: string;
  candidates: ReachableCandidate[];
  firewall?: FirewallStatus;
}

export interface PairResponse {
  authenticated: boolean;
  user: string;
  /** The user's display name ("Bryan Sant"; '' when only the login is known; SYR-98VFV). */
  display_name?: string;
  device?: Device;
}

/** POST /api/devices/mcp: the token is shown once. */
export interface McpCredential {
  device: Device;
  token: string;
  mcp_url: string;
}

/** GET /api/auth/device-code/{code}: what `syre login` is asking to sign in. */
export interface LoginRequest {
  sid: string;
  name: string;
  kind: DeviceKind;
  created_at: string;
  created_ip?: string;
  expires_at: string;
  status: 'pending' | 'approved' | 'denied' | 'expired' | 'redeemed';
}
