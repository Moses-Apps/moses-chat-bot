# moses-chat-bot — Developer Quick Reference

> First-party Moses app that bridges Moses Manager chats to mobile messengers (Telegram first; Discord/Slack later). Lives at `../moses-chat-bot` in the Moses ecosystem workspace. Built from the `fullstack-chat` template pattern.

## What this is

A self-contained marketplace app. Each tenant installs it once; per-user links via a `/link <code>` flow. Auth model: the person creates an `external-minimal` (30 day) API key in Moses and pastes it (the app runs on its own origin with no Moses session and cannot mint one); the bot checks it, stores it encrypted, and acts with it. The bot does not impersonate; the key carries the person's permissions.

Inbound (Telegram → Moses): long-poll (webhook opt-in) → resolve link → `POST /api/v1/ai/chat/stream` with the person's bearer → poll `GET /api/v1/chat/conversations/:id/messages` for the answer (and later answers) → Telegram.

Outbound (Moses → person): the app publishes four OpenAPI operations (`pushMessage`, `listLinks`, `notifyLink`, `listRecentMessages`); each acts only for the calling user (`X-Moses-User-ID` from the workspace-tool proxy).

Who is calling the admin UI comes only from the gateway identity headers (`X-Moses-User-ID`, `X-Moses-Tenant-ID`, `X-Moses-App-Role`). The browser never calls the Moses API. Rules to keep: no root-relative fetches, no cookies/CSRF tokens, no third-party origins (`frontend/src/test/appOrigin.test.ts`), one version everywhere (`backend/tests/release`), only caller-bound operations in `openapi.json`.

**Read SPEC.md first.** It's the canonical design. CLAUDE.md only points at it.

## Tech stack

- Backend: Go 1.27 + standard library HTTP + pgx against PostgreSQL.
- Frontend: React 19 + TypeScript 7 + Vite 8 + Tailwind 4 + React Compiler + TanStack Query + Zustand.
- Container: same multi-stage pattern as `fullstack-chat`.
- Helm: chart with hardened deployments, service, bundled postgres 16, master-key secret.

## Repo layout (planned)

```
moses-chat-bot/
├── SPEC.md                    # Canonical design (READ THIS)
├── CLAUDE.md                  # This file
├── README.md
├── moses-app.config.json      # App metadata + workspace-tool registration
├── .beads/                    # Beads tracker (issue prefix: moses-chat-bot)
├── backend/
│   ├── cmd/server/main.go
│   ├── internal/
│   │   ├── config/            # MOSES_* + bot-specific env vars
│   │   ├── db/                # PostgreSQL access (sqlc)
│   │   ├── handler/           # HTTP handlers (webhook, push API, links, etc.)
│   │   ├── service/
│   │   │   ├── linker/        # Linking flow + key minting via moses-backend
│   │   │   ├── relay/         # Inbound + outbound message routing
│   │   │   ├── autopilot/     # Autonomous session helpers
│   │   │   └── crypto/        # AES-256-GCM key envelope
│   │   ├── provider/
│   │   │   ├── provider.go    # Interface
│   │   │   ├── registry.go    # Active provider list
│   │   │   └── telegram/      # Adapter
│   │   ├── mosesclient/       # Typed wrapper around moses-backend API
│   │   └── mosesproxy/        # Vendored from fullstack-chat (iframe SDK proxy)
│   ├── postgresql/schema/     # Numbered .sql files (001_, 002_, ...)
│   └── api/openapi.json       # Workspace-tool OpenAPI spec
├── frontend/
│   ├── src/
│   │   ├── pages/             # Dashboard / LinkNew / LinkDetail / Messages / Settings
│   │   ├── components/        # Bento layout + shared UI
│   │   ├── lib/api.ts         # axios + iframe-SDK
│   │   └── stores/            # Zustand
│   └── ...
├── helm/                      # Chart + templates
└── skills/                    # bot-architecture.md (injected into agent pods)
```

## Build verification (no deploy needed)

```bash
cd backend && go vet ./... && go test ./... && go build ./...
cd frontend && npm ci && npm run lint && npm test && npm run build
```

## Deploy locally

Once moses-platform-prep is running and the bot is registered as a workspace tool:

```bash
# From the bot repo
make deploy-local   # builds local images, helm upgrade --install
```

(Make target lands as part of T-INFRA-1.)

## Coding standards

Same as moses-platform-prep's `coding-standards/MOSES_BACKEND_STANDARDS.md` and `MOSES_UI_UX_STANDARDS.md`. In particular:
- Tenant isolation on every query (`tenant_id` always in WHERE).
- No comments-as-narration (well-named identifiers do the talking).
- Forward-only schema migrations (numbered `.sql` files; never edit applied DDL).
- 4px spacing grid + WCAG 2.1 AA accessibility.

## Beads workflow

This repo uses beads with prefix `moses-chat-bot-*`. Common loop:

```bash
bd ready                    # find available work
bd show <id>                # see acceptance criteria
bd update <id> --status=in_progress
# ...do the work...
bd close <id>
bd sync                     # commit beads changes
```

## Platform gaps (no supported path today)

- An app cannot chat for a person without a human in the loop; hence the pasted key. Proposal: a standing, revocable, narrow delegated-chat grant per person.
- App Service identity headers are forgeable by any pod in the namespace.
- A conversation created with a key cannot declare its app scope, so the bot's own tools are not reachable from its chats.
