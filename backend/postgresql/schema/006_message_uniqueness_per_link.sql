-- Telegram message ids are only unique per chat, not across users. The old
-- global unique index made one person's message collide with another's, so the
-- second insert failed and that history row (and its dedup record) was lost.
-- Uniqueness is per link.
DROP INDEX IF EXISTS idx_chat_relay_messages_provider_msg;

CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_relay_messages_link_provider_msg
    ON chat_relay_messages(link_id, provider_message_id, direction)
    WHERE provider_message_id IS NOT NULL;
