import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AutopilotPolicyBundle } from '../../core/models/autopilot-policy.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { AutopilotPolicySettingsComponent } from './autopilot-policy-settings.component';

function makeDefaultBundle(overrides: Partial<AutopilotPolicyBundle> = {}): AutopilotPolicyBundle {
  return {
    scope: 'fleet',
    dispatch_unit: 'epic',
    epic_affinity: true,
    routing_policy: {
      stages: {
        implement: [
          {
            name: 'default-impl',
            strategy: 'priority_order',
            on_exhaustion: 'fallback_to_next',
            pool: [{ agent: 'claude', model: 'opus', effort: 'high' }],
          },
        ],
      },
    },
    recovery_policy: {
      ladders: {
        verify: [{ action: 'retry_same', max_attempts: 2 }, { action: 'escalate_to_decisions' }],
        agent_error: [{ action: 'retry_same', max_attempts: 2 }, { action: 'escalate_to_decisions' }],
        timeout: [{ action: 'migrate_machine' }, { action: 'escalate_to_decisions' }],
        oom: [{ action: 'migrate_machine' }, { action: 'escalate_to_decisions' }],
        disk_full: [{ action: 'migrate_machine' }, { action: 'escalate_to_decisions' }],
        usage_limit: [{ action: 'switch_model_or_agent' }, { action: 'retry_same', max_attempts: 1 }],
        rate_limit: [{ action: 'switch_model_or_agent' }, { action: 'retry_same', max_attempts: 1 }],
        auth: [{ action: 'escalate_to_decisions' }],
        model: [{ action: 'escalate_to_decisions' }],
        not_installed: [{ action: 'escalate_to_decisions' }],
        missing_tool: [{ action: 'escalate_to_decisions' }],
      },
    },
    question_settings: {
      autonomy_level: 'manual',
      answer_source: 'recommendation',
      safety_valve_categories: ['risk', 'policy'],
      category_routes: {
        implementation: 'local_recommendation',
        tooling: 'local_recommendation',
        testing: 'local_recommendation',
        routine: 'local_recommendation',
        architecture: 'orchestrator',
        product: 'human_only',
        risk: 'human_only',
        policy: 'human_only',
      },
      auto_answer_hard_to_reverse: false,
      auto_delegate: [],
      delegation_grace_seconds: 600,
      auto_permission_timeout_seconds: 90,
    },
    ...overrides,
  };
}

