import { TestBed } from '@angular/core/testing';
import { SessionTokenMeterComponent } from './session-token-meter.component';
import { formatTokens, sessionTokenSummary, tokensFromChat } from './token-format';
import { ChatSession } from '../core/models/syre.models';

describe('token-format & SessionTokenMeterComponent', () => {
  it('formats token counts compactly', () => {
    expect(formatTokens(0)).toBe('0');
    expect(formatTokens(undefined)).toBe('0');
    expect(formatTokens(340)).toBe('340');
    expect(formatTokens(1_200)).toBe('1.2k');
    expect(formatTokens(2_500_000)).toBe('2.5M');
  });

  it('hides summary when both total input and output are zero', () => {
    expect(sessionTokenSummary(null)).toBeNull();
    expect(sessionTokenSummary({ input: 0, output: 0 })).toBeNull();
    expect(tokensFromChat({ id: 'c1', sid: 'c-1', title: 't', provider: '', model: '', created_at: '', updated_at: '', backend: 'agent' })).toBeNull();
  });

  it('combines uncached and cached input into total input with breakdown tooltip', () => {
    const s = sessionTokenSummary({ input: 450, cacheRead: 11_500, cacheCreate: 500, output: 3_120 });
    expect(s).not.toBeNull();
    expect(s!.label).toBe('12.4k in · 3.1k out');
    expect(s!.tooltip).toContain('12,450');
    expect(s!.tooltip).toContain('450 uncached');
    expect(s!.tooltip).toContain('11,500 cache read');
    expect(s!.tooltip).toContain('500 cache write');
    expect(s!.tooltip).toContain('3,120');
  });

  it('prefixes truncated observed totals with ≥ and notes partial transcript', () => {
    const s = sessionTokenSummary({ input: 2_000, output: 500, truncated: true });
    expect(s!.label).toBe('≥2.0k in · ≥500 out');
    expect(s!.tooltip).toContain('partial transcript');
  });

  it('renders nothing when totals are null/zero and renders meter when non-zero', () => {
    TestBed.configureTestingModule({ imports: [SessionTokenMeterComponent] });
    const fixture = TestBed.createComponent(SessionTokenMeterComponent);
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('[data-testid="session-token-meter"]')).toBeNull();

    const chat: ChatSession = {
      id: 'c1',
      sid: 'c-1',
      title: 'Test',
      provider: '',
      model: '',
      created_at: '',
      updated_at: '',
      backend: 'agent',
      input_tokens: 500,
      cache_read_tokens: 2000,
      output_tokens: 300,
    };
    fixture.componentRef.setInput('totals', tokensFromChat(chat));
    fixture.detectChanges();
    const el = fixture.nativeElement.querySelector('[data-testid="session-token-meter"]');
    expect(el?.textContent?.trim()).toBe('2.5k in · 300 out');
  });
});
