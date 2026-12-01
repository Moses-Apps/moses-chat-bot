# moses-chat-bot

Bridge your Moses Manager chats to Telegram (Discord and Slack are planned).
Send a Telegram message, get Moses Manager's answer on your phone. Moses
Manager can also message you through a workspace tool. The bot acts with an API
key **you** create in Moses and paste once; it never impersonates anyone and
never holds more than your key carries.

## Status

- Version: **v0.2.0**
- Providers shipped: **Telegram** only.
- Distribution: marketplace-publishable as a first-party Moses app.

## Compatibility

v0.2.0 was checked against the Moses platform at `moses-platform-prep` 0.0.141
(main, 2026-12-01). It needs these platform features:

| Needs | Why |
|-------|-----|
| App gateway identity headers `X-Moses-User-ID`, `X-Moses-Tenant-ID`, `X-Moses-App-Role` on app routes | The admin UI is authenticated by them; the app origin has no Moses session cookie. |
| App roles (`access.roles`, granted in the app access panel) | The Telegram connection is admin-only: grant the `admin` role. |
| The workspace-tool proxy bearer (`moses-platform` integration, `MOSES_PLATFORM_API_KEY`) | Authenticates Moses Manager's calls to the push tools. |
| `POST /api/v1/ai/chat/stream`, `POST /api/v1/chat/conversations`, `GET /api/v1/chat/conversations/:id/messages` with a `moses-manager-full` API key | The relay (sections below). |
| API keys minted by a signed-in person (Settings, API keys; 7, 30 or 90 days) | The person creates the key and pastes it. The app cannot mint one. |
| Graceful-restart answers (`503 code: server_restarting`, `retry_safe`, `outcome`) | The relay waits and retries only what the platform says is safe. |

What changed against v0.1.0 (see [CHANGELOG.md](./CHANGELOG.md)): the linking flow no
longer calls the Moses API from the browser (that never worked on the apps
origin), autopilot is no longer switched from Telegram, and the workspace tools
act only for the calling user.

## Quick start (workspace admin)

1. Install **Chat Bot Bridge** from the Moses marketplace.
2. In Moses open the app's access panel and grant the **admin** role to whoever
   may connect the Telegram bot (nobody has it by default).
3. Approve the app's `moses-platform` integration request (scope `tenant:read`).
   Without it Moses Manager cannot push messages to people.