describe('AutopilotPolicySettingsComponent', () => {
  let getAutopilotPolicy: ReturnType<typeof vi.fn>;
  let putAutopilotPolicy: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    getAutopilotPolicy = vi.fn(async () => makeDefaultBundle());
    putAutopilotPolicy = vi.fn(async (u) => makeDefaultBundle({ ...u }));
    TestBed.configureTestingModule({
      providers: [
        { provide: ApiClientService, useValue: { getAutopilotPolicy, putAutopilotPolicy } },
        {
          provide: FleetStore,
          useValue: {
            projects: signal([
              { id: 'p-1', sid: 'pr-1', name: 'Syre' },
              { id: 'p-2', sid: 'pr-2', name: 'KanArtist' },
            ]),
          },
        },
      ],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  async function render() {
    const fixture = TestBed.createComponent(AutopilotPolicySettingsComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture;
  }

  it('loads fleet policy and renders Track 1 controls by default', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;

    expect(getAutopilotPolicy).toHaveBeenCalledWith(undefined);
    expect(root.querySelector('[data-testid="track1-panel"]')).toBeTruthy();
    expect(root.querySelector('[data-testid="track2-panel"]')).toBeNull();

    const unitSelect = root.querySelector<HTMLSelectElement>('[data-testid="policy-dispatch-unit"]')!;
    expect(unitSelect.value).toBe('epic');
    const affinity = root.querySelector<HTMLInputElement>('[data-testid="policy-epic-affinity"]')!;
    expect(affinity.checked).toBe(true);
    expect(root.querySelector('[data-testid="recovery-category-oom"]')).toBeTruthy();
    expect(root.querySelector('[data-testid="recovery-category-verify"]')).toBeTruthy();
  });

  it('switches to Track 2 Decisions tab and edits decision controls', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;

    root.querySelector<HTMLButtonElement>('[data-testid="tab-track2"]')!.click();
    fixture.detectChanges();

    expect(root.querySelector('[data-testid="track2-panel"]')).toBeTruthy();
    expect(root.querySelector('[data-testid="track1-panel"]')).toBeNull();

    // Select auto_override, 60s permission countdown, hard-to-reverse toggle, architecture -> human_only
    root.querySelector<HTMLInputElement>('[data-testid="ap-autonomy-auto_override"]')!.click();
    root.querySelector<HTMLButtonElement>('[data-testid="ap-perm-timeout-60"]')!.click();
    const htr = root.querySelector<HTMLInputElement>('[data-testid="ap-auto-answer-hard-to-reverse"]')!;
    htr.click();
    const archSelect = root.querySelector<HTMLSelectElement>('[data-testid="ap-route-architecture"]')!;
    archSelect.value = 'human_only';
    archSelect.dispatchEvent(new Event('change'));
    fixture.detectChanges();

    root.querySelector<HTMLButtonElement>('[data-testid="policy-save-btn"]')!.click();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(putAutopilotPolicy).toHaveBeenCalledTimes(1);
    const [payload, pid] = putAutopilotPolicy.mock.calls[0];
    expect(pid).toBeUndefined();
    expect(payload.question_settings.autonomy_level).toBe('auto_override');
    expect(payload.question_settings.auto_permission_timeout_seconds).toBe(60);
    expect(payload.question_settings.auto_answer_hard_to_reverse).toBe(true);
    expect(payload.question_settings.category_routes.architecture).toBe('human_only');
  });

  it('edits Track 1 routing rules and recovery ladders and saves', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;

    // Change dispatch_unit to ticket and add a step to verify recovery ladder
    const unitSelect = root.querySelector<HTMLSelectElement>('[data-testid="policy-dispatch-unit"]')!;
    unitSelect.value = 'ticket';
    unitSelect.dispatchEvent(new Event('change'));

    root.querySelector<HTMLButtonElement>('[data-testid="recovery-add-step-verify"]')!.click();
    fixture.detectChanges();

    root.querySelector<HTMLButtonElement>('[data-testid="policy-save-btn"]')!.click();
    await fixture.whenStable();

    expect(putAutopilotPolicy).toHaveBeenCalledTimes(1);
    const [payload] = putAutopilotPolicy.mock.calls[0];
    expect(payload.dispatch_unit).toBe('ticket');
    expect(payload.recovery_policy.ladders.verify.length).toBe(3);
  });

  it('reloads policy when switching scope to a project', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;

    const scopeSelect = root.querySelector<HTMLSelectElement>('[data-testid="policy-scope-select"]')!;
    scopeSelect.value = 'p-1';
    scopeSelect.dispatchEvent(new Event('change'));
    await fixture.whenStable();

    expect(getAutopilotPolicy).toHaveBeenLastCalledWith('p-1');
  });

  it('exports declarative JSON and validates JSON on import', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;

    // Export
    root.querySelector<HTMLButtonElement>('[data-testid="policy-export-btn"]')!.click();
    fixture.detectChanges();
    const textarea = root.querySelector<HTMLTextAreaElement>('[data-testid="policy-json-textarea"]')!;
    const exported = JSON.parse(textarea.value);
    expect(exported.dispatch_unit).toBe('epic');
    expect(exported.question_settings.delegation_grace_seconds).toBe(600);

    // Import invalid JSON -> shows error, does not call API
    root.querySelector<HTMLButtonElement>('[data-testid="policy-import-btn"]')!.click();
    fixture.detectChanges();
    const importBox = root.querySelector<HTMLTextAreaElement>('[data-testid="policy-json-textarea"]')!;
    importBox.value = '{bad json';
    importBox.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    root.querySelector<HTMLButtonElement>('[data-testid="policy-apply-import-btn"]')!.click();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(putAutopilotPolicy).not.toHaveBeenCalled();
    expect(root.querySelector('[data-testid="policy-error"]')?.textContent).toContain('Invalid JSON');

    // Import valid JSON -> calls putAutopilotPolicy
    importBox.value = JSON.stringify({ dispatch_unit: 'initiative', epic_affinity: false });
    importBox.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    root.querySelector<HTMLButtonElement>('[data-testid="policy-apply-import-btn"]')!.click();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(putAutopilotPolicy).toHaveBeenCalledWith({ dispatch_unit: 'initiative', epic_affinity: false }, undefined);
    expect(root.querySelector('[data-testid="policy-notice"]')?.textContent).toContain('imported');
  });
});
