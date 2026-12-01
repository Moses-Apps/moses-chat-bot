# moses-chat-bot — Specification

> **Revision note (0.2.0).** This is the original design. Where it differs from
> the code, the code and [README.md](./README.md) win. Superseded: section 4
> (the browser mints the key with the platform; now the person pastes a key they
> created in Moses), section 8 (platform gap close; never needed: keys are
> minted by the person), the `/autopilot start|stop` commands, the `mosesproxy`
> and iframe SDK usage, and the tenant-wide workspace listings (now bound to the
> calling user). Added: retention, per-chat cap, restart handling, the `admin`
> app role.


> **Status**: Spec v1 (pending review). Last updated 2026-05-19.
> **Scope**: Self-contained Moses app that relays Moses-Manager chats between mobile chat providers (Telegram first; Discord/Slack later) and a user's authenticated Moses session, plus exposes an OpenAPI surface so Moses Manager can push completion / status messages back to the user's chat.

---

## 1. Goal

Make Moses usable from mobile by bridging the platform's authenticated Moses-Manager chat to any consumer chat provider. A user sends a Telegram message → it relays to their Moses Manager (full MM tool surface, full conversation continuity) → the response streams back as Telegram messages. Moses Manager can also push messages out to the same Telegram chat ("deploy succeeded", "ticket DONE", "approval needed") via the bot's workspace-tool API.

## 2. Non-goals (v1)

