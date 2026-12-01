# Changelog

Format follows [Keep a Changelog](https://keepachangelog.com/). One version is
stated everywhere (config, chart, OpenAPI, package.json, code); a test pins it.

## [0.2.0] - 2026-12-01

Platform-compatibility and security release. Not published; local branch only.

### Fixed
- The linking flow works on the apps origin. The browser used to call the Moses
  API (`/auth/me`, `POST /api/v1/api-keys`) from the app origin, where there is no
  Moses session, so every step failed. The admin UI now talks only to this app's
  backend; the person creates a `moses-manager-full` key in Moses (Settings, API
  keys) and pastes it; the backend checks it with Moses before storing it.
- The admin UI is authenticated by the gateway identity (`X-Moses-User-ID`,
  `X-Moses-Tenant-ID`, `X-Moses-App-Role`) instead of a cookie it never received.
  Connecting Telegram needs the new `admin` app role.
- Telegram bot token no longer leaks into logs through transport errors.
- Message history no longer collides across people (Telegram message ids repeat
  across chats): uniqueness is per link (schema 006).
- Moses Manager's later answers (long work, hand-offs) are delivered; the "still
  working" promise used to depend on a tool the chat could not call.
- Platform notices (status rows) are no longer delivered as the answer.

### Security
- Workspace tools (`/api/openapi.json`) act only for the calling user: another
  user's id is refused (403), another user's link looks absent (404); a test pins
  the four published operations.
- People-facing routes refuse workspace-tool (agent) calls and require the pod's
  own tenant.
- `/autopilot start|stop` no longer try to switch autopilot (the platform
  reserves it to a signed-in person); `/autopilot status` still reads it.
- Unlink wipes the stored key. Message history expires after 30 days
  (`BOT_MESSAGE_RETENTION_DAYS`). Per-chat cap of 20 model turns a minute
  (`BOT_MAX_INBOUND_PER_MINUTE`).
- `BOT_PLATFORM_AUTH_DISABLED` is ignored on a deployed pod.
- Cross-site state changes are rejected; request bodies are capped
  (`MOSES_MAX_BODY_BYTES`); nginx sends an enforced `frame-ancestors` and a
  report-only content policy; no third-party requests.
- Chart: no service-account token, non-root numeric users, read-only root
  filesystem, dropped capabilities, seccomp; secrets reach only the backend.

### Added
- Restart handling: waits and retries a retry-safe `server_restarting` refusal a
  bounded number of times with backoff; never resends a call a restart cut;
  growing, capped waits while polling.
- Error boundary, `asList` at the transport boundary, favicon, `/health` reports the version.
- `renovate.json`, CHANGELOG, Compatibility, Security and Known limitations in the README.

### Changed
- Go 1.27.4, pgx 5.13, x/crypto 0.59, testify 1.12, testcontainers 0.45.
- Frontend: React 19.3, Vite 8, Vitest 5, TypeScript 7, Tailwind 4, React Router 7,
  jsdom 31; React Compiler on. ESLint and typescript-eslint were removed
  (typescript-eslint does not support TypeScript 7); `npm run lint` is `tsc`.
- Images: node 26.13.1-alpine3.24, nginx 1.30.8-alpine3.24, golang 1.27.4-alpine3.24,
  alpine 3.24.4 (backend is no longer distroless). PostgreSQL stays on 16.
- Integration scope reduced to `tenant:read`.

### Removed
- Browser-side platform client, iframe SDK script, the unused `/__moses` proxy,
  the WebSocket dependency, the autonomous-session client, key revocation on
  unlink (a person revokes in Moses), tenant-wide workspace listings.

### Upgrade notes
- Grant the `admin` role in the app access panel; nobody has it by default.
- Existing links keep working until their key expires. New links need a pasted key.
- Schema 006 is applied on start.
