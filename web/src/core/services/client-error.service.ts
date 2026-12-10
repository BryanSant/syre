import { errorText } from '../../shared/error-text';
import type { ApiClientService } from './api-client.service';

/** How many failures one page reports before it stops (a page in a render loop). */
export const MAX_REPORTS = 20;

/**
 * Tells the hub when a part of the app failed to render (POST /api/client-errors), so the
 * failure is in the hub's log with the part's name and the builds involved. Each failure
 * (a part and its message) is reported once per page load, and a report that cannot be
 * sent is dropped: reporting never gets in the way of the app.
 */
export class ClientErrorService {
  private readonly sent = new Set<string>();

  constructor(
    private readonly api: ApiClientService,
    /** The hub version this page loaded from ('' when the page does not know it). */
    private readonly pageVersion: () => string,
  ) {}

  /** Reports that part failed with err (once per part and message). */
  report(part: string, err: unknown): void {
    const message = errorText(err, String(err));
    const key = `${part}\n${message}`;
    if (this.sent.has(key) || this.sent.size >= MAX_REPORTS) return;
    this.sent.add(key);
    const body = {
      part,
      message,
      stack: err instanceof Error ? (err.stack ?? '') : '',
      path: globalThis.location?.pathname ?? '',
      page_version: this.pageVersion(),
    };
    this.api
      .requestNoContent('/api/client-errors', { method: 'POST', body: JSON.stringify(body) })
      .catch(() => undefined);
  }
}
