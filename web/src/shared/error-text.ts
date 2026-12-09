/**
 * What to tell a person about a failure: the error's message, or fallback when it has none
 * (without a fallback, the thrown value as text).
 */
export function errorText(err: unknown, fallback: string = String(err)): string {
  return err instanceof Error && err.message ? err.message : fallback;
}
