import type { ApiClientService } from '../../core/services/api-client.service';
import type { DeliveryPlan } from '../../core/models/review.models';
import type {
  ChangeGuide,
  CommentStatus,
  NewReviewComment,
  ReviewCI,
  ReviewComment,
  ReviewDecisionKind,
  ReviewDecisionResult,
  ReviewDiff,
  ReviewFileResult,
  ReviewRange,
  ReviewView,
  SeenFile,
} from './review.models';

function reviewQuery(r: ReviewRange, extra: Record<string, string | undefined> = {}): string {
  const q = new URLSearchParams();
  q.set('scope', r.scope);
  if (r.repo) q.set('repo', r.repo);
  if (r.from_seq) q.set('from_seq', String(r.from_seq));
  if (r.to_seq) q.set('to_seq', String(r.to_seq));
  for (const [k, v] of Object.entries(extra)) if (v) q.set(k, v);
  return q.toString();
}

const task = (id: string) => `/api/tasks/${encodeURIComponent(id)}`;

/**
 * The review domain's REST API (internal/review/reviewhttp): every route a person's, every
 * diff read from the hub's shadow repos. `{task}` is a task's id or sid (its issue's review
 * when it has one).
 */
export class ReviewApiService {
  constructor(private readonly api: ApiClientService) {}

  get(taskId: string): Promise<ReviewView> {
    return this.api.request(`${task(taskId)}/review`);
  }

  decide(taskId: string, decision: ReviewDecisionKind, note: string): Promise<ReviewDecisionResult> {
    return this.api.request(`${task(taskId)}/review`, {
      method: 'POST',
      body: JSON.stringify({ decision, note }),
    });
  }

  diff(taskId: string, range: ReviewRange): Promise<ReviewDiff> {
    return this.api.request(`${task(taskId)}/review/diff?${reviewQuery(range)}`);
  }

  file(taskId: string, range: ReviewRange, path: string, oldPath?: string, sinceSeen = false): Promise<ReviewFileResult> {
    return this.api.request(
      `${task(taskId)}/review/file?${reviewQuery(range, {
        path,
        old_path: oldPath,
        since_seen: sinceSeen ? 'true' : undefined,
      })}`,
    );
  }

  setSeen(taskId: string, s: { repo: string; path: string; blob: string; commit: string; seen: boolean }): Promise<SeenFile> {
    return this.api.request(`${task(taskId)}/review/seen`, { method: 'PUT', body: JSON.stringify(s) });
  }

  async markAllSeen(taskId: string, range: ReviewRange): Promise<number> {
    const res = await this.api.request<{ marked: number }>(`${task(taskId)}/review/seen/all`, {
      method: 'POST',
      body: JSON.stringify({ scope: range.scope, repo: range.repo ?? '', from_seq: range.from_seq ?? 0, to_seq: range.to_seq ?? 0 }),
    });
    return res.marked;
  }

  async comments(taskId: string, status?: CommentStatus): Promise<ReviewComment[]> {
    const res = await this.api.request<{ comments: ReviewComment[] | null }>(
      `${task(taskId)}/review/comments${status ? `?status=${status}` : ''}`,
    );
    return res.comments ?? [];
  }

  addComment(taskId: string, c: NewReviewComment): Promise<ReviewComment> {
    return this.api.request(`${task(taskId)}/review/comments`, { method: 'POST', body: JSON.stringify(c) });
  }

  editComment(id: string, body: string): Promise<ReviewComment> {
    return this.api.request(`/api/review-comments/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify({ body }),
    });
  }

  setCommentStatus(id: string, status: Extract<CommentStatus, 'open' | 'resolved'>): Promise<ReviewComment> {
    return this.api.request(`/api/review-comments/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify({ status }),
    });
  }

  deleteComment(id: string): Promise<void> {
    return this.api.requestNoContent(`/api/review-comments/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  generateGuide(taskId: string): Promise<ChangeGuide> {
    return this.api.request(`${task(taskId)}/review/guide`, { method: 'POST' });
  }

  ci(taskId: string): Promise<ReviewCI> {
    return this.api.request(`${task(taskId)}/review/ci`);
  }

  /** What Approve will do (the delivery preview). */
  delivery(taskId: string): Promise<DeliveryPlan> {
    return this.api.request(`${task(taskId)}/delivery`);
  }
}
