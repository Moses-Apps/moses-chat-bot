-- Two-sided link confirmation and a verified key owner.
--
-- A code is created in Moses by a person (with a key the bot verified is theirs:
-- key_owner_id = moses_user_id). A Telegram account CLAIMS it with /link, and the
-- link only becomes active once BOTH sides confirmed: the Telegram owner (after
-- being shown whose Moses account and workspace it is) and the Moses user who
-- created the code (after seeing which Telegram account claimed it).
ALTER TABLE pending_links
    ADD COLUMN IF NOT EXISTS key_owner_id             UUID,
    ADD COLUMN IF NOT EXISTS moses_user_name          TEXT,
    ADD COLUMN IF NOT EXISTS workspace_name           TEXT,
    ADD COLUMN IF NOT EXISTS claimed_provider         VARCHAR(32),
    ADD COLUMN IF NOT EXISTS claimed_provider_user_id VARCHAR(255),
    ADD COLUMN IF NOT EXISTS claimed_provider_name    TEXT,
    ADD COLUMN IF NOT EXISTS claimed_at               TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS provider_confirmed_at    TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS moses_confirmed_at       TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_pending_links_claimant
    ON pending_links(claimed_provider, claimed_provider_user_id)
    WHERE claimed_provider_user_id IS NOT NULL;

ALTER TABLE chat_relay_links ADD COLUMN IF NOT EXISTS key_owner_id UUID;
