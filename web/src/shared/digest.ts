/** A commit's short form: its first 12 characters. */
export function shortSha(sha: string | undefined): string {
  return (sha ?? '').slice(0, 12);
}

/** A content digest's short form, keeping its algorithm: `sha256:1a2b3c4d5e6f`. */
export function shortDigest(digest: string | undefined): string {
  const d = digest ?? '';
  const colon = d.indexOf(':');
  return colon < 0 ? d.slice(0, 12) : d.slice(0, colon + 13);
}
