import { describe, expect, it } from 'vitest';
import { cleanProse, splitWrappers, stripTerminal } from './agent-text';

describe('stripTerminal', () => {
  it('removes colour, cursor and OSC escapes and normalises line endings', () => {
    const src = '\x1b[1;32mok\x1b[0m done\r\nnext\rline\x1b]0;title\x07 \x1b]8;;https://x.test\x1b\\link\x1b]8;;\x1b\\\x07';
    expect(stripTerminal(src)).toBe('ok done\nnext\nline link');
  });

  it('keeps tabs, newlines and ordinary text', () => {
    expect(stripTerminal('a\tb\n  c')).toBe('a\tb\n  c');
  });
});

describe('splitWrappers', () => {
  it('drops system reminders and slash-command echoes that open a line', () => {
    const src = 'Fix the build.\n\n<system-reminder>\nThe user is in plan mode.\n</system-reminder>\n<command-name>/model</command-name>';
    expect(splitWrappers(src)).toEqual({ text: 'Fix the build.', notices: [] });
  });

  it('turns a task notification into a notice line, with its preamble gone', () => {
    const src = [
      '[SYSTEM NOTIFICATION - NOT USER INPUT] A background task finished.',
      '<task-notification>',
      '<task-id>b1x</task-id>',
      '<status>completed</status>',
      '<summary>Background command &quot;go test ./...&quot; completed (exit code 0)</summary>',
      '</task-notification>',
    ].join('\n');
    expect(splitWrappers(src)).toEqual({ text: '', notices: ['Background command "go test ./..." completed (exit code 0)'] });
  });

  it('leaves tags quoted in prose, inline code and code fences as written', () => {
    const src = [
      'The XML in your screenshot is a `<task-notification>`.',
      'Claude writes <system-reminder> blocks for itself.',
      '```xml',
      '<system-reminder>',
      'kept</system-reminder>',
      '```',
    ].join('\n');
    expect(splitWrappers(src).text).toBe(src);
  });

  it('keeps an unclosed wrapper as text, never dropping what follows', () => {
    const src = '<system-reminder>\nnot closed, so not a wrapper';
    expect(splitWrappers(src).text).toBe(src);
  });

  it('drops blank lines before the first text but keeps an indented first line', () => {
    expect(splitWrappers('\n\n  Hello').text).toBe('  Hello');
  });
});

describe('cleanProse', () => {
  it('cleans and shows a notification as an italic line', () => {
    expect(cleanProse('\x1b[33mDone.\x1b[0m\r\n<task-notification><summary>Agent "scan" finished</summary></task-notification>')).toBe(
      'Done.\n\n_Agent "scan" finished_',
    );
  });
});
