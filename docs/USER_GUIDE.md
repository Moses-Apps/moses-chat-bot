# User Guide

Everything you need to use Moses from your phone via Telegram.

## Getting started

Prerequisites:

- Your Moses tenant has **Chat Bot Bridge** installed. If you can't find it in
  the Apps grid, ask your tenant admin to install it
  ([Admin Guide](./ADMIN_GUIDE.md)).
- You can create an API key in Moses (Settings, API keys). The bot cannot create
  one for you: Moses mints keys only for you, signed in, after you confirm your
  password.
- You can use AI in Moses (the `USE AI` permission, identical to the gate for
  the in-browser Moses Manager).
- A Telegram account on your phone.

### Linking your Telegram

1. Open Moses → **Apps** → **Chat Bot Bridge**.

   ![Dashboard with no links](../screenshots/dashboard.png)

2. In Moses open **Settings, API keys** and create a key with the profile
   `external-minimal` and a lifetime of 30 days (or shorter). Copy it: Moses shows
   it once. Do not pick a broader profile: the bot refuses keys it can see are broader,
   and a broad key stored by a chat bot is a bigger risk than the bot needs.

3. Back in **Chat Bot Bridge** click **Link new chat**, pick **Telegram**, click
   **Continue**, paste the key and click **Generate code**. The bot checks the key
   with Moses and stores it encrypted; the page forgets it. A code appears with a
   60-second countdown.

   ![Link new chat](../screenshots/link-new.png)

   When the key expires (7, 30 or 90 days) Telegram stops working until you link
   again. To cut access earlier, revoke the key in Moses.

