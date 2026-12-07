import {  describe, expect, it } from 'vitest';
import {
  codeFromPath,
  defaultDeviceName,
  formatCountdown,
  isLauncherLink,
  normalizeCode,
} from './device-name';
import { ago, claudeMcpCommand, expiresIn, mcpJsonSnippet, whereFrom } from './devices-logic';

describe('pairing codes and device names', () => {
  it('normalizes typed codes the way the hub does', () => {
    expect(normalizeCode('7kq2-m9tx')).toBe('7KQ2-M9TX');
    expect(normalizeCode(' 7KQ2 M9TX ')).toBe('7KQ2-M9TX');
    expect(normalizeCode('oIl1oooo')).toBe('0111-0000');
    for (const bad of ['', '7KQ2-M9T', '7KQ2-M9TXX', '7KQ2-M9TU', 'hello'])
      expect(normalizeCode(bad)).toBe('');
  });

  it('reads codes from sign-in link paths', () => {
    expect(codeFromPath('/pair/7KQ2-M9TX', 'pair')).toBe('7KQ2-M9TX');
    expect(codeFromPath('/pair/7kq2m9tx/', 'pair')).toBe('7KQ2-M9TX');
    expect(codeFromPath('/approve/7KQ2-M9TX', 'pair')).toBe('');
    expect(codeFromPath('/pair/nope', 'pair')).toBe('');
    expect(codeFromPath('/work', 'pair')).toBe('');
  });

  it('signs in without asking only for a launcher link on a loopback hub', () => {
    expect(isLauncherLink('127.0.0.1', '#launch')).toBe(true);
    expect(isLauncherLink('localhost', '#launch')).toBe(true);
    expect(isLauncherLink('[::1]', '#launch')).toBe(true);
    expect(isLauncherLink('127.0.0.1', '')).toBe(false);
    expect(isLauncherLink('192.168.1.5', '#launch')).toBe(false);
    expect(isLauncherLink('hub.example.ts.net', '#launch')).toBe(false);
  });

  it('names this device from its user agent', () => {
    expect(
      defaultDeviceName(
        'Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) Version/18.0 Mobile/15E148 Safari/604.1',
      ),
    ).toBe('Safari on iPhone');
    expect(
      defaultDeviceName(
        'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0 Safari/537.36',
      ),
    ).toBe('Chrome on Mac');
    expect(defaultDeviceName('')).toBe('Browser');
  });

  it('formats countdowns and ages', () => {
    expect(formatCountdown(600_000)).toBe('10:00');
    expect(formatCountdown(59_001)).toBe('1:00');
    expect(formatCountdown(-5)).toBe('0:00');
    const now = Date.parse('2026-11-23T12:00:00Z');
    expect(ago('2026-11-23T11:59:30Z', now)).toBe('just now');
    expect(ago('2026-11-23T11:55:00Z', now)).toBe('5 min ago');
    expect(ago('2026-11-22T11:00:00Z', now)).toBe('yesterday');
    expect(expiresIn('2027-02-21T12:00:00Z', now)).toBe('in 90 days');
    expect(whereFrom({ last_user_agent: 'Safari on iPhone', last_ip: '10.0.0.2' })).toBe(
      'Safari on iPhone · 10.0.0.2',
    );
  });

  it('builds MCP client config from a fresh credential', () => {
    expect(claudeMcpCommand('http://desk:8420/mcp', 'sdv_x')).toBe(
      'claude mcp add --transport http syre http://desk:8420/mcp --header "Authorization: Bearer sdv_x"',
    );
    const cfg = JSON.parse(mcpJsonSnippet('http://desk:8420/mcp', 'sdv_x'));
    expect(cfg.mcpServers.syre).toEqual({
      type: 'http',
      url: 'http://desk:8420/mcp',
      headers: { Authorization: 'Bearer sdv_x' },
    });
  });
});

