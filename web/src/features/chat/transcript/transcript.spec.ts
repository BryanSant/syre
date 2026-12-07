import {  describe, expect, it } from 'vitest';
import {  AgentChatError } from '../../../core/models/agent-chat.models';
import { statusLook } from '../StatusPill';
import { errorCardView } from './ErrorCard';
import { toolIconTone } from './ToolCallCard';

const NOW = new Date(2026, 10, 23, 12, 0);

describe('errorCardView', () => {
  const view = (e: Partial<AgentChatError>) =>
    errorCardView({ message: '', ...e } as AgentChatError, { agent: 'claude', accountLabel: 'Claude 2', now: NOW });

  it('names the usage window and local reset time', () => {
    const tue = new Date(2026, 10, 24, 15, 40).toISOString();
    expect(view({ kind: 'usage_limit', window: 'five_hour', resets_at: new Date(2026, 10, 23, 15, 40).toISOString() }).title).toMatch(
      /^Out of 5-hour usage until 3:40/,
    );
    expect(view({ kind: 'usage_limit', window: 'seven_day', resets_at: tue }).title).toMatch(/^Out of weekly usage until Tue 3:40/);
    expect(view({ kind: 'usage_limit', window: 'seven_day_opus', resets_at: tue }).title).toMatch(/^Out of weekly Opus usage/);
    expect(view({ kind: 'usage_limit', window: 'monthly' }).title).toBe('Out of monthly usage');
    expect(view({ kind: 'usage_limit', window: 'daily' }).title).toBe('Out of daily usage');
  });

  it('has a headline for every kind', () => {
    expect(view({ kind: 'auth' }).title).toBe('Claude 2 needs you to sign in again');
    expect(view({ kind: 'exit', exit_code: 1 }).title).toBe('claude exited with code 1');
    expect(view({ kind: 'exit' }).title).toBe('claude exited');
    expect(view({ kind: 'timeout' }).title).toBe('No progress for a while');
    expect(view({ kind: 'rate_limit' }).title).toBe('The service is busy');
    expect(view({ kind: 'not_installed' }).title).toBe('claude is not installed on this machine');
    expect(view({ kind: 'model' }).title).toBe('That model is not available');
    expect(view({ kind: 'protocol' }).title).toContain('could not read');
    expect(view({ kind: 'other' }).title).toBe('Something went wrong');
  });
});

describe('status pill', () => {
  it('maps every status to a label and tone', () => {
    expect(statusLook('starting').label).toBe('Starting');
    expect(statusLook('working').label).toBe('Working');
    expect(statusLook('awaiting_decision').label).toBe('Awaiting decision');
    expect(statusLook('awaiting_decision').cls).toContain('amber');
    expect(statusLook('done').label).toBe('Done');
    expect(statusLook('failed').label).toBe('Failed');
    expect(statusLook('failed').cls).toContain('red');
    expect(statusLook('cancelled').label).toBe('Cancelled');
    expect(statusLook('idle').label).toBe('Ready');
  });

});

describe('toolIconTone', () => {
  it('assigns distinct semantic tones to coding tool kinds and names', () => {
    expect(toolIconTone('read')).toContain('--sy-tool-read');
    expect(toolIconTone('edit')).toContain('--sy-tool-edit');
    expect(toolIconTone('execute')).toContain('--sy-tool-shell');
    expect(toolIconTone('search')).toContain('--sy-tool-search');
    expect(toolIconTone('fetch')).toContain('--sy-tool-fetch');
    expect(toolIconTone('think')).toContain('--sy-tool-think');
    expect(toolIconTone(undefined, 'Bash')).toContain('--sy-tool-shell');
    expect(toolIconTone(undefined, 'Edit')).toContain('--sy-tool-edit');
    expect(toolIconTone(undefined, 'Grep')).toContain('--sy-tool-search');
  });
});

