import '@testing-library/jest-dom/vitest';
import { afterEach, beforeEach } from 'vitest';

const SOLID_DIAGNOSTIC_RE =
  /\[(STRICT_READ_UNTRACKED|REACTIVE_WRITE_IN_OWNED_SCOPE|MISSING_EFFECT_FN|NO_OWNER_EFFECT|STORE_WRITE_OUTSIDE_SETTER|CLEANUP_IN_FORBIDDEN_SCOPE|PRIMITIVE_IN_EFFECT_CALLBACK|PRIMITIVE_IN_FORBIDDEN_SCOPE|ASYNC_STORE_SETTER|LOADING_ON_ACCESSOR)\]/;

let diagnosticErrors: string[] = [];
const origWarn = console.warn;
const origError = console.error;

function intercept(orig: (...args: unknown[]) => void) {
  return (...args: unknown[]) => {
    const text = args.map((a) => (typeof a === 'string' ? a : String(a))).join(' ');
    if (SOLID_DIAGNOSTIC_RE.test(text)) {
      diagnosticErrors.push(text);
    }
    orig.apply(console, args);
  };
}

beforeEach(() => {
  diagnosticErrors = [];
  console.warn = intercept(origWarn);
  console.error = intercept(origError);
});

afterEach(() => {
  console.warn = origWarn;
  console.error = origError;
  if (diagnosticErrors.length > 0) {
    const msgs = diagnosticErrors.join('\n---\n');
    diagnosticErrors = [];
    throw new Error(`Solid 2.0 reactivity diagnostic(s) emitted during test:\n${msgs}`);
  }
});
