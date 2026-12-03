import { ChatSession } from '../core/models/syre.models';

export interface SessionTokenTotals {
  /** Uncached input tokens. */
  input: number;
  /** Output tokens (including reasoning/thinking where reported). */
  output: number;
  /** Input tokens served from prompt cache. */
  cacheRead?: number;
  /** Input tokens written to prompt cache. */
  cacheCreate?: number;
  /** True when totals come from a truncated observed transcript (lower bound). */
  truncated?: boolean;
}

export interface SessionTokenSummary {
  label: string;
  tooltip: string;
}

export function formatTokens(n: number | undefined): string {
  if (!n) return '0';
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}k`;
  return String(n);
}

export function tokensFromChat(c: ChatSession | null | undefined): SessionTokenTotals | null {
  if (!c) return null;
  const input = c.input_tokens ?? 0;
  const output = c.output_tokens ?? 0;
  const cacheRead = c.cache_read_tokens ?? 0;
  const cacheCreate = c.cache_create_tokens ?? 0;
  if (input <= 0 && output <= 0 && cacheRead <= 0 && cacheCreate <= 0) return null;
  return { input, output, cacheRead, cacheCreate };
}

export function sessionTokenSummary(t: SessionTokenTotals | null | undefined): SessionTokenSummary | null {
  if (!t) return null;
  const uncached = Math.max(0, t.input || 0);
  const cacheRead = Math.max(0, t.cacheRead || 0);
  const cacheCreate = Math.max(0, t.cacheCreate || 0);
  const totalIn = uncached + cacheRead + cacheCreate;
  const out = Math.max(0, t.output || 0);
  if (totalIn === 0 && out === 0) return null;

  const prefix = t.truncated ? '≥' : '';
  const label = `${prefix}${formatTokens(totalIn)} in · ${prefix}${formatTokens(out)} out`;

  const cacheParts: string[] = [];
  if (cacheRead > 0 || cacheCreate > 0) {
    cacheParts.push(`${uncached.toLocaleString()} uncached`);
    if (cacheRead > 0) cacheParts.push(`${cacheRead.toLocaleString()} cache read`);
    if (cacheCreate > 0) cacheParts.push(`${cacheCreate.toLocaleString()} cache write`);
  }
  const inDetail = cacheParts.length > 0 ? `${totalIn.toLocaleString()} (${cacheParts.join(', ')})` : totalIn.toLocaleString();
  const suffix = t.truncated ? ' — partial transcript' : '';
  const tooltip = `Input: ${prefix}${inDetail} · Output: ${prefix}${out.toLocaleString()}${suffix}`;

  return { label, tooltip };
}
