# Antigravity (`agy`) Sign-In Recon (SYR-2CGY3)

Tested against `agy` **1.5.20** on Linux in an isolated throwaway `HOME` (`mktemp -d /var/tmp/agy-rec.XXXX`, `XDG_*` inside it, `DBUS_SESSION_BUS_ADDRESS` and `GNOME_KEYRING_CONTROL` unset). No real credentials were read, modified, or created.

## Recommendation

Launch **`agy acp --login`** in a PTY driven by a declarative paste-code flow ([`internal/worker/login/flows/agy.json`](../../internal/worker/login/flows/agy.json)), with the login VT width bumped from `500` to `1000` columns so Google's ~654-character OAuth URL never wraps.

`agy acp --login` is a dedicated, non-TUI login command that always emits a remote-friendly Google OAuth URL (`redirect_uri=https://antigravity.google/oauth-callback`), accepts a pasted authorization code (or the full landing URL) on stdin, has no 60-second cutoff, and exits as soon as login finishes without starting a chat session or consuming model quota.

## 1. ACP `authMethods` and `authenticate`

`agy acp` responds to `initialize` (including when the client sends `clientCapabilities._meta["terminal-auth"]: true`) with four `authMethods` and `agentCapabilities.auth.logout: {}`:

| `id` | `name` | `_meta["terminal-auth"]` | Behavior of `authenticate` |
|---|---|---|---|
| `oauth-personal` | Log in with Google | *(none)* | Over SSH / headless: immediately returns `-32603` (`No browser is available here (this is a remote (SSH) session, so the browser's sign-in redirect can't reach this machine). Run \`agy acp --login\` in a terminal on this machine, then retry; or use a Gemini API key.`). Locally (`DISPLAY` set, no `SSH_*`): tries to spawn `xdg-open` on the worker host for a local callback and never returns a URL over ACP. |
| `oauth-business` | Log in with Gemini Enterprise | *(none)* | Same browser-based OAuth flow as `oauth-personal`. |
| `gemini-api-key` | Gemini API key | *(none)* | Requires `GEMINI_API_KEY` env var or `_meta.apiKey`; returns `-32602` otherwise. |
| `agent-platform` | Gemini Enterprise Agent Platform | *(none)* | Requires `GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_LOCATION` (or `settings.json`), and ADC; returns `-32602` otherwise. |

When signed out, `session/new` returns `-32000: Authentication required`.

**Conclusion:** ACP `authenticate` cannot complete a Google OAuth sign-in for a remote Syre user (and `agy` does not advertise `_meta["terminal-auth"]`), so a PTY login flow is needed.

## 2. Launch Options Compared

| Launch | Screen / UX | Callback URI | Wait timeout | After login | Verdict |
|---|---|---|---|---|---|
| **`agy acp --login`** | Plain text: prints URL + paste prompt | Always `https://antigravity.google/oauth-callback` (even without `SSH_CONNECTION`) | Waits on stdin (no 60 s cutoff); bounded by Syre flow timeout (540 s) | Prints `Logged in as <email>.` (or `Logged in.`) and exits 0 | **Best.** Clean, non-TUI, remote-friendly, exits cleanly. |
| `agy -p "hi"` | Plain text: prints URL + `Waiting for authentication (timeout 60s)...` + paste prompt | `https://antigravity.google/oauth-callback` | Hardcoded **60 s** (`authentication timed out`) | Runs the prompt against the LLM | Worse: 60 s is too tight for Google OAuth + 2FA, and wastes a model turn on success. |
| `agy` (no args) | Full-screen Bubble Tea TUI (`Select login method: > 1. Google OAuth / 2. Use a Google Cloud project`) | Interactive TUI | Interactive | Drops into interactive chat TUI instead of exiting | Worse: requires TUI menu driving and never exits on its own. |

### Observed screens of `agy acp --login`

1. **Initial prompt** (captured with `SSH_CONNECTION` set, matching `login.buildLoginEnv`; also identical without `SSH_CONNECTION`, except without `SSH_CONNECTION` `agy` additionally calls `xdg-open` with the same `antigravity.google/oauth-callback` URL):

   ```text
   Open this link in a browser to log in with Google:

     https://accounts.google.com/o/oauth2/auth?access_type=offline&client_id=1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com&code_challenge=<PKCE>&code_challenge_method=S256&prompt=consent&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&scope=https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.profile+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcclog+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fexperimentsandconfigs+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Faicode+openid&state=<STATE>

   Then paste the authorization code, or the full URL of the page you land on, and press Enter:
   ```

   Saved (with placeholder `code_challenge` and `state`) as [`internal/worker/login/testdata/agy_login.ansi`](../../internal/worker/login/testdata/agy_login.ansi).

2. **Invalid code** (tested with a dummy string in the throwaway home):

   ```text
   couldn't log in: token exchange failed: oauth2: "invalid_grant" "Malformed auth code."
   ```

   Process exits with code `1`.

3. **Success** (from `agy 1.5.20` binary strings; live sign-in was intentionally not performed during recon):
   Prints `Logged in as <email>.` or `Logged in.` and exits `0`.

### VT width requirement

The Google OAuth URL printed by `agy acp --login` is ~654 characters long (656 characters including the 2-space indent). `internal/worker/login/screen.go` previously used `DefaultCols = 500`, which wrapped the URL across two VT rows and truncated `&state=...` when matched by regex. `DefaultCols` was raised to `1000`.

## 3. Credential Storage on Linux & Throwaway-Home Isolation

`agy` uses `composite_token_storage`:

- **Default:** OS keyring — D-Bus Secret Service on Linux when `DBUS_SESSION_BUS_ADDRESS` is set; Keychain on macOS (`service=gemini`, `account=antigravity`).
- **File fallback:** `agy` automatically switches to file-based token storage when any of the following hold:
  - `AGY_CLI_FORCE_FILE_TOKEN_STORAGE` is set (`Using file-based token storage because AGY_CLI_FORCE_FILE_TOKEN_STORAGE is set`),
  - No D-Bus session bus is detected (`Using file-based token storage because no D-Bus session bus detected`), or
  - A recent keyring timeout was recorded.
- Plugin secrets similarly fall back to `$XDG_CONFIG_HOME/antigravity/plugin-secrets.json`.
- App state, logs, and config live under `$HOME/.gemini/antigravity-cli` and `$HOME/.gemini/config`.

To run `agy` in a completely isolated scratch profile on Linux without touching the user's real login or keyring:

```sh
HOME="$TMPHOME" \
XDG_CONFIG_HOME="$TMPHOME/.config" \
XDG_DATA_HOME="$TMPHOME/.local/share" \
XDG_CACHE_HOME="$TMPHOME/.cache" \
XDG_STATE_HOME="$TMPHOME/.local/state" \
AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 \
env -u DBUS_SESSION_BUS_ADDRESS -u GNOME_KEYRING_CONTROL -u GEMINI_API_KEY -u AGY_ADC_AUTH \
  agy acp --login
```

## Follow-ups

- **Live end-to-end verification (SYR-F2867):** Complete one real `agy acp --login` through Syre's sign-in dialog to confirm the exact post-code success output (`Logged in as <email>.` vs `Logged in.`) and status probe transition to `AuthOK`.
