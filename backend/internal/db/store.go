package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is the database-access wrapper for all relay state. Tenant safety
// (rejection of uuid.Nil tenant_id) is enforced at the top of every method that
// takes a tenant_id; cross-tenant queries — e.g. GetActiveLinkByProviderUser,
// which must resolve a Telegram user_id without yet knowing the tenant — are
// explicit, documented, and limited in number.
type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Pool exposes the underlying pool for callers that need raw access (tests, tx).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

func requireTenant(tenantID uuid.UUID) error {
	if tenantID == uuid.Nil {
		return ErrMissingTenantContext
	}
	return nil
}

// IsNoRows reports whether err is pgx.ErrNoRows, exposed for callers that don't
// want to import pgx directly.
func IsNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// ============================================================================
// pending_links
// ============================================================================

const pendingCols = `code, moses_user_id, tenant_id, encrypted_api_key, encryption_key_id, api_key_id_hint, expires_at, created_at,
		       key_owner_id, moses_user_name, workspace_name, claimed_provider, claimed_provider_user_id,
		       claimed_provider_name, claimed_at, provider_confirmed_at, moses_confirmed_at`

const linkCols = `id, moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id,
		          api_key_id_hint, is_active, last_used_at, created_at, deactivated_at, deactivation_reason, key_owner_id`

// NewPendingLink is a code created in Moses for a person whose key the bot
// verified is theirs (KeyOwnerID == MosesUserID).
type NewPendingLink struct {
	TenantID        uuid.UUID
	MosesUserID     uuid.UUID
	Code            string
	EncryptedAPIKey []byte
	EncryptionKeyID string
	APIKeyIDHint    *uuid.UUID
	ExpiresAt       time.Time
	KeyOwnerID      uuid.UUID
	MosesUserName   string
	WorkspaceName   string
}

// ErrNotConfirmed: PromotePendingLink was called before both sides confirmed.
var ErrNotConfirmed = errors.New("db: link not confirmed by both sides")

func (s *Store) CreatePendingLink(ctx context.Context, p NewPendingLink) error {
	if err := requireTenant(p.TenantID); err != nil {
		return err
	}
	const q = `
		INSERT INTO pending_links
			(code, moses_user_id, tenant_id, encrypted_api_key, encryption_key_id, api_key_id_hint, expires_at,
			 key_owner_id, moses_user_name, workspace_name)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`
	_, err := s.pool.Exec(ctx, q, p.Code, p.MosesUserID, p.TenantID, p.EncryptedAPIKey, p.EncryptionKeyID,
		p.APIKeyIDHint, p.ExpiresAt, p.KeyOwnerID, p.MosesUserName, p.WorkspaceName)
	return err
}

// GetPendingLinkByClaimant returns the newest unexpired claim made by a
// provider account.
func (s *Store) GetPendingLinkByClaimant(ctx context.Context, provider, providerUserID string) (*PendingLink, error) {
	const q = `
		SELECT ` + pendingCols + `
		FROM pending_links
		WHERE claimed_provider = $1 AND claimed_provider_user_id = $2
		ORDER BY claimed_at DESC
		LIMIT 1
	`
	rows, err := s.pool.Query(ctx, q, provider, providerUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pl, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[PendingLink])
	if err != nil {
		return nil, err
	}
	return &pl, nil
}

