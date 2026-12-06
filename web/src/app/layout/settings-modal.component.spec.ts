import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from '../core/services/api-client.service';
import { AuthService } from '../core/services/auth.service';
import {
  ACTIVITY_DISPLAY_STORAGE_KEY,
  ChatActivityPreferenceService,
} from '../core/services/chat-activity-preference.service';
import { SettingsModalComponent } from './settings-modal.component';

/**
 * Settings on desktop (SYR-KD02Y): a left section nav beside one scrolling column. Every
 * nav entry lands on a section, the nav follows clicks and the focusSection deep link,
 * and the nav is hidden below md so phones keep the single column.
 */
describe('SettingsModalComponent layout', () => {
  beforeEach(() => {
    // The sections' own API calls fail (each section shows its error); getPeople names an
    // owner so "Your name" (and its nav entry) shows.
    const api = new Proxy(
      {
        getSettings: vi.fn(async () => ({})),
        getPeople: vi.fn(async () => ({ people: [], owner: 'octo' })),
      } as Record<string, unknown>,
      { get: (t, k: string) => t[k] ?? (t[k] = vi.fn(async () => Promise.reject(new Error('offline')))) },
    );
    TestBed.configureTestingModule({
      providers: [
        { provide: ApiClientService, useValue: api },
        { provide: AuthService, useValue: { provider: signal(''), model: signal(''), user: signal('tester'), authRequired: signal(false) } },
      ],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  async function render(focus: 'forges' | 'orchestrator' | null = null) {
    const fixture = TestBed.createComponent(SettingsModalComponent);
    fixture.componentRef.setInput('focusSection', focus);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture;
  }

  it('every nav entry names a section in the column, in order', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const nav = root.querySelector('[data-testid="settings-nav"]')!;
    expect(nav.getAttribute('aria-label')).toBe('Settings sections');
    // Hidden below md: phones keep the single scrolling column.
    expect(nav.classList).toContain('hidden');
    expect(nav.classList).toContain('md:block');

    const ids = Array.from(nav.querySelectorAll<HTMLButtonElement>('button')).map((b) => b.dataset['section']!);
    expect(ids).toEqual(['appearance', 'session', 'delivery', 'forges', 'credentials', 'agent-profiles', 'devices', 'orchestrator', 'name', 'workspace', 'autopilot', 'policy', 'environments', 'shells', 'editor', 'storage', 'llm', 'questions', 'security', 'updates']);
    const column = root.querySelector('[data-testid="settings-sections"]')!;
    const els = ids.map((id) => column.querySelector(`#settings-${id}`));
    els.forEach((el, i) => expect(el, ids[i]).toBeTruthy());
    for (let i = 1; i < els.length; i++) {
      expect(els[i - 1]!.compareDocumentPosition(els[i]!) & Node.DOCUMENT_POSITION_FOLLOWING, ids[i]).toBeTruthy();
    }
    // Wide enough for the long delivery labels: the panel grows past max-w-lg on desktop.
    const panel = root.querySelector('.sy-modal')!;
    expect(panel.className).toMatch(/\blg:max-w-5xl\b/);
    expect(panel.className).toMatch(/\bmax-w-lg\b/);
    fixture.nativeElement.remove();
  });

  it('a nav click marks its section current and moves focus into it', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const scroll = vi.fn();
    const target = root.querySelector<HTMLElement>('#settings-storage')!;
    target.scrollIntoView = scroll;

    expect(root.querySelector('[aria-current="true"]')?.getAttribute('data-section')).toBe('appearance');
    root.querySelector<HTMLButtonElement>('[data-section="storage"]')!.click();
    fixture.detectChanges();

    expect(scroll).toHaveBeenCalled();
    expect(root.querySelector('[aria-current="true"]')?.getAttribute('data-section')).toBe('storage');
    expect(document.activeElement).toBe(target);
    fixture.nativeElement.remove();
  });

  it('the forges deep link scrolls to Forges and marks it current', async () => {
    // jsdom has no scrollIntoView.
    const scroll = vi.fn();
    HTMLElement.prototype.scrollIntoView = scroll;
    const fixture = await render('forges');
    await new Promise((r) => queueMicrotask(() => r(null)));
    fixture.detectChanges();
    const root = fixture.nativeElement as HTMLElement;
    expect(scroll.mock.contexts).toContain(root.querySelector('#settings-forges'));
    expect(root.querySelector('[aria-current="true"]')?.getAttribute('data-section')).toBe('forges');
    delete (HTMLElement.prototype as Partial<HTMLElement>).scrollIntoView;
    fixture.nativeElement.remove();
  });

  it('shows a prominent theme toggle defaulting to Dark and switching Light/System immediately', async () => {
    localStorage.clear();
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const toggle = root.querySelector('[data-testid="theme-toggle"]')!;
    expect(toggle.getAttribute('role')).toBe('radiogroup');

    const systemBtn = toggle.querySelector<HTMLButtonElement>('[data-theme-option="system"]')!;
    const lightBtn = toggle.querySelector<HTMLButtonElement>('[data-theme-option="light"]')!;
    const darkBtn = toggle.querySelector<HTMLButtonElement>('[data-theme-option="dark"]')!;

    expect(darkBtn.getAttribute('aria-checked')).toBe('true');

    lightBtn.click();
    fixture.detectChanges();
    expect(lightBtn.getAttribute('aria-checked')).toBe('true');
    expect(document.documentElement.dataset['theme']).toBe('light');

    systemBtn.click();
    fixture.detectChanges();
    expect(systemBtn.getAttribute('aria-checked')).toBe('true');

    darkBtn.click();
    fixture.detectChanges();
    expect(darkBtn.getAttribute('aria-checked')).toBe('true');
    expect(document.documentElement.dataset['theme']).toBe('dark');
    localStorage.clear();
    fixture.nativeElement.remove();
  });

  it('defaults chat font size to 14px, saves changes, and updates --sy-chat-font-size', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    api['updateSettings'] = vi.fn(async (payload: Record<string, unknown>) => ({ ...payload, llm_api_key_set: false }));

    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const slider = root.querySelector<HTMLInputElement>('[data-testid="settings-chat-font-size"]')!;
    expect(slider).toBeTruthy();
    expect(slider.value).toBe('14');
    expect(document.documentElement.style.getPropertyValue('--sy-chat-font-size')).toBe('14');

    slider.value = '17';
    slider.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(fixture.componentInstance.chatFontSize()).toBe(17);

    await fixture.componentInstance.save();
    fixture.detectChanges();
    expect(api['updateSettings']).toHaveBeenCalledWith(expect.objectContaining({ chat_font_size: 17 }));
    expect(document.documentElement.style.getPropertyValue('--sy-chat-font-size')).toBe('17');

    fixture.nativeElement.remove();
  });

  it('switches chat activity display between Live preview and Compact immediately and persists locally', async () => {
    localStorage.clear();
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const prefs = TestBed.inject(ChatActivityPreferenceService);
    const group = root.querySelector('[data-testid="activity-display-toggle"]')!;
    expect(group.getAttribute('role')).toBe('radiogroup');

    const previewBtn = group.querySelector<HTMLButtonElement>('[data-activity-option="preview"]')!;
    const compactBtn = group.querySelector<HTMLButtonElement>('[data-activity-option="compact"]')!;
    expect(previewBtn.getAttribute('aria-checked')).toBe('true');
    expect(compactBtn.getAttribute('aria-checked')).toBe('false');

    compactBtn.click();
    fixture.detectChanges();
    expect(compactBtn.getAttribute('aria-checked')).toBe('true');
    expect(prefs.mode()).toBe('compact');
    expect(localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY)).toBe('compact');

    previewBtn.click();
    fixture.detectChanges();
    expect(previewBtn.getAttribute('aria-checked')).toBe('true');
    expect(prefs.mode()).toBe('preview');
    expect(localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY)).toBe('preview');

    localStorage.clear();
    fixture.nativeElement.remove();
  });

  function saveButton(root: HTMLElement): HTMLButtonElement {
    return root.querySelector<HTMLButtonElement>('[data-testid="settings-save"]')!;
  }

  it('keeps Save disabled while settings are loading and once loaded unchanged', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    let resolveSettings!: (v: Record<string, unknown>) => void;
    api['getSettings'] = vi.fn(() => new Promise<Record<string, unknown>>((r) => (resolveSettings = r)));

    const fixture = TestBed.createComponent(SettingsModalComponent);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();

    const root = fixture.nativeElement as HTMLElement;
    expect(saveButton(root).disabled).toBe(true);

    resolveSettings({});
    await fixture.whenStable();
    fixture.detectChanges();

    expect(saveButton(root).disabled).toBe(true);
    expect(fixture.componentInstance.dirty()).toBe(false);
    fixture.nativeElement.remove();
  });

  it('keeps Save disabled when loading settings fails and ignores edits or submit', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    api['getSettings'] = vi.fn(async () => {
      throw new Error('hub unreachable');
    });
    api['updateSettings'] = vi.fn(async () => ({}));

    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;

    expect(saveButton(root).disabled).toBe(true);

    fixture.componentInstance.chatFontSize.set(18);
    fixture.componentInstance.myName.set('Alice');
    fixture.detectChanges();

    expect(saveButton(root).disabled).toBe(true);
    await fixture.componentInstance.save();
    expect(api['updateSettings']).not.toHaveBeenCalled();

    fixture.nativeElement.remove();
  });

  it('does not call updateSettings when submitting an unchanged form', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    api['updateSettings'] = vi.fn(async () => ({}));

    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;

    expect(saveButton(root).disabled).toBe(true);
    root.querySelector('form')!.dispatchEvent(new Event('submit'));
    await fixture.whenStable();
    await fixture.componentInstance.save();

    expect(api['updateSettings']).not.toHaveBeenCalled();
    fixture.nativeElement.remove();
  });

  it('enables Save on hub setting changes (including non-NgForm controls) and disables again on revert', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    api['getSettings'] = vi.fn(async () => ({
      orchestrator_worker_id: 'w-remote',
      workspace_folder: 'work',
      branch_template: '{type}/{slug}',
      llm_api_key_set: true,
    }));
    api['getPeople'] = vi.fn(async () => ({
      owner: 'octo',
      people: [{ login: 'octo', override: 'Octocat', display_name: 'Octocat' }],
    }));

    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const btn = saveButton(root);
    const comp = fixture.componentInstance;

    expect(btn.disabled).toBe(true);

    // Display name input (bypasses NgForm)
    const nameInput = root.querySelector<HTMLInputElement>('[data-testid="settings-display-name"]')!;
    nameInput.value = 'Ada';
    nameInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    nameInput.value = 'Octocat';
    nameInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    // Workspace folder (custom component bypassing NgForm)
    comp.workspaceFolder.set('projects');
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    comp.workspaceFolder.set('work');
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    // Branch template (custom component bypassing NgForm)
    comp.branchTemplate.set('feat/{slug}');
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    comp.branchTemplate.set('{type}/{slug}');
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    // "Use the hub's machine" button (bypasses NgForm)
    root.querySelector<HTMLButtonElement>('[data-testid="orchestrator-host-default"]')!.click();
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    comp.orchestratorHost.set('w-remote');
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    // Typing an API key enables Save; clearing the input reverts it
    const keyInput = root.querySelector<HTMLInputElement>('#settings-modal-api-key')!;
    keyInput.value = 'sk-new-secret';
    keyInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    keyInput.value = '';
    keyInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    // Clicking the clear-key link enables Save
    const clearBtn = Array.from(root.querySelectorAll<HTMLButtonElement>('#settings-llm button')).find(
      (b) => b.textContent?.trim() === 'Clear',
    )!;
    clearBtn.click();
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    fixture.nativeElement.remove();
  });

  it('disables Save after saving, rebases to hub response, and clears savedNotice on next edit', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    api['getSettings'] = vi.fn(async () => ({
      llm_provider: 'openai',
      llm_model: 'gpt-4o',
      llm_api_key_set: true,
      workspace_folder: 'work',
    }));
    api['updateSettings'] = vi.fn(async (payload: Record<string, unknown>) => ({
      ...payload,
      workspace_folder: 'normalized-work',
      llm_api_key_set: false,
    }));

    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const comp = fixture.componentInstance;
    const btn = saveButton(root);

    expect(btn.disabled).toBe(true);

    // Edit workspace folder and clear API key
    comp.workspaceFolder.set('custom-work');
    comp.clearKey();
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    await comp.save();
    fixture.detectChanges();

    expect(api['updateSettings']).toHaveBeenCalledWith(
      expect.objectContaining({ workspace_folder: 'custom-work', clear_api_key: true }),
    );
    expect(comp.workspaceFolder()).toBe('normalized-work');
    expect(comp.apiKey()).toBe('');
    expect(comp.clearApiKey()).toBe(false);
    expect(comp.savedNotice()).toBe(true);
    expect(root.textContent).toContain('Settings saved and applied.');
    expect(btn.disabled).toBe(true);

    // Reverting to pre-save value is dirty because baseline now reflects hub's response ('normalized-work')
    comp.workspaceFolder.set('work');
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);
    expect(comp.savedNotice()).toBe(false);
    expect(root.textContent).not.toContain('Settings saved and applied.');

    // Setting back to hub's saved value disables Save again
    comp.workspaceFolder.set('normalized-work');
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    fixture.nativeElement.remove();
  });

  it('disables Save after saving an API key or display name change', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    api['getPeople'] = vi.fn(async () => ({
      owner: 'octo',
      people: [{ login: 'octo', override: '', display_name: 'Octo' }],
    }));
    api['updateSettings'] = vi.fn(async (payload: Record<string, unknown>) => ({
      ...payload,
      llm_api_key_set: true,
    }));
    api['setMyName'] = vi.fn(async (display_name: string) => ({
      login: 'octo',
      override: display_name,
      display_name,
    }));

    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const comp = fixture.componentInstance;
    const btn = saveButton(root);

    expect(btn.disabled).toBe(true);

    const keyInput = root.querySelector<HTMLInputElement>('#settings-modal-api-key')!;
    keyInput.value = 'sk-fresh-key';
    keyInput.dispatchEvent(new Event('input'));
    const nameInput = root.querySelector<HTMLInputElement>('[data-testid="settings-display-name"]')!;
    nameInput.value = '  Grace  ';
    nameInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(btn.disabled).toBe(false);

    await comp.save();
    fixture.detectChanges();

    expect(api['updateSettings']).toHaveBeenCalledWith(expect.objectContaining({ llm_api_key: 'sk-fresh-key' }));
    expect(api['setMyName']).toHaveBeenCalledWith('Grace');
    expect(comp.apiKey()).toBe('');
    expect(comp.apiKeySet()).toBe(true);
    expect(comp.myName()).toBe('Grace');
    expect(btn.disabled).toBe(true);

    fixture.nativeElement.remove();
  });

  it('does not enable Save when switching theme or chat activity display', async () => {
    localStorage.clear();
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const btn = saveButton(root);

    expect(btn.disabled).toBe(true);

    root.querySelector<HTMLButtonElement>('[data-theme-option="light"]')!.click();
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    root.querySelector<HTMLButtonElement>('[data-activity-option="compact"]')!.click();
    fixture.detectChanges();
    expect(btn.disabled).toBe(true);

    localStorage.clear();
    fixture.nativeElement.remove();
  });
});
