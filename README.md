# moses-chat-bot

Bridge your Moses Manager chats to Telegram (Discord and Slack are planned).
Send a Telegram message, get Moses Manager's answer on your phone. Moses
Manager can also message you through a workspace tool. The bot acts with an API
key **you** create in Moses and paste once (an `external-minimal` key, 30 days);
it never impersonates anyone and never holds more than your key carries.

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
| `POST /api/v1/ai/chat/stream`, `POST /api/v1/chat/conversations`, `GET /api/v1/chat/conversations/:id/messages` with an `external-minimal` API key (to be verified on a cluster) | The relay (sections below). |
| API keys minted by a signed-in person (Settings, API keys; 7, 30 or 90 days) | The person creates the key and pastes it. The app cannot mint one. |
| `GET /api/v1/mcp/keys?view=personal`, `GET /api/v1/mcp/tools` with the pasted key | Read-only checks at paste time: whose key it is, and whether it lists Manager-only tools (see "Which key"). |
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
   `external-minimal`, lifetime 30 days (or shorter). Copy it (shown once).
2. Open **Chat Bot Bridge**, **Link new chat**, pick Telegram, paste the key. The
   bot refuses a key that is not yours, or that lists Manager-only tools.
3. Within 60 seconds send `/start`, then `/link <code>` to the bot in Telegram.
4. The bot names the Moses account and workspace the code belongs to and asks
   `YES`. Reply YES, then confirm in the Moses page that the Telegram account
   that claimed the code is yours. Only then is the chat linked.

Never send a code someone else gives you: it would connect your messages to
their account (the bot names the account so you can see that).

### Which key (and why)

The bot only calls three routes: `POST /api/v1/ai/chat/stream`,
`POST /api/v1/chat/conversations` and `GET /api/v1/chat/conversations/:id/messages`
(plus the read-only checks above). On the platform those routes check only the
owner's role (`RBAC USE AI`, `api/routes_chat.go:22,58,62`); a user-owned key is
decided by its owner, not by its profile (`api/middleware_apikey.go`, the
person-key branch). So the narrowest profile a person can mint, `external-minimal`
(5 core tools, `mcp/tools/profile_table.go`, `config.go getExternalMinimalTools`),
is enough in theory; `moses-manager-full` adds all Manager tools and git routes
for no benefit and is refused when its tools are visible. `human-git` is a git
token that must never act as an MCP key. **Not yet run on a cluster:** verify
chat start, conversation create and message read with an `external-minimal` key
before release; if one of them needs `moses-manager-full`, the README must say
exactly which and why.

The platform has no route that returns the calling key's own profile. The bot
therefore cannot prove a key is narrow; it refuses a key whose tool list
(`GET /api/v1/mcp/tools`, filtered by profile) shows `moses_create`,
`moses_update`, `moses_delete`, `moses_query`, `moses_batch`, `moses_execute_ticket`
or `moses_quick_build`, and says plainly when that list could not be read.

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

- Inbound relay with per-chat and daily caps, restart handling, late-answer follow-up and a notice after a restart.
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
- **What a message can cause.** Only a linked person's own Telegram text reaches
  Moses, in their own Manager chat, under their key. That text (and anything the
  Manager reads while answering: web pages, repositories, tool results) can steer
  the Manager: it can call the key's tools, create tickets, start agents and
  change what the person can change, exactly as typing into Moses chat could.
  Platform safeguards still apply: the Manager's SafeMode holds go to the
  person's Inbox in Moses, and the bot cannot approve held actions or switch
  autopilot (reserved to a signed-in person); the bot never relays group chats.
  If the person (not the bot) switches autopilot on for that conversation in
  Moses, Telegram text then acts with auto-approval.
- **Keys.** A pasted key is checked with Moses (it must belong to the person
  who pasted it, in this workspace, and must not list Manager-only tools),
  encrypted at rest, wiped when you unlink, never logged, and never kept in the browser.
- **Linking is confirmed on both sides.** A code can be claimed by one chat
  account; the chat reply names the Moses account and workspace and needs YES; the
  Moses page shows the claiming account and needs a confirmation. A code made by
  someone else cannot bind your Telegram to their account without your own YES.
- **Private chats only.** The bot answers only in your own 1:1 chat; in a group
  it says one sentence and nothing else. Telegram transport errors
  are redacted so the bot token cannot reach logs.
- **Browser.** No cookies, no CSRF token, no third-party origins; cross-site
  state changes are rejected (`Sec-Fetch-Site`); nginx serves an enforced
  `frame-ancestors` policy and a report-only content policy
  (`MOSES_CSP_MODE=enforce` turns it on).
- **Cost control.** At most `BOT_MAX_INBOUND_PER_MINUTE` (default 20) model turns
  per chat per minute and `BOT_MAX_INBOUND_PER_DAY` (default 300) per person per
  24 hours (counted from stored rows, so a restart does not reset it); an answer
  is capped at 20 000 characters with a note of what was cut; unauthenticated
  callers can trigger none.
- **What goes back.** Only the assistant's own answer text (an allow-list). Tool
  payloads, thinking text, approval prompts and platform notices are never sent.
  Answers pass through Telegram's servers, which are not end-to-end encrypted.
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
- **Restarts lose waiting.** A turn the bot is waiting on, and the 20-minute
  follow-up for later answers, live in memory. After a restart the bot tells people
  whose last message was unanswered that its answer may not arrive; it does not
  resume. A hand-off that finishes later than 20 minutes after the last answer is
  not forwarded either: read it in Moses.
- **The owner check uses the key's own keys list.** The bot reads
  `GET /api/v1/mcp/keys?view=personal` to learn whose key it is; if Moses
  returns no personal key or disagreeing owners, the key is refused. The platform
  offers no cleaner "who am I" route for keys (a platform ask).
- **You paste a key.** The platform offers an app no way to chat for a person
  without a human in the loop (`platform_moses_manager:chat` needs fresh signed
  consent per call). The pasted key is a bearer the bot stores (an `external-minimal` key by
  instruction; the bot cannot prove its profile) and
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
- **Unverified here:** image builds, a live cluster run (including chat on an
  `external-minimal` key), Playwright e2e, the database-backed tests (they need
  Docker or `TEST_DATABASE_URL`).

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
