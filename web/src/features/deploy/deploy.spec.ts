import {  describe, expect, it } from 'vitest';
import { Worker } from '../../core/models/syre.models';
import {  Environment } from './deploy.models';
import { targetOptions } from './EnvironmentsSettings';

function worker(id: string, name: string, policy?: Worker['policy']): Worker {
  return { id, sid: 'm' + id, name, policy } as Worker;
}

const production: Environment = {
  id: 'e2',
  sid: 'en2abcd',
  project_id: 'p1',
  name: 'production',
  kind: 'production',
  requires_approval: true,
  position: 1,
  deployer: 'syred',
  targets: [{ id: 'w-prod', name: 'prod', role: 'serving', allows_deploy: true }],
  secret_sets: [{ id: 's1', environment_id: 'e2', name: 'api', keys: ['DB_PASSWORD'], updated_at: '' }],
  current_release_sid: 'rl1abcd',
  created_at: '',
  updated_at: '',
};

describe('deploy models', () => {

  it('offers only serving machines that allow deploy work to production, and agent machines to staging', () => {
    const workers = [
      worker('w-dev', 'dev'),
      worker('w-serve', 'serve', { role: 'serving' } as Worker['policy']),
      worker('w-ctl', 'ctl', { role: 'control_only' } as Worker['policy']),
      worker('w-prod', 'prod', { role: 'serving' } as Worker['policy']),
    ];
    const prod = targetOptions(production, workers);
    expect(prod.map((o) => o.name)).toEqual(['serve', 'ctl', 'dev']); // prod is a target already
    expect(prod[0].refusal).toBe('');
    expect(prod.find((o) => o.name === 'dev')!.refusal).toContain('takes only serving machines');
    const staging = targetOptions({ kind: 'staging', targets: [] }, workers);
    expect(staging.find((o) => o.name === 'dev')!.refusal).toBe('');
    expect(staging.find((o) => o.name === 'ctl')!.refusal).toContain('does not allow deploy work');
  });
});

