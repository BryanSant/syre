import { createSignal, type Accessor } from 'solid-js';
import type { Envelope } from '../models/syre.models';

export type ConnectionState = 'connected' | 'connecting' | 'disconnected';

export interface SyreSocketClient {
  readonly state: Accessor<ConnectionState>;
  connect(url?: string): void;
  disconnect(): void;
  send(envelope: Envelope): boolean;
  onEnvelope(listener: (env: Envelope) => void): () => void;
}

/**
 * Lightweight Solid 2.0 WebSocket client for `/ws/client`.
 * Uses exponential reconnect backoff and fans out decoded JSON envelopes to store listeners.
 */
export function createSyreSocket(): SyreSocketClient {
  const [state, setState] = createSignal<ConnectionState>('disconnected');
  const listeners = new Set<(env: Envelope) => void>();
  let ws: WebSocket | null = null;
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  let attempts = 0;
  let closedByUser = false;
  let targetUrl = '';

  function defaultUrl(): string {
    if (typeof window === 'undefined') return 'ws://127.0.0.1:8420/ws/client';
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    return `${proto}//${window.location.host}/ws/client`;
  }

  function clearReconnect(): void {
    if (reconnectTimer !== null) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
  }

  function scheduleReconnect(): void {
    if (closedByUser) return;
    clearReconnect();
    const delayMs = Math.min(1000 * 2 ** attempts, 15_000);
    attempts++;
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      openSocket();
    }, delayMs);
  }

  function openSocket(): void {
    if (typeof WebSocket === 'undefined') return;
    if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
      return;
    }
    setState('connecting');
    const sock = new WebSocket(targetUrl);
    ws = sock;

    sock.addEventListener('open', () => {
      if (ws !== sock) return;
      attempts = 0;
      setState('connected');
    });

    sock.addEventListener('message', (ev) => {
      if (typeof ev.data !== 'string') return;
      let env: Envelope;
      try {
        env = JSON.parse(ev.data) as Envelope;
      } catch {
        return;
      }
      for (const fn of listeners) {
        fn(env);
      }
    });

    sock.addEventListener('close', () => {
      if (ws !== sock) return;
      ws = null;
      setState('disconnected');
      scheduleReconnect();
    });

    sock.addEventListener('error', () => {
      // Close event handles state transition and backoff.
    });
  }

  return {
    state,
    connect(url?: string) {
      closedByUser = false;
      targetUrl = url ?? defaultUrl();
      openSocket();
    },
    disconnect() {
      closedByUser = true;
      clearReconnect();
      if (ws) {
        const current = ws;
        ws = null;
        current.close();
      }
      setState('disconnected');
    },
    send(envelope: Envelope): boolean {
      if (!ws || ws.readyState !== WebSocket.OPEN) return false;
      ws.send(JSON.stringify(envelope));
      return true;
    },
    onEnvelope(listener: (env: Envelope) => void): () => void {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
  };
}
