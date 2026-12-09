import { describe, expect, it } from 'vitest';
import { changesSentLine } from './review-logic';

describe('changesSentLine', () => {
  it('says how requested changes reached the agent', () => {
    expect(changesSentLine('turn', '')).toBe('Sent to the agent as its next turn.');
    expect(changesSentLine('steered', '')).toBe('Sent to the session.');
    expect(changesSentLine('follow_up', 'T-12')).toBe('Started T-12 with your changes.');
    expect(changesSentLine('follow_up', '')).toBe('Started a follow-up session with your changes.');
    expect(changesSentLine(undefined, '')).toBe('Changes requested.');
  });
});
