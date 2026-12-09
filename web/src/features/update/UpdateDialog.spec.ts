import { describe, expect, it } from 'vitest';
import { machineLine } from './UpdateDialog';

describe('UpdateDialog machineLine', () => {
  it('describes each machine state', () => {
    const base = { worker_id: 'w', name: 'box', version: '0.5.0', chats: 0, tasks: 0, jobs: 0 };
    expect(machineLine({ ...base, state: 'current' }, '0.6.0')).toBe('On 0.6.0');
    expect(machineLine({ ...base, state: 'waiting', chats: 1 }, '0.6.0')).toContain('1 chat will pause and resume');
    expect(machineLine({ ...base, state: 'updating', detail: 'Downloading', done: 50, total: 100 }, '0.6.0')).toBe('Downloading 50%');
    expect(machineLine({ ...base, state: 'failed', detail: 'boom' }, '0.6.0')).toBe('boom');
  });
});