4. On your phone, open Telegram and start a conversation with your tenant's bot
   (your admin will tell you the bot's @-handle).

5. Send `/start` once to register your Telegram user.

6. Send `/link 123456` (replace with your code). The bot answers with the Moses
   account and workspace the code belongs to and asks you to reply **YES**. Check
   the name: only continue if it is your own account.

7. Reply `YES`. Then, in the Moses page, check that the Telegram account shown
   is yours and click **Yes, this is my account**. Both sides must confirm; only
   then the bot says it is linked.

8. Back in the bot's web UI, the new link appears in your dashboard. You can
   open it for chat history and settings.

   ![Link detail](../screenshots/link-detail.png)

On a phone-sized screen the UI compacts to a single column:

![Mobile dashboard](../screenshots/mobile-dashboard.png)
![Mobile link new](../screenshots/mobile-link-new.png)

## Sending messages

Once linked, the bot relays anything you type to your Moses Manager, as you. You
can ask it to read tickets, run queries, draft commits, kick off deployments,
anything you do in the in-browser chat, except decisions Moses reserves for you
signed in to Moses: approving a held action and switching autopilot. If Manager
waits for an approval, approve it in Moses.

```text
You:    What tickets are in REVIEW right now?
Bot:    [sends Manager's answer as one or more Telegram messages; later
         answers for long-running work arrive on their own for about 20 minutes]
```

![Telegram chat](../screenshots/telegram-chat.png)

Long responses are split at word boundaries to stay under Telegram's 4096-char
cap. The bot persists each turn pair so you can scroll relay history in the
admin UI.

Conversation reuse: each Telegram chat keeps the same Moses conversation across
turns, so MM has continuity. Use `/clear` to start fresh.

## Slash commands

| Command | What it does |
|--------|--------------|
| `/start` | Welcome message + linking instructions. Send this once before `/link`. |
| `/link <code>` | Complete linking using the 6-digit code from the web UI. |
| `/unlink` | Unlink: marks your link inactive and deletes the stored key (history stays until it expires). Revoke the key in Moses too. |
| `/help` | List commands. |
| `/use <tenant_slug>` | Not supported yet: it only explains how to switch. |
| `/tickets` | Show your open tickets (calls MM with a structured prompt). |
| `/status` | Show platform status and whether autopilot is on for this chat. |
| `/autopilot status` | Show whether auto-approve is on for this chat's conversation (it is switched in Moses). |
| `/autopilot start`, `/autopilot stop` | Explain that autopilot is switched in Moses, not from Telegram. |
| `/clear` | Start a fresh Moses conversation (new chat row). |
| `/dnd <duration>` | Not wired yet. |

Anything that isn't a `/` command is forwarded to Moses Manager as a regular
chat message.

## Autopilot

Autopilot means **auto-approve** for one conversation: Moses Manager acts on its
own actions there without asking you each time. Only you, signed in to Moses,
can switch it, on purpose: a chat message must never be able to approve actions.
So `/autopilot start` and `/autopilot stop` only tell you that. Open the
conversation in Moses and use its Autopilot toggle; `/autopilot status` shows
the current state.

## Settings

Open **Chat Bot Bridge** → **Settings** to configure:

![Settings](../screenshots/settings.png)

- **Notifications**: which event types you want push notifications for
  (deploy success / failure, ticket transitions, approval requests).
- **Do-not-disturb hours**: a daily window during which the bot holds outbound
  pushes. Inbound (you → MM) is never suppressed.
- **Autopilot defaults**: pre-fills the params for `/autopilot start`.

**These settings are advisory, and not all are wired.** (Do-not-disturb is not implemented yet.) The bot stores them per-user in your browser's
`localStorage`, and Moses Manager's chat-bot skill reads them when deciding
what to push. They don't survive switching browsers or devices — cross-device
sync is planned for a later release. If you reinstall your browser, you'll
re-do these.

## Privacy

What the bot stores about you:

- Your **encrypted Moses API key** (AES-256-GCM, tenant-derived DEK).
- Your **Telegram user ID**, paired with your Moses user ID.
- **Message text** you sent and received via the bot, persisted for audit. A
  retention sweep is a v1.1 follow-up; today, history accumulates.
- The **Moses conversation IDs** linked to each chat.

What the bot does **not** store:

- Your raw Telegram credentials. The bot talks to Telegram via the bot token
  your admin configured — never your Telegram session.
- Photos or attachments. v1 captures only the Telegram `file_id` for audit;
  no media is downloaded.
- Transcribed voice. Voice notes are politely rejected in v1; Whisper-based
  transcription is in the v0.2.0 roadmap.

For data-export or deletion, use the existing Moses data-export path in your
user settings. Full data-handling details: [PRIVACY.md](./PRIVACY.md).

## Troubleshooting

**"Your Moses key was revoked"**

The bot detected a 401 from the platform on your behalf. Something invalidated
your key (you or an admin revoked it in Moses UI, or master-key rotation hit a
ciphertext under an unavailable master version). Re-link from the web UI.

**"Send /start first"**

Telegram doesn't let bots message you until you've initiated. Send `/start` to
the bot, then try `/link <code>` again.

**"Autopilot is off for this chat"**

Auto-approve isn't on for this chat. Turn it on with `/autopilot start`, then
tell Moses Manager what to build.

**"You don't have permission to enable autopilot"**

Enabling autopilot needs the `USE AI` permission (the same one required to use
Moses Manager in the browser). Ask a workspace admin to grant it.

**Code expired**

The 6-digit linking code is valid for 60 seconds. Click **Link new chat** again
to mint a fresh one.

**3 failed `/link` attempts**

The bot locks out further attempts from your Telegram account for 15 minutes.
Wait, then mint a fresh code (the old one has expired anyway).

**Telegram says "this bot has no messages"**

You haven't sent `/start` yet — Telegram hides messages from bots you haven't
contacted. Send `/start` once and the relay starts working.

**My response was cut off**

Telegram caps messages at 4096 chars; longer MM replies are split into multiple
messages on word boundaries. Scroll back — the rest is right above.

## FAQ

**Can I link more than one Telegram account?**

One active link per (Moses user, Telegram user) pair. You can `/unlink` and
re-link with a different Telegram account; history is preserved.

**Can two Telegram accounts share one Moses user?**

No — the link is uniquely keyed on `(provider, provider_user_id)`. Each Telegram
account links once.

**Does the bot see my plaintext API key?**

The backend sees it once during linking, encrypts it with AES-256-GCM under a
tenant-derived DEK, stores the ciphertext, and never logs the plaintext. On
every relay, the bot decrypts in-memory and forwards as a bearer token.

**What happens if I uninstall the app from my tenant?**

Your active link rows are soft-deleted on uninstall. Your API key in Moses
remains until you revoke it from Moses UI — uninstalling the bot does not
auto-revoke. Re-installing later requires re-linking; ciphertexts encrypted
under the previous master key cannot be reused.

**Can the bot read my other Moses chats?**

Only via the same API surface your in-browser chat uses. Your API key carries
your permissions and nothing more; there's no impersonation or elevated access.
