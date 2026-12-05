import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { QuestionSettings, QuestionView } from '../../core/models/question.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { DecisionsStore } from '../../core/state/decisions.store';
import { QuestionsStore } from '../../core/state/questions.store';
import { TicketStore } from '../../core/state/ticket.store';
import { DecisionsAuditLogComponent } from './decisions-audit-log.component';
import { QuestionInsightsComponent } from './question-insights.component';

const NOW = Date.parse('2026-12-02T12:00:00Z');

function makeDecision(over: Partial<QuestionView> & { id: string }): QuestionView {
  const at = new Date(NOW - 120_000).toISOString();
  return {
    sid: `q${over.id}`,
    chat_id: 'chat-1',
    chat_sid: 'cabc12',
    chat_title: 'Implement autonomy',
    ticket_id: 'ticket-1',
    ticket_sid: 'is7v0f',
    project_id: 'proj-1',
    project_name: 'Syre',
    kind: 'question',
    source: 'ask_user',
    prompt: `Decision prompt ${over.id}?`,
    allow_text: true,
    status: 'answered',
    blocked_since: at,
    ask_count: 1,
    created_at: at,
    updated_at: at,
    messages: [],
    options: [
      { id: 'option_1', label: 'Yes', consequence: 'Proceeds', recommended: true },
      { id: 'option_2', label: 'No', consequence: 'Keeps manual' },
    ],
    rationale: 'Agent recommended option',
    answer: {
      option_id: 'option_1',
      label: 'Yes',
      by: { actor: 'system', source: 'autopilot' },
      at,
      delivery: 'tool',
      delivered_at: at,
    },
    delegation: {
      state: 'delivered',
      requested_at: at,
      requested_by: { actor: 'system', source: 'autopilot' },
      auto: true,
      source: 'recommendation',
      autonomy_level: 'full_autopilot',
      option_id: 'option_1',
      label: 'Yes',
      rationale: 'Tests cover this path',
      decided_at: at,
    },
    ...over,
  };
}

async function settle(fixture: { detectChanges(): void; whenStable(): Promise<unknown> }): Promise<void> {
  fixture.detectChanges();
  await fixture.whenStable();
  await new Promise((r) => setTimeout(r, 0));
  fixture.detectChanges();
}

