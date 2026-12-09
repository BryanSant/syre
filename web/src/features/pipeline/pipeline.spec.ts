import { describe, expect, it } from 'vitest';
import { pipelineTriggerLabel } from './pipeline.models';

describe('pipelineTriggerLabel', () => {
  it('says a push-triggered run came after a push, not by hand', () => {
    expect(pipelineTriggerLabel('push')).toBe('After a push');
    expect(pipelineTriggerLabel('merge')).toBe('After a merge');
    expect(pipelineTriggerLabel('manual')).toBe('Started by hand');
  });
});