- Voice synthesis of responses (text out only; voice in via Whisper is optional v1).
- Group chats / multi-user channels (1:1 per Moses user only).
- Cross-tenant linking (one Telegram account ↔ one (Moses user, tenant) pair).
- Web UI for the chat itself (Moses Manager web UI already serves that purpose; this app's frontend is administrative — link/unlink, manage settings, see relay history).

## 3. Architecture overview

> **Note**: `POST /api/v1/chat/conversations/:id/messages` is a **persistence-only** handler (`backend/internal/api/chat_handlers.go:265`). It does NOT run Moses Manager. MM execution lives at `POST /api/v1/ai/chat/stream` (`ai_chat_handlers.go:367`), which writes the assistant turn to the conversation as a side-effect and emits streaming events on the `/api/v1/ai/ws?token=mcp-...` WebSocket. The bot uses the streaming endpoint + WS subscription so multi-tool agentic loops (minutes long) don't time out a sync HTTP call.

```
Telegram user (phone)
   │
   │ Telegram messenger
   ▼
Telegram Bot API (api.telegram.org)
   │
   │ webhook POST (Telegram secret-token header verified)
   ▼
moses-chat-bot backend (this app, in-cluster)
   │ 1. Resolve (telegram_user_id → active chat_relay_link → user's encrypted API key)
   │ 2. Resolve (telegram_chat_id → existing moses_conversation_id OR create one via
   │    POST /api/v1/chat/conversations using the user's key — cookie/key-bearer auth)
   │ 3. Open a WS to /api/v1/ai/ws?token=mcp-<user_key>, subscribe to the resolved
   │    conversationID (or rely on the user-scoped fan-out the AI hub already does)
   │ 4. POST /api/v1/ai/chat/stream with the user's API key
   │    Body: {message, conversationId, modelOverride?: omitted}
   ▼
moses-backend (cluster service)
   │ - AuthMiddlewareWithAPIKey resolves Bearer/X-API-Key → user, tenant, profile
   │ - RBACMiddleware checks USE AI (profile=moses-manager-full carries it)
   │ - AIHandler.StreamChatMessage dispatches to Claude Code / OpenCode / Codex / Gemini
   │   session pod per user_ai_configurations cascade
   │ - Session pod runs Moses Manager with the full ~84-tool surface, streams events
   │   over the WebSocket back to subscribed clients (the bot is one)
   ▼
moses-chat-bot backend
   │ - Aggregates streaming `assistant_message_chunk` events into a complete turn
   │ - On `assistant_message_complete`, sends the final text back to Telegram Bot API
   │   as one or more messages (chunked at 4096 chars on word boundaries)
   │ - Persists turn pair in chat_relay_messages table
```

The sync `POST /api/v1/ai/chat` endpoint is the fallback when the bot can't hold a WS open (degraded mode). Default path is streaming.

Push direction (MM → user):

```
Moses Manager (inside Moses)
   │ wants to message a user (deploy succeeded, etc.)
   ▼
Workspace-tool call: moses-chat-bot exposes POST /api/v1/push/messages
   │ (auto-discovered as workspace_moses-chat-bot_pushMessage)
   ▼
moses-chat-bot backend
   │ 1. Resolve (moses_user_id → linked provider chats)
   │ 2. For each linked chat, send message via provider adapter
   ▼
Telegram Bot API → user's phone
```

## 4. Auth model — Type C (per-user MCP API keys)

The user-facing flow:

1. User installs moses-chat-bot from marketplace (admin one-time).
2. User opens bot's frontend (embedded in Moses) and clicks **Link Telegram**.
3. The frontend (running inside the iframe under `/apps/<tenant>/moses-chat-bot/`, same-origin with the Moses session cookie) calls `POST /api/v1/api-keys` directly with:
   ```json
   { "name": "telegram:bot:<placeholder>", "profile": "moses-manager-full",
     "expiresAt": "<+90d>" }
   ```
   `credentials: 'include'` carries the `access_token` cookie. Returns the plaintext key once.
   (This requires PLATFORM-1: the user's session must be authorized to request `moses-manager-full`. The handler enforces it.)
4. The frontend forwards the plaintext key + a fresh code-mint to the bot backend: `POST /api/v1/links/codes` with `{ apiKey, expiresInSeconds: 60 }`. Bot stores `(code, moses_user_id, tenant_id, encrypted_api_key, expires_at)` in `pending_links` (60s TTL). The plaintext key never re-enters the frontend after this hop.
5. UI displays the 6-digit code huge with countdown timer.
6. User opens Telegram, talks to `@moses_yourtenant_bot`, sends `/link 123456`.
7. Bot validates the code (constant-time compare). Rate limit: per `provider_user_id`, ≥3 failures = 15 min lockout. Requires the user to have sent `/start` once prior.
8. Bot resolves `(moses_user_id, tenant_id, encrypted_api_key)` from `pending_links`, copies to `chat_relay_links` row, deletes `pending_links` row.
9. Bot replies in Telegram: "Linked successfully. Talk to me anytime."

**Why the frontend mints the key directly rather than the bot-backend doing it on the user's behalf**: the iframe-SDK + `mosesproxy` round-trip is **platform-actions-only** (`platform_action_dispatcher.go` only knows `chat_prompt` and `launch_agent`). Direct `/api/v1/api-keys` cannot travel through that proxy. The frontend's same-origin cookie auth is the cleanest path.

**Key revocation cycle**: user can revoke from Moses UI → bot detects 401 on next moses-backend call → marks link inactive with `deactivation_reason = "platform_401"` → tells Telegram user to re-link. The bot also stores the returned `api_key_id` in `api_key_id_hint` so it can call `DELETE /api/v1/api-keys/:id` on `/unlink` (best-effort).

The minting in step 6 requires **platform GAP-1 fix** (see §8): `CreateUserAPIKeyHandler` must accept `profile` with RBAC gating.

From here on:
- Every Telegram message → bot decrypts the key → forwards as `Authorization: Bearer <key>` to moses-backend.
- The key carries the user's permissions natively. No `X-Moses-User-ID` impersonation.
- User can revoke from Moses UI → bot detects 401 on next use → marks link inactive → tells Telegram user to re-link.

## 5. Provider-adapter abstraction

Generic interface, plug-in pattern. Add Discord/Slack later as ~one new package each.

```go
// internal/provider/provider.go
type Provider interface {
    Name() string                                   // "telegram"
    HandleWebhook(ctx context.Context, body []byte, headers http.Header) ([]InboundMessage, error)
    SendMessage(ctx context.Context, chat ChatRef, msg OutboundMessage) error
    SetupWebhook(ctx context.Context, baseURL string) error
    VerifyWebhookSignature(headers http.Header, body []byte) error
}

type InboundMessage struct {
    Provider       string    // "telegram"
    ProviderUserID string    // telegram user_id as string
    ProviderChatID string    // telegram chat_id as string (1:1 chat = same as user)
    Text           string
    Attachments    []Attachment   // photos, voice notes
    ReceivedAt     time.Time
    RawJSON        []byte         // for audit
}

type OutboundMessage struct {
    Text        string
    Markdown    bool         // platform-specific rendering hint
    ReplyToID   string       // for threaded replies where supported
}

type ChatRef struct {
    Provider       string
    ProviderChatID string
}
```

Provider registry resolved at startup via `internal/provider/registry.go`. v1 ships Telegram only.

## 6. Conversation storage

Three tables (provisioned via app-data git OR app-bundled PostgreSQL via `dependencies.services: ["postgresql"]`; using PostgreSQL for v1 because the relay rate and indexing requirements rule out git-as-DB):

```sql
-- 001_pending_links.sql
CREATE TABLE pending_links (
    code            VARCHAR(6) PRIMARY KEY,
    moses_user_id   UUID NOT NULL,
    tenant_id       UUID NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_pending_links_expires ON pending_links(expires_at);

-- 002_chat_relay_links.sql
CREATE TABLE chat_relay_links (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    moses_user_id        UUID NOT NULL,
    tenant_id            UUID NOT NULL,
    provider             VARCHAR(32) NOT NULL,           -- "telegram"
    provider_user_id     VARCHAR(255) NOT NULL,
    encrypted_api_key    BYTEA NOT NULL,                 -- AES-256-GCM ciphertext
    encryption_key_id    VARCHAR(64) NOT NULL,           -- which DEK was used
    api_key_id_hint      UUID,                           -- moses-backend mcp_api_keys.id (for revoke detection)
    is_active            BOOLEAN NOT NULL DEFAULT true,
    last_used_at         TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deactivated_at       TIMESTAMPTZ,
    deactivation_reason  VARCHAR(64),                    -- "user_unlink" | "key_revoked" | "platform_401"
    -- partial uniqueness must be a separate INDEX in Postgres
);
CREATE UNIQUE INDEX idx_chat_relay_links_active_provider_user
    ON chat_relay_links(provider, provider_user_id) WHERE is_active = true;
CREATE INDEX idx_chat_relay_links_moses_user ON chat_relay_links(moses_user_id, is_active);

-- 003_chat_relay_messages.sql
CREATE TABLE chat_relay_messages (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    link_id             UUID NOT NULL REFERENCES chat_relay_links(id) ON DELETE CASCADE,
    direction           VARCHAR(8) NOT NULL,             -- "in" | "out"
    provider_message_id VARCHAR(255),                    -- for dedup of inbound + correlation
    moses_conversation_id UUID,                          -- chat_conversations.id on the platform side
    text                TEXT NOT NULL,
    metadata            JSONB DEFAULT '{}'::jsonb,       -- attachments, model used, latency, etc.
    occurred_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    error               TEXT                             -- non-null = delivery failed
    -- partial uniqueness moved to a separate INDEX (Postgres syntax requirement)
);
CREATE UNIQUE INDEX idx_chat_relay_messages_provider_msg
    ON chat_relay_messages(provider_message_id, direction) WHERE provider_message_id IS NOT NULL;
CREATE INDEX idx_chat_relay_messages_link_time ON chat_relay_messages(link_id, occurred_at DESC);

-- 004_provider_chat_state.sql
-- One row per (link, provider_chat_id) — for 1:1 Telegram this equals link, but Discord/Slack
-- have N chats per linked user, so the conversation ID is per-chat, not per-link.
CREATE TABLE provider_chat_state (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    link_id                  UUID NOT NULL REFERENCES chat_relay_links(id) ON DELETE CASCADE,
    provider_chat_id         VARCHAR(255) NOT NULL,
    moses_conversation_id    UUID,                       -- reused across turns
    autopilot_enabled        BOOLEAN NOT NULL DEFAULT false, -- local mirror of the per-conversation auto-approve flag (§9)
    autopilot_session_id     UUID,                       -- RETIRED (autopilot-decouple): always NULL; was the tenant-singleton session pointer
    settings                 JSONB DEFAULT '{}'::jsonb,  -- per-chat prefs: notifications, voice_in_enabled, etc.
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(link_id, provider_chat_id)
);
```

**Encryption**:
- Master key Secret format: JSON object `{"keys": {"v1": "<base64-32-bytes>", "v2": ...}, "active": "v1"}`. Loaded once at startup; hot-reloaded on SIGHUP.
- Per-tenant DEK derivation: `dek = HKDF-SHA256(master_keys[v], salt = "moses-chat-bot.v1" || sha256(tenant_id), info = "api-key/v1", L = 32)`. Salt is a constant string prefix + tenant-id digest so two tenants never collide and deployments never silently re-derive under a stale identifier.
- Each row stores `encryption_key_id` = the master-version label (`"v1"`).
- **Rotation**: ops adds `v2` to the master Secret + flips `active` → `v2`. New ciphertexts written under v2. A background sweeper re-encrypts rows whose `encryption_key_id` ≠ active over time; rotation is non-disruptive. A row whose `encryption_key_id` references a master version not in the Secret is **marked inactive** with `deactivation_reason = "master_key_unavailable"` — the user is asked to re-link rather than being silently broken.
- **Master loss recovery**: zero data loss is impossible if the master is lost; users re-link. The K8s Secret should be backed up via existing tenant-level GitOps + restored from there.

## 7. Workspace-tool API surface (MM → user push)

The bot serves OpenAPI at `/api/openapi.json` so Moses auto-discovers these as MCP tools:

| Method | Path | Operation ID | Purpose |
|--------|------|--------------|---------|
| POST | `/api/v1/push/message` | `pushMessage` | Send a message to a specific user's linked chats. Body: `{ moses_user_id, text, markdown?, provider_filter?: ["telegram"], chat_filter?: [chat_id] }`. |
| GET | `/api/v1/links` | `listLinks` | List active links for the calling tenant. MM can ask "who has Telegram linked?". |
| POST | `/api/v1/links/:id/notify` | `notifyLink` | Send to a single link by ID. Cheaper than `pushMessage` if MM already knows the link. |
| GET | `/api/v1/messages` | `listRecentMessages` | Pull recent relay history for a user (audit / context for MM). Limited to last 100. |

Moses platform's `SanitizeToolName` (`backend/internal/services/openapi_parser.go:417`) replaces non-alphanumeric with underscores in the tool key. The app slug `moses-chat-bot` therefore becomes the MCP-tool prefix `moses_chat_bot`. The four endpoints surface as:

- `workspace_moses_chat_bot_pushMessage`
- `workspace_moses_chat_bot_listLinks`
- `workspace_moses_chat_bot_notifyLink`
- `workspace_moses_chat_bot_listRecentMessages`

Caller authorization: the workspace-tool wedge already authenticates via `MOSES_PLATFORM_API_KEY` mounted into MM's containers. We additionally enforce that the calling tenant matches the link's tenant before sending — defense in depth.

### Caller authentication (CHAT-y3u follow-up)

The workspace-tool surface (`/api/v1/push/*`, `/api/v1/workspace/*`) is externally reachable via the ingress (`helm/templates/ingress.yaml` routes `/api/` to the backend service). The bot therefore enforces a bearer-token gate as the first middleware on that surface:

- **Middleware**: `backend/internal/handler/middleware/platform_auth.go::RequirePlatformAPIKey`
- **Expected token**: the bot reads `MOSES_PLATFORM_API_KEY` from the env (mounted by Moses when the `moses-platform` integration grant is approved — see `moses-app.config.json` `integrations.required[0]`).
- **Compare**: `crypto/subtle.ConstantTimeCompare` against the inbound `Authorization: Bearer <token>` header.
- **Fail-closed**: if `MOSES_PLATFORM_API_KEY` is unset, every request is rejected with `503 platform_key_unset`. The gate refuses to serve until the integration is wired up.
- **Local-dev escape hatch**: setting `BOT_PLATFORM_AUTH_DISABLED=true` bypasses the bearer check (the middleware logs a warn on every request when set). Never use this outside a developer laptop.

Only after the bearer gate passes does the `MosesHeaders` middleware extract `X-Moses-Tenant-ID` and stamp it into context — i.e. the tenant header is trustworthy only because we've already proved the caller is the platform proxy. Cross-tenant calls still surface a 403 from the handler-layer tenant binding check (`handlePushMessage` / `handleNotifyLink`), keeping the defense-in-depth note above intact.

## 8. Platform gap-close (PR against moses-platform-prep)

**Single gap identified during verification**: `backend/internal/api/middleware_apikey.go:329 CreateUserAPIKeyHandler` does not accept a `profile` field. User-minted keys end up with empty profile, which means `allowedTools` is empty (line 149 of middleware_apikey.go: profile-based fallback only fires when `mcpKey.Profile != ""`) — the key is effectively unusable.

**Fix scope** (narrow, per user decision):

1. Add `Profile string` to the request body of `CreateUserAPIKeyHandler`.
2. Whitelist of allowed profiles for user self-mint: `external-minimal`, `moses-manager-full`. (Autonomous and agent profiles remain admin-only — tracked but out of scope.)
3. RBAC gating per profile:
   - `external-minimal`: existing `CREATE MCP_API_KEYS` permission.
   - `moses-manager-full`: requires `USE AI` permission AND `CREATE MCP_API_KEYS`. (Already the gate for using MM in-browser.)
4. Default profile when omitted: `external-minimal` (preserves current behavior).
5. Audit log: log the chosen profile on key creation.
6. Add a test covering each allowed profile + a rejected one.

That's all. Single-file change + test. Estimated ~80 LOC.

## 9. Autopilot enablement from the bot (per-conversation auto-approve)

> **Model change (autopilot-decouple).** Autopilot is no longer a tenant-singleton
> autonomous *session*. It is **auto-approval of Moses Manager's own platform MCP
> calls, scoped per MM conversation**. Each linked provider chat binds one Moses
> conversation (`provider_chat_state.moses_conversation_id`); turning autopilot on
> flips *that conversation's* flag. Autopilot **launches nothing on its own** — the
> user tells Moses Manager what to build and MM plans and launches the work
> (bounded lanes + depth) from inside the conversation. There is no tenant
> singleton, no cross-user refusal, no concurrency/timeout budget to report, and no
> terminal session to poll.

The user can type `/autopilot start` in Telegram. The bot:

1. Decrypts the link's API key and builds a per-user platform client.
2. Resolves the chat's bound Moses conversation, creating one (`POST /api/v1/chat/conversations`) and persisting its id when the chat has not opened a thread yet — autopilot is per conversation, so there must be one to flag.
3. Flips the flag: `PATCH /api/v1/chat/conversations/:id/autopilot` with `{ "enabled": true }`. RBAC: the user needs `USE AI` on the conversation (the same gate as using MM in-browser); a 403 surfaces a friendly "you don't have permission" message and a 401 deactivates the link with `platform_401`.
4. Mirrors the flag locally on `provider_chat_state.autopilot_enabled` (the platform owns the authoritative value on `chat_conversations.autopilot_enabled`).
5. Reports back: "Autopilot is ON for this chat. I'll auto-approve Moses Manager's actions here — just tell me what to build…".
6. `/autopilot stop` → `PATCH …/autopilot` with `{ "enabled": false }`.
7. `/autopilot status` → `GET /api/v1/chat/conversations/:id`, reporting ON/OFF (and reconciling the local mirror to the platform value).

**No sweeper.** There is no terminal autonomous-session state to reconcile, so the old 60s polling sweeper is removed. Completion / progress notices reach the user through the workspace push surface (`notifyLink` / `pushMessage`, §7), which Moses Manager calls on its event-driven no-gap finishing path.

When autopilot is ON, MM auto-approves its own platform calls and may launch work (`moses_launch` over lanes, bounded by depth) directly. The bot needs nothing special for this — the user's `moses-manager-full` API key carries the permissions; auto-approval is gated by the per-conversation flag the bot just set.

**Note**: minting `moses-manager-autonomous`-profile keys is admin-only (out of scope per §8) and is no longer relevant to Telegram autopilot — autopilot is enabled per conversation via the flag above, not at API-key-profile level.

## 10. Mobile-ready frontend (admin / linking UI)

Embedded in Moses via iframe (subpath `/apps/<tenant>/moses-chat-bot/`). Responsive (works in Moses desktop AND in Tauri installer's webview). Pages:

| Route | Purpose |
|-------|---------|
| `/` | Dashboard: list of my active links, last-used timestamps, "Link new chat" button. |
| `/link/new` | Pick provider → generate 6-digit code → poll for completion → show success. |
| `/links/:id` | Detail: chat history (last 100 turns), settings toggles, **Unlink** button. |
| `/messages` | Relay history across all my links with search + filter. |
| `/settings` | Per-user: default notification preferences, do-not-disturb hours, autopilot defaults. |

Design language: matches Moses' Bento Grid + 4px spacing. Uses Tailwind for fast styling. Layout works at 320px (small phones embedded in Tauri). Voice input toggle on `/settings`.

Stack: React 19 + TypeScript + Vite + Tailwind. State via Zustand. iframe-SDK auto-loaded for in-Moses session continuity.

## 11. Telegram adapter specifics

- **Bot connection (moses-chat-bot-qcq)**: a tenant admin connects a bot entirely in-app via the "Connect Telegram" wizard (`frontend/src/pages/ConnectTelegram.tsx`, route `/settings/telegram`). Telegram bots can only be created by a human through @BotFather — the wizard does NOT emulate BotFather; it hands the admin off via a `https://t.me/botfather` deep link + copy-paste `/newbot` commands, then takes the resulting token back through a paste field. After the paste there is nothing else for the admin to do: long-polling (below) means no webhook URL, no public-access change, and no HTTPS/tunnel setup.
- **Token at rest**: the bot token is stored encrypted per-tenant in the `telegram_bot_config` table (one row per tenant), sealed under the existing AES-256-GCM crypto envelope (`internal/service/crypto`, tenant-keyed DEK) — never plaintext. `encryption_key_id` records the master-key version so it survives rotation. The `TELEGRAM_BOT_TOKEN` env var remains a **bootstrap/legacy fallback**: it is used by `botconfig.LoadAtStartup` only when no `telegram_bot_config` row exists.
- **Inbound mode — long-polling by default (moses-chat-bot-9so)**: the bot receives messages by long-polling the Telegram `getUpdates` method, NOT by webhook. A webhook forces the deployed app to be publicly reachable, which conflicts with the Moses per-app auth gate; long-polling is purely outbound, so it works behind the gate, on localhost, with no tunnel and no public exposure. The poll loop (`provider/telegram/pollloop.go`) `deleteWebhook`s first (Telegram returns 409 from `getUpdates` while a webhook is active), then calls `getUpdates` with a ~30s long-poll `timeout`, `allowed_updates=["message"]`, and an `offset` advanced to `max(update_id)+1`. The offset is held **in memory only** — on restart the loop re-fetches from offset 0, but the relay dedups by `provider_message_id`, so at-most-once delivery still holds. The loop respects context cancellation for a clean shutdown, backs off transient errors (1s→30s cap), and stops on a revoked token (`ErrUnauthorized`). `getUpdates` is single-consumer (Telegram hands each update to exactly one caller), so exactly one poll loop may run per bot token — the deployment keeps `replicas: 1`; scaling out would require webhook mode or a leader-elected single poller (a future bead).
- **Inbound mode — webhook is opt-in**: webhook delivery is enabled only when the `BOT_WEBHOOK_PUBLIC_URL` env var is set. In that mode `botconfig.Connect` registers a webhook at that base URL + `/api/v1/providers/telegram/webhook` (instead of starting a poll loop) and generates a random `webhook_secret` passed as `setWebhook`'s `secret_token`; Telegram echoes it in the `X-Telegram-Bot-Api-Secret-Token` header, which the live adapter verifies per request. The webhook route is mounted unconditionally regardless of mode; in long-polling mode it simply never receives traffic (Telegram is never told the URL) and returns 503 when no bot is connected.
- **Endpoints** (`internal/handler/telegram_config.go`): `GET /api/v1/provider/telegram/info` (tenant read, any member — backs the honest LinkNew states); `POST` / `DELETE /api/v1/provider/telegram/connect` (tenant-admin gated via `middleware.RequireTenantAdmin`, which reads the role from the platform `/auth/me` membership). `Connect` validates the token with `getMe`, encrypts + upserts, calls `setMyCommands`, registers the in-process adapter, and — in the default mode — starts the poll loop; all at runtime, no redeploy.
- **Dynamic adapter** (`internal/service/botconfig`): on startup the adapter is hydrated from the DB; on connect it is swapped in the shared provider registry. `botconfig` also owns the poll-loop lifecycle — it starts the loop on `Connect`/`LoadAtStartup` (default mode), stops it on `Disconnect`, and restarts it when the adapter is swapped. Both the webhook path and the poll loop funnel through the same `updateToInbound` Update→`InboundMessage` conversion, so the relay is entirely mode-agnostic.
- Long messages: Telegram caps at 4096 chars. Bot chunks responses with sensible word-boundary splitting.
- Voice in: deferred to v1.1. The platform does not currently expose a transcription tool the bot could call; v1.1 ships a Whisper sidecar container declared via `dependencies.services` and invoked directly by the bot backend. v1 rejects voice notes politely.
- Photo in: forwards photo URL to MM as a message attachment; MM handles via its multimodal path.

## 12. Slash commands (Telegram)

| Command | Action |
|---------|--------|
| `/start` | Welcome message + linking instructions. |
| `/link <code>` | Complete linking using code minted in web UI. |
| `/unlink` | Soft-unlink: marks link inactive but preserves history. |
| `/help` | List commands. |
| `/use <tenant_slug>` | For multi-tenant users, switch active tenant. |
| `/tickets` | Show user's open tickets (calls MM with structured prompt). |
| `/status` | Show platform status / whether autopilot is on for this chat. |
| `/autopilot start\|stop\|status` | Turn per-conversation auto-approve on/off (see §9). |
| `/clear` | Start a fresh Moses conversation (new chat_conversation row). |
| `/dnd <duration>` | Snooze outbound pushes for N hours. |

Non-command messages → forwarded as regular chat to MM.

## 13. moses-app.config.json

```jsonc
{
  "name": "moses-chat-bot",
  "version": "0.1.0",
  "displayName": "Chat Bot Bridge",
  "description": "Bridge Moses Manager to mobile chat (Telegram, Discord, Slack)...",
  "appType": "hybrid",
  "entrypoint": "index.html",
  "templateApiVersion": "moses-manager.eu/v1",
  "embedding": { "framing": "moses-only" },
  "displayLocations": ["apps"],
  "permissions": [],
  "skills": ["skills/bot-architecture.md"],
  "apiEndpoints": {
    "basePath": "/api/v1",
    "healthPath": "/health",
    "specPath": "/api/openapi.json"
  },
  "autoRegisterTool": true,
  "appData": { "enabled": false },  // We use postgres; app-data git is overkill.
  "helm": { "chartPath": "helm" },
  "docker": {
    "files": [
      { "name": "frontend", "dockerfile": "frontend/Dockerfile", "context": "frontend" },
      { "name": "backend",  "dockerfile": "backend/Dockerfile",  "context": "backend"  }
    ]
  },
  "services": {
    "frontend": {
      "port": 8080,
      "healthCheck": { "enabled": true, "path": "/health" },
      "ingress": { "enabled": true },
      "resources": { "cpu": { "request": "50m", "limit": "200m" }, "memory": { "request": "64Mi", "limit": "256Mi" } }
    },
    "backend": {
      "port": 8080,
      "healthCheck": { "enabled": true, "path": "/health" },
      "resources": { "cpu": { "request": "100m", "limit": "500m" }, "memory": { "request": "128Mi", "limit": "512Mi" } }
    }
  },
  "dependencies": { "services": ["postgresql"] },
  "integrations": {
    "required": [
      {
        "type": "moses-platform",
        "key": "default",
        "scopes": ["chat_relay", "workspace_push"],
        "envMapping": { "apiKey": "MOSES_PLATFORM_API_KEY", "apiUrl": "MOSES_PLATFORM_API_URL" }
      }
    ]
  },
  "validation": {
    "enabled": true,
    "commands": [
      { "name": "backend-vet",  "run": "cd backend && go vet ./...",  "required": true },
      { "name": "backend-test", "run": "cd backend && go test ./...", "required": true },
      { "name": "frontend-lint","run": "cd frontend && npm install --include=dev --ignore-scripts && npm run lint", "required": true },
      { "name": "frontend-test","run": "cd frontend && npm test -- --run", "required": true }
    ]
  }
}
```

## 14. Test plan

- **Unit**: provider adapter contract tests, encryption round-trip, slash-command parser, message chunking, dedup logic.
- **Integration (backend)**: stub Telegram + stub moses-backend → drive full inbound/outbound flow, assert DB state and outbound calls.
- **Integration (with platform)**: spin up moses-backend in a test container, mint a real user key, drive the bot, assert chat conversations land in `chat_conversations` and are reused across turns.
- **Frontend**: component tests for linking flow, accessibility (axe), responsive snapshots at 320/768/1280.
- **E2E**: a Playwright run that links a fake Telegram user → sends "hello" → asserts MM-style response → asserts row in `chat_relay_messages`.

## 15. Open architecture decisions resolved

- **DB**: PostgreSQL via `dependencies.services` (NOT app-data git — relay rate + indexing rule out git).
- **First provider**: Telegram only; adapter pattern proven by Telegram being real, others as beads.
- **Push direction**: workspace-tool OpenAPI surface (MM-discoverable), not webhook trigger rules. Trigger rules can additionally fan out by pointing their `webhook` action at our push endpoint — but that's an app-config concern, not a bot capability.
- **Platform PR**: narrow profile-gate PR only.

## 16. Release plan

- v0.1.0: Telegram inbound + outbound MM relay + linking + push API + autopilot start/stop/status + slash commands listed above + frontend admin shell. Marketplace-published.
- v0.2.0: Voice-in via Whisper sidecar; multi-message-context (multi-turn history accumulation per chat).
- v0.3.0: Discord adapter.
- v0.4.0: Slack adapter.
