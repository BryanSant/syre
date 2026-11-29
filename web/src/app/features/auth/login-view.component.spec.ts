import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from '../../core/services/api-client.service';
import { AuthService } from '../../core/services/auth.service';
import { isLoopbackHost, thisMachine } from './device-name';
import { HINT_AFTER_MS, LoginViewComponent, PAGE_HOSTNAME } from './login-view.component';

// SYR-RAA5X: signed out on this machine's own hub, the page offers the launcher.

function render(hostname: string, getMe = vi.fn(async () => ({ authenticated: false }))) {
  TestBed.configureTestingModule({
    imports: [LoginViewComponent],
    providers: [
      { provide: PAGE_HOSTNAME, useValue: hostname },
      { provide: ApiClientService, useValue: { getMe, setUnauthorizedHandler: () => {} } },
    ],
  });
  const fixture = TestBed.createComponent(LoginViewComponent);
  const opened: string[] = [];
  fixture.componentInstance.navigate = (url) => opened.push(url);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const q = (id: string) => el.querySelector(`[data-testid="${id}"]`) as HTMLElement | null;
  return { fixture, el, q, opened, getMe };
}

describe('login view', () => {
  afterEach(() => {
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  for (const host of ['127.0.0.1', 'localhost', '[::1]']) {
    it(`offers Sign in on this machine on ${host}, with the code one click away`, () => {
      const { el, q, fixture } = render(host);
      const button = q('sign-in-here');
      expect(button?.textContent).toContain('Sign in on');
      expect(el.querySelector('#pair-code')).toBeNull();
      expect(el.querySelector('#token')).toBeNull();

      q('use-code')!.click();
      fixture.detectChanges();
      expect(q('sign-in-here')).toBeNull();
      expect(el.querySelector('#pair-code')).not.toBeNull();
      expect(el.textContent).toContain('Use recovery key');
    });

    it(`keeps the recovery key one click away on ${host}`, () => {
      const { el, fixture } = render(host);
      const recovery = [...el.querySelectorAll('button')].find((b) =>
        b.textContent?.includes('Use recovery key'),
      );
      recovery!.click();
      fixture.detectChanges();
      expect(el.querySelector('#token')).not.toBeNull();
      expect(el.querySelector('#pair-code')).not.toBeNull();
    });
  }

  for (const host of ['192.168.1.5', 'hub.example.ts.net', 'mac.local', '10.0.0.2']) {
    it(`is unchanged off loopback (${host})`, () => {
      const { el, q } = render(host);
      expect(q('sign-in-here')).toBeNull();
      expect(q('use-code')).toBeNull();
      expect(el.querySelector('#pair-code')).not.toBeNull();
      expect(el.textContent).toContain('Use recovery key');
    });
  }

  it('opens syre://open on a click, never by itself, and hints when nothing happens', async () => {
    vi.useFakeTimers();
    const { q, opened, fixture } = render('127.0.0.1');
    await vi.advanceTimersByTimeAsync(10_000);
    expect(opened).toEqual([]);

    q('sign-in-here')!.click();
    expect(opened).toEqual(['syre://open']);
    fixture.detectChanges();
    expect(q('launch-hint')).toBeNull();
    await vi.advanceTimersByTimeAsync(HINT_AFTER_MS + 10);
    fixture.detectChanges();
    expect(q('launch-hint')?.textContent).toContain('syre open');
  });

  it('notices a sign-in that landed in another tab', async () => {
    vi.useFakeTimers();
    let signedIn = false;
    const getMe = vi.fn(async () => ({ authenticated: signedIn, user: 'u' }));
    const { q } = render('127.0.0.1', getMe);
    const auth = TestBed.inject(AuthService);
    q('sign-in-here')!.click();
    await vi.advanceTimersByTimeAsync(2000);
    expect(auth.authenticated()).toBe(false);
    signedIn = true;
    await vi.advanceTimersByTimeAsync(2000);
    expect(auth.authenticated()).toBe(true);
    const calls = getMe.mock.calls.length;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(getMe.mock.calls.length).toBe(calls); // stopped polling
  });

  it('knows loopback hosts and names the machine', () => {
    expect(isLoopbackHost('127.0.0.1')).toBe(true);
    expect(isLoopbackHost('127.1.2.3')).toBe(true);
    expect(isLoopbackHost('[::1]')).toBe(true);
    expect(isLoopbackHost('localhost')).toBe(true);
    expect(isLoopbackHost('127.0.0.1.example.com')).toBe(false);
    expect(isLoopbackHost('192.168.1.5')).toBe(false);
    expect(thisMachine('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0')).toBe(
      'this Mac',
    );
    expect(thisMachine('Mozilla/5.0 (X11; Linux x86_64) Chrome/131.0')).toBe('this computer');
    expect(thisMachine('Mozilla/5.0 (iPad; CPU OS 18_0 like Mac OS X)')).toBe('this computer');
  });
});
