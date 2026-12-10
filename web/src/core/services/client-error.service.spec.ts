import { describe, expect, it, vi } from 'vitest';
import type { ApiClientService } from './api-client.service';
import { ClientErrorService, MAX_REPORTS } from './client-error.service';

function service(send = vi.fn(() => Promise.resolve())) {
  const api = { requestNoContent: send } as unknown as ApiClientService;
  return { svc: new ClientErrorService(api, () => 'v1.2.2'), send };
}

describe('ClientErrorService', () => {
  it('posts the part, the message, the stack, the route and the page version', () => {
    const { svc, send } = service();
    svc.report('These meters', new RangeError('Invalid array length'));
    expect(send).toHaveBeenCalledTimes(1);
    const [path, init] = send.mock.calls[0] as unknown as [string, RequestInit];
    expect(path).toBe('/api/client-errors');
    expect(init.method).toBe('POST');
    const body = JSON.parse(init.body as string) as Record<string, string>;
    expect(body).toMatchObject({
      part: 'These meters',
      message: 'Invalid array length',
      path: globalThis.location.pathname,
      page_version: 'v1.2.2',
    });
    expect(body.stack).toContain('RangeError');
  });

  it('reports a failure once, however often the part fails', () => {
    const { svc, send } = service();
    for (let i = 0; i < 5; i++) svc.report('These meters', new Error('same'));
    svc.report('These meters', new Error('other'));
    svc.report('This item', new Error('same'));
    expect(send).toHaveBeenCalledTimes(3);
  });

  it('stops after its limit, and a report that cannot be sent is dropped', async () => {
    const { svc, send } = service(vi.fn(() => Promise.reject(new Error('offline'))));
    for (let i = 0; i < MAX_REPORTS + 10; i++) svc.report('Part', `failure ${i}`);
    expect(send).toHaveBeenCalledTimes(MAX_REPORTS);
    await Promise.resolve();
  });
});