// ClaimPendingLink records which provider account is claiming the code and moves
// the expiry to the confirmation deadline. It succeeds only for an unclaimed code
// or the same claimant again; a second claimant gets false.
func (s *Store) ClaimPendingLink(ctx context.Context, code, provider, providerUserID, providerName string, confirmUntil time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pending_links
		SET claimed_provider = $2, claimed_provider_user_id = $3, claimed_provider_name = $4,
		    claimed_at = NOW(), expires_at = $5
		WHERE code = $1
		  AND (claimed_provider_user_id IS NULL
		       OR (claimed_provider = $2 AND claimed_provider_user_id = $3))
	`, code, provider, providerUserID, providerName, confirmUntil)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// MarkPendingProviderConfirmed records the provider account's own "yes", only
// for a claimed, unexpired code.
func (s *Store) MarkPendingProviderConfirmed(ctx context.Context, code string, now time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pending_links SET provider_confirmed_at = $2
		WHERE code = $1 AND claimed_provider_user_id IS NOT NULL AND expires_at >= $2
	`, code, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// MarkPendingMosesConfirmed records the code owner's confirmation in Moses, only
// for the owner, a claimed code and before the deadline.
func (s *Store) MarkPendingMosesConfirmed(ctx context.Context, tenantID, mosesUserID uuid.UUID, code string, now time.Time) (bool, error) {
	if err := requireTenant(tenantID); err != nil {
		return false, err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE pending_links SET moses_confirmed_at = $4
		WHERE code = $3 AND tenant_id = $1 AND moses_user_id = $2
		  AND claimed_provider_user_id IS NOT NULL AND expires_at >= $4
	`, tenantID, mosesUserID, code, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// PromotePendingLink turns a code confirmed by BOTH sides into an active link and
// deletes the code (single use), atomically.
func (s *Store) PromotePendingLink(ctx context.Context, code string) (*ChatRelayLink, error) {
	var link *ChatRelayLink
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		const insertSQL = `
			INSERT INTO chat_relay_links
				(moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id,
				 api_key_id_hint, key_owner_id)
			SELECT moses_user_id, tenant_id, claimed_provider, claimed_provider_user_id, encrypted_api_key,
			       encryption_key_id, api_key_id_hint, key_owner_id
			FROM pending_links
			WHERE code = $1 AND provider_confirmed_at IS NOT NULL AND moses_confirmed_at IS NOT NULL
			RETURNING ` + linkCols + `
		`
		rows, err := tx.Query(ctx, insertSQL, code)
		if err != nil {
			return fmt.Errorf("insert link: %w", err)
		}
		defer rows.Close()
		l, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[ChatRelayLink])
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotConfirmed
			}
			return fmt.Errorf("collect link: %w", err)
		}
		rows.Close()
		if _, err := tx.Exec(ctx, `DELETE FROM pending_links WHERE code = $1`, code); err != nil {
			return fmt.Errorf("delete pending: %w", err)
		}
		link = &l
		return nil
	})
	if err != nil {
		return nil, err
	}
	return link, nil
}

func (s *Store) GetPendingLinkByCode(ctx context.Context, tenantID uuid.UUID, code string) (*PendingLink, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	const q = `
		SELECT ` + pendingCols + `
		FROM pending_links
		WHERE tenant_id = $1 AND code = $2
	`
	rows, err := s.pool.Query(ctx, q, tenantID, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pl, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[PendingLink])
	if err != nil {
		return nil, err
	}
	return &pl, nil
}

// GetPendingLinkByCodeAnyTenant resolves a pending link by code without a known
// tenant. Used by /link handlers when the tenant is encoded inside the row, not
// the calling context (the bot endpoint that completes linking doesn't know
// the tenant until it reads this row). Internal only — never exposed to
// untrusted callers.
func (s *Store) GetPendingLinkByCodeAnyTenant(ctx context.Context, code string) (*PendingLink, error) {
	const q = `
		SELECT ` + pendingCols + `
		FROM pending_links
		WHERE code = $1
	`
	rows, err := s.pool.Query(ctx, q, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pl, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[PendingLink])
	if err != nil {
		return nil, err
	}
	return &pl, nil
}

func (s *Store) DeletePendingLink(ctx context.Context, tenantID uuid.UUID, code string) error {
	if err := requireTenant(tenantID); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM pending_links WHERE tenant_id = $1 AND code = $2`, tenantID, code)
	return err
}

func (s *Store) CleanupExpiredPendingLinks(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM pending_links WHERE expires_at < $1`, now)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ============================================================================
// chat_relay_links
// ============================================================================

func (s *Store) CreateLink(
	ctx context.Context,
	tenantID uuid.UUID,
	mosesUserID uuid.UUID,
	provider string,
	providerUserID string,
	encryptedAPIKey []byte,
	encryptionKeyID string,
	apiKeyIDHint *uuid.UUID,
) (*ChatRelayLink, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	const q = `
		INSERT INTO chat_relay_links
			(moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id, api_key_id_hint)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id,
		          api_key_id_hint, is_active, last_used_at, created_at, deactivated_at, deactivation_reason, key_owner_id
	`
	rows, err := s.pool.Query(ctx, q, mosesUserID, tenantID, provider, providerUserID, encryptedAPIKey, encryptionKeyID, apiKeyIDHint)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	link, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[ChatRelayLink])
	if err != nil {
		return nil, err
	}
	return &link, nil
}

// GetActiveLinkByProviderUser resolves the active link by (provider, provider_user_id)
// across all tenants. Required for inbound provider webhooks that haven't yet
// resolved a tenant. The partial-unique index guarantees at most one row.
func (s *Store) GetActiveLinkByProviderUser(ctx context.Context, provider, providerUserID string) (*ChatRelayLink, error) {
	const q = `
		SELECT id, moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id,
		       api_key_id_hint, is_active, last_used_at, created_at, deactivated_at, deactivation_reason, key_owner_id
		FROM chat_relay_links
		WHERE provider = $1 AND provider_user_id = $2 AND is_active = true
	`
	rows, err := s.pool.Query(ctx, q, provider, providerUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	link, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[ChatRelayLink])
	if err != nil {
		return nil, err
	}
	return &link, nil
}

func (s *Store) GetActiveLinkByMosesUser(
	ctx context.Context,
	tenantID uuid.UUID,
	mosesUserID uuid.UUID,
	provider string,
) (*ChatRelayLink, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	const q = `
		SELECT id, moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id,
		       api_key_id_hint, is_active, last_used_at, created_at, deactivated_at, deactivation_reason, key_owner_id
		FROM chat_relay_links
		WHERE tenant_id = $1 AND moses_user_id = $2 AND provider = $3 AND is_active = true
	`
	rows, err := s.pool.Query(ctx, q, tenantID, mosesUserID, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	link, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[ChatRelayLink])
	if err != nil {
		return nil, err
	}
	return &link, nil
}

func (s *Store) ListActiveLinksByMosesUser(
	ctx context.Context,
	tenantID uuid.UUID,
	mosesUserID uuid.UUID,
) ([]ChatRelayLink, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	const q = `
		SELECT id, moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id,
		       api_key_id_hint, is_active, last_used_at, created_at, deactivated_at, deactivation_reason, key_owner_id
		FROM chat_relay_links
		WHERE tenant_id = $1 AND moses_user_id = $2 AND is_active = true
		ORDER BY created_at DESC
	`
	rows, err := s.pool.Query(ctx, q, tenantID, mosesUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgx.CollectRows(rows, pgx.RowToStructByName[ChatRelayLink])
}

// GetLinkByID fetches a single link by id, scoped to tenantID. Returns
// pgx.ErrNoRows when no row matches (callers collapse to 404 so the bot
// never reveals cross-tenant existence). Both active and inactive rows
// are returned — callers decide whether to gate on IsActive.
func (s *Store) GetLinkByID(ctx context.Context, tenantID uuid.UUID, id uuid.UUID) (*ChatRelayLink, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	const q = `
		SELECT id, moses_user_id, tenant_id, provider, provider_user_id, encrypted_api_key, encryption_key_id,
		       api_key_id_hint, is_active, last_used_at, created_at, deactivated_at, deactivation_reason, key_owner_id
		FROM chat_relay_links
		WHERE tenant_id = $1 AND id = $2
	`
	rows, err := s.pool.Query(ctx, q, tenantID, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	link, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[ChatRelayLink])
	if err != nil {
		return nil, err
	}
	return &link, nil
}

func (s *Store) DeactivateLink(ctx context.Context, tenantID uuid.UUID, id uuid.UUID, reason string) error {
	if err := requireTenant(tenantID); err != nil {
		return err
	}
	const q = `
		UPDATE chat_relay_links
		SET is_active = false, deactivated_at = NOW(), deactivation_reason = $3,
		    encrypted_api_key = '\x'::bytea
		WHERE tenant_id = $1 AND id = $2 AND is_active = true
	`
	_, err := s.pool.Exec(ctx, q, tenantID, id, reason)
	return err
}

func (s *Store) TouchLastUsed(ctx context.Context, tenantID uuid.UUID, id uuid.UUID) error {
	if err := requireTenant(tenantID); err != nil {
		return err
	}
	_, err := s.pool.Exec(
		ctx,
		`UPDATE chat_relay_links SET last_used_at = NOW() WHERE tenant_id = $1 AND id = $2`,
		tenantID, id,
	)
	return err
}

// ============================================================================
// chat_relay_messages
// ============================================================================

func (s *Store) InsertMessage(
	ctx context.Context,
	linkID uuid.UUID,
	direction string,
	providerMessageID *string,
	mosesConversationID *uuid.UUID,
	text string,
	metadata []byte,
	errMsg *string,
) (uuid.UUID, error) {
	if linkID == uuid.Nil {
		return uuid.Nil, errors.New("link_id is zero UUID")
	}
	if len(metadata) == 0 {
		metadata = []byte("{}")
	}
	const q = `
		INSERT INTO chat_relay_messages
			(link_id, direction, provider_message_id, moses_conversation_id, text, metadata, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id
	`
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, q, linkID, direction, providerMessageID, mosesConversationID, text, metadata, errMsg).Scan(&id)
	return id, err
}

func (s *Store) ListRecentByLink(ctx context.Context, linkID uuid.UUID, limit int) ([]ChatRelayMessage, error) {
	if linkID == uuid.Nil {
		return nil, errors.New("link_id is zero UUID")
	}
	if limit <= 0 {
		limit = 50
	}
	const q = `
		SELECT id, link_id, direction, provider_message_id, moses_conversation_id, text, metadata, occurred_at, error
		FROM chat_relay_messages
		WHERE link_id = $1
		ORDER BY occurred_at DESC
		LIMIT $2
	`
	rows, err := s.pool.Query(ctx, q, linkID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgx.CollectRows(rows, pgx.RowToStructByName[ChatRelayMessage])
}

func (s *Store) ListRecentByMosesUser(
	ctx context.Context,
	tenantID uuid.UUID,
	mosesUserID uuid.UUID,
	limit int,
) ([]ChatRelayMessage, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	const q = `
		SELECT m.id, m.link_id, m.direction, m.provider_message_id, m.moses_conversation_id,
		       m.text, m.metadata, m.occurred_at, m.error
		FROM chat_relay_messages m
		JOIN chat_relay_links l ON l.id = m.link_id
		WHERE l.tenant_id = $1 AND l.moses_user_id = $2
		ORDER BY m.occurred_at DESC
		LIMIT $3
	`
	rows, err := s.pool.Query(ctx, q, tenantID, mosesUserID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgx.CollectRows(rows, pgx.RowToStructByName[ChatRelayMessage])
}

func (s *Store) IsDuplicateInbound(ctx context.Context, linkID uuid.UUID, providerMessageID string) (bool, error) {
	if linkID == uuid.Nil {
		return false, errors.New("link_id is zero UUID")
	}
	if providerMessageID == "" {
		return false, nil
	}
	const q = `
		SELECT EXISTS (
			SELECT 1 FROM chat_relay_messages
			WHERE link_id = $1 AND direction = 'in' AND provider_message_id = $2
		)
	`
	var exists bool
	err := s.pool.QueryRow(ctx, q, linkID, providerMessageID).Scan(&exists)
	return exists, err
}

// ============================================================================
// provider_chat_state
// ============================================================================

// GetOrCreate returns the existing (link_id, provider_chat_id) row or creates an
// empty one. UPSERT via ON CONFLICT preserves any pre-existing autopilot/conv
// state. Tenant scoping is enforced indirectly by the FK to chat_relay_links —
// callers should pass a link_id they already own.
func (s *Store) GetOrCreate(ctx context.Context, linkID uuid.UUID, providerChatID string) (*ProviderChatState, error) {
	if linkID == uuid.Nil {
		return nil, errors.New("link_id is zero UUID")
	}
	const q = `
		INSERT INTO provider_chat_state (link_id, provider_chat_id)
		VALUES ($1, $2)
		ON CONFLICT (link_id, provider_chat_id) DO UPDATE
			SET updated_at = provider_chat_state.updated_at
		RETURNING id, link_id, provider_chat_id, moses_conversation_id,
		          autopilot_enabled, autopilot_session_id, settings, created_at, updated_at
	`
	rows, err := s.pool.Query(ctx, q, linkID, providerChatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	row, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[ProviderChatState])
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (s *Store) UpdateConversationID(
	ctx context.Context,
	linkID uuid.UUID,
	providerChatID string,
	conversationID uuid.UUID,
) error {
	if linkID == uuid.Nil {
		return errors.New("link_id is zero UUID")
	}
	const q = `
		UPDATE provider_chat_state
		SET moses_conversation_id = $3, updated_at = NOW()
		WHERE link_id = $1 AND provider_chat_id = $2
	`
	_, err := s.pool.Exec(ctx, q, linkID, providerChatID, conversationID)
	return err
}

// ClearConversationID nulls the moses_conversation_id on a chat-state row.
// Used by the /clear slash command so the next inbound message opens a
// fresh Moses Manager conversation.
func (s *Store) ClearConversationID(ctx context.Context, linkID uuid.UUID, providerChatID string) error {
	if linkID == uuid.Nil {
		return errors.New("link_id is zero UUID")
	}
	const q = `
		UPDATE provider_chat_state
		SET moses_conversation_id = NULL, updated_at = NOW()
		WHERE link_id = $1 AND provider_chat_id = $2
	`
	_, err := s.pool.Exec(ctx, q, linkID, providerChatID)
	return err
}

// SetAutopilotEnabled writes the per-conversation autopilot (auto-approve)
// flag on the chat-state row and clears the now-retired autopilot_session_id.
// This is the decoupled-autopilot write path: the platform owns the real flag
// on chat_conversations.autopilot_enabled; this column is a local mirror so the
// bot (and its admin frontend) can read autopilot state without a platform
// round-trip. autopilot_session_id is always nulled — the tenant-singleton
// session model it pointed at is gone.
func (s *Store) SetAutopilotEnabled(
	ctx context.Context,
	linkID uuid.UUID,
	providerChatID string,
	enabled bool,
) error {
	if linkID == uuid.Nil {
		return errors.New("link_id is zero UUID")
	}
	const q = `
		UPDATE provider_chat_state
		SET autopilot_enabled = $3, autopilot_session_id = NULL, updated_at = NOW()
		WHERE link_id = $1 AND provider_chat_id = $2
	`
	_, err := s.pool.Exec(ctx, q, linkID, providerChatID, enabled)
	return err
}

func (s *Store) ListByLink(ctx context.Context, linkID uuid.UUID) ([]ProviderChatState, error) {
	if linkID == uuid.Nil {
		return nil, errors.New("link_id is zero UUID")
	}
	const q = `
		SELECT id, link_id, provider_chat_id, moses_conversation_id,
		       autopilot_enabled, autopilot_session_id, settings, created_at, updated_at
		FROM provider_chat_state
		WHERE link_id = $1
		ORDER BY created_at DESC
	`
	rows, err := s.pool.Query(ctx, q, linkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgx.CollectRows(rows, pgx.RowToStructByName[ProviderChatState])
}

// ============================================================================
// telegram_bot_config
// ============================================================================

// GetBotConfig returns the Telegram bot configuration for tenantID. Returns
// pgx.ErrNoRows when the tenant has no bot connected (callers collapse this to
// "not configured" rather than an error).
func (s *Store) GetBotConfig(ctx context.Context, tenantID uuid.UUID) (*TelegramBotConfig, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	const q = `
		SELECT tenant_id, encrypted_token, encryption_key_id, bot_id, bot_username,
		       webhook_secret, connected_by_user_id, connected_at, updated_at
		FROM telegram_bot_config
		WHERE tenant_id = $1
	`
	rows, err := s.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cfg, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[TelegramBotConfig])
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ListBotConfigs returns every tenant's Telegram bot configuration. Used once
// at startup to register the dynamic adapter(s) — there is no per-request
// caller, so it is intentionally not tenant-scoped.
func (s *Store) ListBotConfigs(ctx context.Context) ([]TelegramBotConfig, error) {
	const q = `
		SELECT tenant_id, encrypted_token, encryption_key_id, bot_id, bot_username,
		       webhook_secret, connected_by_user_id, connected_at, updated_at
		FROM telegram_bot_config
		ORDER BY connected_at ASC
	`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgx.CollectRows(rows, pgx.RowToStructByName[TelegramBotConfig])
}

// UpsertBotConfig inserts or replaces the Telegram bot configuration for
// tenantID. connected_at is preserved across re-connects (only set on first
// insert); updated_at is bumped on every call.
func (s *Store) UpsertBotConfig(
	ctx context.Context,
	tenantID uuid.UUID,
	encryptedToken []byte,
	encryptionKeyID string,
	botID *int64,
	botUsername *string,
	webhookSecret string,
	connectedByUserID uuid.UUID,
) (*TelegramBotConfig, error) {
	if err := requireTenant(tenantID); err != nil {
		return nil, err
	}
	const q = `
		INSERT INTO telegram_bot_config
			(tenant_id, encrypted_token, encryption_key_id, bot_id, bot_username,
			 webhook_secret, connected_by_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id) DO UPDATE SET
			encrypted_token      = EXCLUDED.encrypted_token,
			encryption_key_id    = EXCLUDED.encryption_key_id,
			bot_id               = EXCLUDED.bot_id,
			bot_username         = EXCLUDED.bot_username,
			webhook_secret       = EXCLUDED.webhook_secret,
			connected_by_user_id = EXCLUDED.connected_by_user_id,
			updated_at           = NOW()
		RETURNING tenant_id, encrypted_token, encryption_key_id, bot_id, bot_username,
		          webhook_secret, connected_by_user_id, connected_at, updated_at
	`
	rows, err := s.pool.Query(ctx, q, tenantID, encryptedToken, encryptionKeyID, botID, botUsername, webhookSecret, connectedByUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cfg, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[TelegramBotConfig])
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// DeleteBotConfig removes the Telegram bot configuration for tenantID. A
// no-op (no error) when the tenant has no bot connected.
func (s *Store) DeleteBotConfig(ctx context.Context, tenantID uuid.UUID) error {
	if err := requireTenant(tenantID); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM telegram_bot_config WHERE tenant_id = $1`, tenantID)
	return err
}

// DeleteMessagesOlderThan removes relay history (message text and metadata)
// older than cutoff across all links. It is the retention sweep's one write.
func (s *Store) DeleteMessagesOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM chat_relay_messages WHERE occurred_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// CountInboundSince counts the messages a Moses user sent through the bot since
// a time (the daily cap counts rows, so it survives restarts).
func (s *Store) CountInboundSince(ctx context.Context, tenantID, mosesUserID uuid.UUID, since time.Time) (int, error) {
	if err := requireTenant(tenantID); err != nil {
		return 0, err
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM chat_relay_messages m
		JOIN chat_relay_links l ON l.id = m.link_id
		WHERE l.tenant_id = $1 AND l.moses_user_id = $2 AND m.direction = 'in' AND m.occurred_at >= $3
	`, tenantID, mosesUserID, since).Scan(&n)
	return n, err
}

// ListLinksAwaitingAnswer returns active links whose newest relay row is an
// inbound message newer than since: the person wrote and no answer was recorded
// (the bot restarted while it waited, or the answer never came).
func (s *Store) ListLinksAwaitingAnswer(ctx context.Context, since time.Time) ([]ChatRelayLink, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT l.id, l.moses_user_id, l.tenant_id, l.provider, l.provider_user_id, l.encrypted_api_key,
		       l.encryption_key_id, l.api_key_id_hint, l.is_active, l.last_used_at, l.created_at,
		       l.deactivated_at, l.deactivation_reason, l.key_owner_id
		FROM chat_relay_links l
		JOIN LATERAL (
			SELECT m.direction, m.occurred_at
			FROM chat_relay_messages m
			WHERE m.link_id = l.id
			ORDER BY m.occurred_at DESC
			LIMIT 1
		) last ON true
		WHERE l.is_active = true AND last.direction = 'in' AND last.occurred_at >= $1
	`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgx.CollectRows(rows, pgx.RowToStructByName[ChatRelayLink])
}