describe('Question autonomy and Decisions Audit Log', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    api = {
      listQuestions: vi.fn(async () => ({ questions: [] })),
      listQuestionDecisions: vi.fn(async () => ({ questions: [] })),
      answerQuestion: vi.fn(async (id: string, body: { option_id?: string; text?: string }) => {
        const at = new Date(NOW).toISOString();
        return makeDecision({
          id,
          status: 'answered',
          updated_at: at,
          answer: {
            option_id: body.option_id,
            label: body.option_id === 'option_2' ? 'No' : undefined,
            text: body.text,
            by: { actor: 'user' },
            at,
            correction: true,
          },
          delegation: {
            state: 'overridden',
            requested_at: at,
            requested_by: { actor: 'system' },
            auto: true,
            source: 'recommendation',
            autonomy_level: 'full_autopilot',
            option_id: 'option_1',
            label: 'Yes',
            rationale: 'Tests cover this path',
            decided_at: at,
          },
        });
      }),
      questionMetrics: vi.fn(async () => ({
        days: 7,
        asked: 4,
        answered: 4,
        answered_with_clarification: 0,
        answered_without_clarification: 4,
        delegated: 3,
        delegation_overrides: 1,
        rejected: 0,
        open: 0,
        median_blocked_seconds: 0,
        p90_blocked_seconds: 5,
        total_blocked_seconds: 10,
        oldest_open_blocked_seconds: 0,
        agents: [],
      })),
      getQuestionSettings: vi.fn(async (): Promise<QuestionSettings> => ({
        autonomy_level: 'manual',
        answer_source: 'recommendation',
        safety_valve_categories: ['risk', 'policy'],
        auto_delegate: [],
        delegation_grace_seconds: 600,
        auto_permission_timeout_seconds: 90,
      })),
      putQuestionSettings: vi.fn(async (s: QuestionSettings) => s),
      updateProject: vi.fn(async (id: string, patch: Record<string, unknown>) => ({
        id,
        sid: 'p1',
        name: 'Syre',
        is_default: true,
        ...patch,
      })),
    };
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: ApiClientService, useValue: api }],
    });
  });

  it('keeps Level 2 full_autopilot questions out of Decisions and removes committed auto-answers immediately', () => {
    const qStore = TestBed.inject(QuestionsStore);
    const dec = TestBed.inject(DecisionsStore);

    // Silent Level 2 delegated question waiting on orchestrator fallback never enters Decisions.
    qStore.apply(
      makeDecision({
        id: 'lvl2-wait',
        status: 'delegated',
        answer: undefined,
        delegation: {
          state: 'pending',
          requested_at: new Date(NOW).toISOString(),
          requested_by: { actor: 'system' },
          auto: true,
          source: 'orchestrator',
          autonomy_level: 'full_autopilot',
        },
      }),
    );
    expect(qStore.pending().length).toBe(0);
    expect(dec.entries().length).toBe(0);

    // Level 1 auto_override question enters Decisions during grace, then leaves pending entries immediately when committed.
    const lvl1 = makeDecision({
      id: 'lvl1-grace',
      status: 'delegated',
      answer: undefined,
      delegation: {
        state: 'decided',
        requested_at: new Date(NOW).toISOString(),
        requested_by: { actor: 'system' },
        auto: true,
        source: 'recommendation',
        autonomy_level: 'auto_override',
        option_id: 'option_1',
        label: 'Yes',
        rationale: 'Safe default',
        decided_at: new Date(NOW).toISOString(),
        deliver_at: new Date(NOW + 30_000).toISOString(),
      },
    });
    qStore.apply(lvl1);
    expect(qStore.pending().map((x) => x.id)).toEqual(['lvl1-grace']);
    expect(dec.entries().length).toBe(1);

    // Commit it -> immediately leaves pending Decisions entries and appears in recentDecided.
    qStore.apply(makeDecision({ id: 'lvl1-grace', status: 'answered' }));
    expect(qStore.pending().length).toBe(0);
    expect(dec.entries().length).toBe(0);
    expect(dec.recentDecided().map((e) => e.key)).toEqual(['q:lvl1-grace']);
    expect(dec.recentDecided()[0].ownership).toBe('decided');
  });

  it('renders Decisions Audit Log rows and supports filtering, navigation, and one-click override', async () => {
    const d1 = makeDecision({ id: 'd1', prompt: 'Use recommendation for migration?' });
    const d2 = makeDecision({
      id: 'd2',
      prompt: 'Approve test run?',
      status: 'delegated',
      answer: undefined,
      delegation: {
        state: 'decided',
        requested_at: new Date(NOW - 5_000).toISOString(),
        requested_by: { actor: 'system' },
        auto: true,
        source: 'orchestrator',
        autonomy_level: 'auto_override',
        option_id: 'option_1',
        label: 'Yes',
        rationale: 'Orchestrator approved',
        decided_at: new Date(NOW - 5_000).toISOString(),
        deliver_at: new Date(NOW + 25_000).toISOString(),
      },
    });
    api['listQuestionDecisions'].mockResolvedValue({ questions: [d1, d2] });
    TestBed.inject(TicketStore).tickets.set([
      { id: 'ticket-s7v0f', sid: 'is7v0f', slug: 'schema-migration', project_id: 'p1', kind: 'feature', title: 'Schema migration', acceptance: [], labels: [], priority: 'P2', status: 'running', created_at: '', updated_at: '' },
    ]);

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, 'navigate').mockResolvedValue(true);

    const fixture = TestBed.createComponent(DecisionsAuditLogComponent);
    const navigatedSpy = vi.fn();
    fixture.componentInstance.navigated.subscribe(navigatedSpy);
    await settle(fixture);

    const root = fixture.nativeElement as HTMLElement;
    const rows = root.querySelectorAll('[data-testid="decision-row"]');
    expect(rows.length).toBe(2);
    expect(root.textContent).toContain('Use recommendation for migration?');
    expect(root.textContent).toContain('Tests cover this path');
    expect(root.textContent).toContain('Yes');

    // Filter to pending grace only.
    (root.querySelector('[data-testid="decisions-filter-pending"]') as HTMLButtonElement).click();
    await settle(fixture);
    expect(root.querySelectorAll('[data-testid="decision-row"]').length).toBe(1);

    // Back to all and click session & ticket links.
    (root.querySelector('[data-testid="decisions-filter-all"]') as HTMLButtonElement).click();
    await settle(fixture);
    (root.querySelector('[data-testid="decision-session-link"]') as HTMLButtonElement).click();
    expect(navSpy).toHaveBeenCalledWith(['/work', 'cabc12']);
    expect(navigatedSpy).toHaveBeenCalled();

    // The ticket shows as people know it (<ID>-<slug>), through the shared ticket ID component.
    expect(root.querySelector('[data-testid="decision-ticket-id"]')?.textContent?.trim()).toBe('IS7V0F-schema-migration');
    (root.querySelector('[data-testid="decision-ticket-link"]') as HTMLButtonElement).click();
    expect(navSpy).toHaveBeenCalledWith(['/plan', 'is7v0f']);

    // One-click Override / Send Correction on d1.
    const d1Row = root.querySelector('[data-question="qd1"]') as HTMLElement;
    (d1Row.querySelector('[data-testid="decision-override-btn"]') as HTMLButtonElement).click();
    await settle(fixture);
    const altBtn = d1Row.querySelector('[data-testid="decision-override-option-option_2"]') as HTMLButtonElement;
    expect(altBtn).toBeTruthy();
    altBtn.click();
    await settle(fixture);

    expect(api['answerQuestion']).toHaveBeenCalledWith('d1', { option_id: 'option_2' });
    expect(d1Row.getAttribute('data-decision-state')).toBe('overridden');
    expect(d1Row.textContent).toContain('Overridden to “No”');
  });

  it('saves global autonomy level, answer source, safety valves, and per-project overrides in QuestionInsightsComponent', async () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertProject({
      id: 'proj-1',
      sid: 'p1',
      name: 'Syre',
      is_default: true,
      created_at: new Date(NOW).toISOString(),
    });

    const fixture = TestBed.createComponent(QuestionInsightsComponent);
    await settle(fixture);
    const root = fixture.nativeElement as HTMLElement;

    // Verify default Auto permission countdown preset (90s) and switching to Off (0) and 5m (300).
    expect(root.querySelector('[data-testid="auto-perm-timeout-label"]')?.textContent?.trim()).toBe('90s (default)');
    (root.querySelector('[data-testid="auto-perm-preset-0"]') as HTMLButtonElement).click();
    await settle(fixture);
    expect(api['putQuestionSettings']).toHaveBeenCalledWith(
      expect.objectContaining({ auto_permission_timeout_seconds: 0 }),
    );
    expect(root.querySelector('[data-testid="auto-perm-timeout-label"]')?.textContent?.trim()).toBe('Off');

    (root.querySelector('[data-testid="auto-perm-preset-300"]') as HTMLButtonElement).click();
    await settle(fixture);
    expect(api['putQuestionSettings']).toHaveBeenCalledWith(
      expect.objectContaining({ auto_permission_timeout_seconds: 300 }),
    );
    expect(root.querySelector('[data-testid="auto-perm-timeout-label"]')?.textContent?.trim()).toBe('5m');

    // Verify default 10m (600s) Question Autopilot grace period and updating it.
    const graceInput = root.querySelector('[data-testid="delegation-grace"]') as HTMLInputElement;
    expect(graceInput.value).toBe('600');
    expect(graceInput.placeholder).toBe('600');
    graceInput.value = '300';
    graceInput.dispatchEvent(new Event('change'));
    await settle(fixture);
    expect(api['putQuestionSettings']).toHaveBeenCalledWith(
      expect.objectContaining({ delegation_grace_seconds: 300 }),
    );

    // Switch global autonomy to Level 2 (full_autopilot).
    const lvl2Radio = root.querySelector('[data-testid="autonomy-level-full_autopilot"]') as HTMLInputElement;
    lvl2Radio.checked = true;
    lvl2Radio.dispatchEvent(new Event('change'));
    await settle(fixture);
    expect(api['putQuestionSettings']).toHaveBeenCalledWith(
      expect.objectContaining({ autonomy_level: 'full_autopilot' }),
    );

    // Toggle safety valve "scope" on.
    const scopeBox = root.querySelector('[data-testid="safety-valve-scope"]') as HTMLInputElement;
    scopeBox.checked = true;
    scopeBox.dispatchEvent(new Event('change'));
    await settle(fixture);
    expect(api['putQuestionSettings']).toHaveBeenCalledWith(
      expect.objectContaining({ safety_valve_categories: ['risk', 'policy', 'scope'] }),
    );

    // Set per-project override.
    const projSel = root.querySelector('[data-testid="project-autonomy-p1"]') as HTMLSelectElement;
    projSel.value = 'auto_override';
    projSel.dispatchEvent(new Event('change'));
    await settle(fixture);
    expect(api['updateProject']).toHaveBeenCalledWith('proj-1', {
      autonomy: { question_autonomy: 'auto_override' },
    });
  });
});