4. As an admin open **Chat Bot Bridge**, then **Connect Telegram**, and paste the
   token from [@BotFather](https://t.me/BotFather). The bot encrypts it and starts
   long-polling Telegram; no public URL is needed.

Details, secrets and rotation: [docs/ADMIN_GUIDE.md](./docs/ADMIN_GUIDE.md).

## Quick start (user)

1. In Moses open **Settings, API keys** and create a key: profile
   `moses-manager-full`, lifetime 90 days. Copy it (shown once).
2. Open **Chat Bot Bridge**, **Link new chat**, pick Telegram, paste the key.
3. Within 60 seconds send `/start`, then `/link <code>` to the bot in Telegram.

Walkthrough: [docs/USER_GUIDE.md](./docs/USER_GUIDE.md).

## Architecture

```text
Telegram client
      |   HTTPS
      v
Telegram Bot API   <--- getUpdates long-poll (default); webhook is opt-in
      |
      v
moses-chat-bot backend (this app)
      |  1. resolve the link, decrypt the person's API key
      |  2. POST /api/v1/ai/chat/stream  (Bearer <the person's key>)
      |  3. poll GET /api/v1/chat/conversations/:id/messages for the answer
      v
moses-backend (in cluster)  ->  Moses Manager session pod
```

- The relay does not stream. It starts the turn, then reads the conversation's
  persisted assistant messages (platform notices are skipped). It keeps
  watching the conversation for later answers for 20 minutes, so work that
  finishes after the first reply still reaches the chat.
- On a platform restart (`server_restarting`) it waits and retries a turn start
  the platform marked retry-safe, a bounded number of times; a call a restart
  cut ("may or may not have happened") is never resent, and the person is told.
- Moses Manager to person goes through the app's OpenAPI tools
  (`/api/openapi.json`): `pushMessage`, `listLinks`, `notifyLink`,
  `listRecentMessages`. Each acts only for the person whose chat calls it.
- The admin UI talks only to this app's own backend under its base path. It
  never calls the Moses API (it has no Moses session on the apps origin).

Full design: [SPEC.md](./SPEC.md) (sections 4 and 8 are superseded, see the
note at its top).

## What's in the box

- Inbound relay with per-link rate cap, restart handling and late-answer follow-up.
- Outbound workspace tools bound to the calling user.
- Linking by short code: 60 seconds, 6 hex characters, lockout after 3 wrong tries.
- Per-user keys encrypted with AES-256-GCM (per-tenant keys derived from a master key).
- Relay history with 30-day retention (`BOT_MESSAGE_RETENTION_DAYS`).
- Admin UI (React, Vite 8, Tailwind 4), no third-party requests.
- Slash commands: `/start /link /unlink /help /tickets /status /autopilot status /clear /dnd`
  (`/dnd` is not wired yet).

## Security

- **Who may do what.** Every people-facing route requires the gateway identity
  (`X-Moses-User-ID` UUID and `X-Moses-Tenant-ID` equal to `MOSES_TENANT_ID`)
  and refuses calls carrying the workspace-tool markers, so an agent cannot use
  them. Connecting or disconnecting the Telegram bot needs the `admin` app role.
- **App Tools exposure.** Only four operations are published in
  `/api/openapi.json`, all bound to the calling user (another user's id is
  refused, another user's link looks absent). A test fails if an operation is
  added. The bearer (`MOSES_PLATFORM_API_KEY`) is compared in constant time and
  the dev bypass is ignored on a deployed pod.
- **No injected text can act.** Telegram text comes only from a linked person and
  runs in that person's own Manager chat. The bot cannot approve held actions or
  switch autopilot (the platform reserves both to a signed-in person), and
  `/autopilot start|stop` only explains that.
- **Keys.** A pasted key is checked with Moses, encrypted at rest, wiped when you
  unlink, never logged, and never kept in the browser. Telegram transport errors
  are redacted so the bot token cannot reach logs.
- **Browser.** No cookies, no CSRF token, no third-party origins; cross-site
  state changes are rejected (`Sec-Fetch-Site`); nginx serves an enforced
  `frame-ancestors` policy and a report-only content policy
  (`MOSES_CSP_MODE=enforce` turns it on).
- **Cost control.** At most `BOT_MAX_INBOUND_PER_MINUTE` (default 20) model turns
  per chat per minute; unauthenticated callers can trigger none.
- **Data.** Message text is kept 30 days by default; unlink deletes the stored key.
- **Containers.** Non-root numeric users, read-only root filesystem, all
  capabilities dropped, seccomp, no service-account token; secrets reach the
  backend only (never the nginx container).

## Known limitations

- **Platform gap: headers are forgeable in the namespace.** Any pod that can
  reach the app's Service can send `X-Moses-User-ID` itself (the platform signs
  `X-Moses-Viewer-Assertion` with a key the app does not have, and chart
  NetworkPolicies are not applied). Treat it as a residual risk until the
  platform admits only the gateway to app Services.
- **You paste a key.** The platform offers an app no way to chat for a person
  without a human in the loop (`platform_moses_manager:chat` needs fresh signed
  consent per call). The pasted key is a full `moses-manager-full` key and
  expires after 7, 30 or 90 days; then Telegram stops until you link again.
  Proposed fix: a standing, revocable, narrow delegated-chat grant for apps.
- **Approvals and autopilot stay in Moses.** If Manager waits for approval you
  must approve it in Moses; Telegram cannot.
- **New chats start without App Tools.** Chats the bot opens have no apps
  switched on, so Manager cannot call this app's tools from them; the bot
  relays Manager's answers itself instead.
- **Mara.** When the tenant's router tier (Mara) is armed, new chats start in
  Mara, whose first answer may be a hand-off notice; later answers are relayed
  as they arrive.
- **Single poller.** Long-polling is single-consumer: keep `replicaCount: 1`.
- **Unverified here:** image builds, a live cluster run, Playwright e2e, the
  database-backed tests (they need Docker or `TEST_DATABASE_URL`).

## Build and test

No deploy needed.

```bash
cd backend && go build ./... && go vet ./... && go test -race ./...
cd frontend && npm ci && npm run lint && npm test && npm run build
```

Or `make build`, `make test`, `make lint`, `make ci-test`. Database-backed tests
use testcontainers (Docker) or `TEST_DATABASE_URL`; without either they skip.

## License

Apache-2.0. Matches the rest of the Moses default-app templates.

## Roadmap

- Discord and Slack adapters.
- A delegated-chat grant from the platform, so linking no longer needs a pasted key.
- Voice messages, server-side message search, cross-device settings.
