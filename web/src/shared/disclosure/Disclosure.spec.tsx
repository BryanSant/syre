import { render, screen } from '@solidjs/testing-library';
import userEvent from '@testing-library/user-event';
import { createSignal } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import styles from '../../styles.css?raw';
import { DisclosureButton } from './Disclosure';

function renderToggle(onToggle = vi.fn()) {
  render(() => {
    const [open, setOpen] = createSignal(false);
    return (
      <>
        <DisclosureButton
          expanded={open()}
          aria-controls="region"
          data-testid="toggle"
          onClick={() => {
            onToggle();
            setOpen((v) => !v);
          }}
        >
          Output
        </DisclosureButton>
        <div id="region" />
      </>
    );
  });
  const button = screen.getByRole('button', { name: 'Output' });
  const chevron = screen.getByTestId('disclosure-chevron');
  return { button, chevron, onToggle };
}

/** The declarations of the styles.css rule whose selector list is exactly `selector`. */
function ruleBody(selector: string): string {
  const flat = styles.replace(/\r\n/g, '\n');
  const at = flat.indexOf(`${selector} {`);
  if (at < 0) throw new Error(`styles.css has no rule for ${selector}`);
  return flat.slice(at + selector.length + 2, flat.indexOf('}', at));
}

describe('DisclosureButton', () => {
  it('is a native button whose aria-expanded and chevron follow the open state', async () => {
    const user = userEvent.setup();
    const { button, chevron, onToggle } = renderToggle();

    expect(button.tagName).toBe('BUTTON');
    expect(button).toHaveAttribute('type', 'button');
    expect(button).toHaveAttribute('aria-controls', 'region');
    expect(button).toHaveAttribute('data-testid', 'toggle');
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(chevron).toHaveAttribute('aria-hidden', 'true');
    expect(chevron).not.toHaveAttribute('data-open');
    expect(button.firstElementChild).toBe(chevron);

    await user.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'true');
    expect(chevron).toHaveAttribute('data-open', 'true');

    await user.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(chevron).not.toHaveAttribute('data-open');
    expect(onToggle).toHaveBeenCalledTimes(2);
  });

  it('is reached with Tab and toggles with Enter and with Space', async () => {
    const user = userEvent.setup();
    const { button, onToggle } = renderToggle();

    await user.tab();
    expect(button).toHaveFocus();

    await user.keyboard('{Enter}');
    expect(button).toHaveAttribute('aria-expanded', 'true');

    await user.keyboard(' ');
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(onToggle).toHaveBeenCalledTimes(2);
  });

  it('keeps an aria-label as its name, so an icon-only toggle says what it toggles', () => {
    render(() => <DisclosureButton expanded={false} aria-label="3 sub-agents" />);
    expect(screen.getByRole('button', { name: '3 sub-agents' })).toHaveAttribute(
      'aria-expanded',
      'false',
    );
  });
});

describe('the disclosure chevron in styles.css', () => {
  it('is one rule for a DisclosureButton and a <summary>, turning on a motion token', () => {
    const body = ruleBody('.sy-disclosure-chevron,\nsummary::before');
    expect(body).toContain('mask: var(--sy-disclosure-chevron)');
    // A pseudo-element draws nothing without content.
    expect(ruleBody('  summary::before')).toContain("content: ''");
    expect(body).toMatch(/transform var\(--sy-dur-fast\) var\(--sy-ease-out\)/);
    expect(ruleBody('.sy-disclosure-chevron[data-open],\ndetails[open] > summary::before')).toContain(
      'transform: rotate(90deg)',
    );
  });

  it('turns at once under reduced motion: the media query zeroes its token', () => {
    const flat = styles.replace(/\r\n/g, '\n');
    const reduced = flat.slice(flat.indexOf('@media (prefers-reduced-motion: reduce)'));
    expect(reduced).toMatch(/--sy-dur-fast:\s*0ms/);
  });

  it('gives a DisclosureButton and a <summary> the 24px minimum target', () => {
    expect(ruleBody('.sy-disclosure')).toContain('min-height: max(var(--sy-target-min), var(--sy-hit))');
    expect(ruleBody('  summary')).toContain('min-height: max(var(--sy-target-min), var(--sy-hit))');
    expect(styles).toMatch(/--sy-target-min:\s*24px/);
  });
});
