import { describe, expect, it } from 'vitest';
import { sessionActions } from './SessionControls';

describe('sessionActions', () => {
  it('offers the right interventions per status', () => {
    expect(sessionActions('task', 'running')).toEqual({
      suspend: true,
      resume: false,
      cancel: true,
      veto: true,
    });
    expect(sessionActions('task', 'suspended')).toEqual({
      suspend: false,
      resume: true,
      cancel: true,
      veto: true,
    });
    expect(sessionActions('task', 'completed')).toEqual({
      suspend: false,
      resume: false,
      cancel: false,
      veto: false,
    });
    expect(sessionActions('chat', 'working')).toEqual({
      suspend: true,
      resume: false,
      cancel: false,
      veto: true,
    });
    expect(sessionActions('chat', 'suspended')).toEqual({
      suspend: false,
      resume: true,
      cancel: false,
      veto: true,
    });
    expect(sessionActions('chat', 'done')).toEqual({
      suspend: false,
      resume: false,
      cancel: false,
      veto: false,
    });
  });
});

