// Package autopilot implements the `/autopilot` slash command.
//
// Autopilot is auto-approval of Moses Manager's own actions, per conversation.
// Switching it on or off is a PERSON's decision in Moses: the platform refuses
// both to every API key (403 person_session_required), and letting text from a
// phone auto-approve an assistant's actions would hand an injected message a
// way past every approval. So `/autopilot start` and `/autopilot stop` only
// explain that; `/autopilot status` reads the flag from the platform.
package autopilot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/service/crypto"
)

// Store is the narrow database surface this service needs. The concrete
// *db.Store satisfies it (compile-time check at the bottom of this file).
// Every method is tenant-scoped (directly or implicitly via the link row);
// the cross-tenant sweeper lookups of the old model are gone.
type Store interface {
	// GetOrCreate returns the (link_id, provider_chat_id) chat-state row,
	// creating an empty one on demand. The /autopilot commands need this
	// because the user may type /autopilot before any regular message has
	// materialised a row (and thus before a conversation exists).
	GetOrCreate(ctx context.Context, linkID uuid.UUID, providerChatID string) (*db.ProviderChatState, error)

	// SetAutopilotEnabled mirrors the per-conversation autopilot flag locally
	// (the platform owns the authoritative value on chat_conversations).
	SetAutopilotEnabled(ctx context.Context, linkID uuid.UUID, providerChatID string, enabled bool) error

	// DeactivateLink is invoked when the platform returns 401: the API key
	// was revoked, the link is unusable, and the user must re-link.
	DeactivateLink(ctx context.Context, tenantID uuid.UUID, id uuid.UUID, reason string) error
}

// MosesClient is the narrow per-bearer subset of mosesclient.Client this
// service touches. We rely on a factory so each user's API key drives its
// own bearer; reusing a single client across users would leak credentials.
type MosesClient interface {
	// CreateConversation opens a fresh Moses conversation. /autopilot start
	// uses it when the chat has not yet bound one (so there is something to
	// flag).

	// SetConversationAutopilot flips the per-conversation auto-approve flag
	// and returns the persisted value.

	// GetConversationAutopilot reads the current per-conversation flag.
	GetConversationAutopilot(ctx context.Context, conversationID uuid.UUID) (bool, error)
}

// ClientFactory constructs a MosesClient authenticated as the link's user.
// Production wires this to a closure around mosesclient.NewClient +
// BearerAuth; tests substitute a fake that records calls.
type ClientFactory func(bearer string) MosesClient

// Service owns the /autopilot command logic. Construct via New.
type Service struct {
	Store    Store
	Factory  ClientFactory
	Envelope *crypto.Envelope
	Logger   *slog.Logger
}

// New constructs a Service with safe defaults. Store/Factory/Envelope are
// required for production; tests pass fakes. logger may be nil —
// slog.Default is used in that case.
func New(store Store, factory ClientFactory, env *crypto.Envelope, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		Store:    store,
		Factory:  factory,
		Envelope: env,
		Logger:   logger,
	}
}

// switchInMosesReply is the answer to start/stop: not done here, done in Moses.
const switchInMosesReply = "Autopilot is switched in Moses, not from this chat: only a person signed in to Moses can turn it on or off (a chat message could otherwise approve actions by itself). Open this conversation in Moses and use the Autopilot toggle. /autopilot status shows the current state."

// Start explains where autopilot is switched on. It calls nothing and changes
// nothing.
func (s *Service) Start(_ context.Context, link *db.ChatRelayLink, _ string) (string, error) {
	if link == nil {
		return "", errors.New("autopilot: nil link")
	}
	return switchInMosesReply, nil
}

// Stop explains where autopilot is switched off. It calls nothing and changes
// nothing.
func (s *Service) Stop(_ context.Context, link *db.ChatRelayLink, _ string) (string, error) {
	if link == nil {
		return "", errors.New("autopilot: nil link")
	}
	return switchInMosesReply, nil
}

// Status handles `/autopilot status`: report whether auto-approval is on for
// this chat's bound conversation. Returns the reply text.
func (s *Service) Status(ctx context.Context, link *db.ChatRelayLink, providerChatID string) (string, error) {
	if link == nil {
		return "", errors.New("autopilot: nil link")
	}

	state, err := s.Store.GetOrCreate(ctx, link.ID, providerChatID)
	if err != nil {
		return "", fmt.Errorf("autopilot: load state: %w", err)
	}
	if state.MosesConversationID == nil {
		return "Autopilot is off for this chat. A person can switch it on in Moses.", nil
	}
	convID := *state.MosesConversationID

	client, err := s.clientFor(link)
	if err != nil {
		return "", err
	}

	enabled, err := client.GetConversationAutopilot(ctx, convID)
	if err != nil {
		switch {
		case errors.Is(err, mosesclient.ErrNotFound):
			_ = s.Store.SetAutopilotEnabled(ctx, link.ID, providerChatID, false)
			return "Autopilot is off for this chat (the conversation no longer exists). Send a message to begin a new one.", nil
		case errors.Is(err, mosesclient.ErrUnauthorized):
			_ = s.Store.DeactivateLink(ctx, link.TenantID, link.ID, "platform_401")
			return revokedKeyReply, nil
		default:
			return "", fmt.Errorf("autopilot: status: %w", err)
		}
	}

	// Reconcile the local mirror with the platform's authoritative value.
	if enabled != state.AutopilotEnabled {
		_ = s.Store.SetAutopilotEnabled(ctx, link.ID, providerChatID, enabled)
	}

	if enabled {
		return "Autopilot is ON for this chat (switched on in Moses): Moses Manager auto-approves its own actions here. " +
			"Switch it off in Moses.", nil
	}
	return "Autopilot is OFF for this chat. Moses Manager will ask for approval before acting. " +
		"A person can switch it on in Moses.", nil
}

// ensureConversation returns the chat's bound Moses conversation id,
// clientFor decrypts the link's API key and builds a per-user platform
// client.
func (s *Service) clientFor(link *db.ChatRelayLink) (MosesClient, error) {
	plaintext, err := s.Envelope.Decrypt(link.TenantID, link.EncryptedAPIKey, link.EncryptionKeyID)
	if err != nil {
		return nil, fmt.Errorf("autopilot: decrypt api key: %w", err)
	}
	return s.Factory(string(plaintext)), nil
}

const revokedKeyReply = "Your Moses key was revoked — please /unlink and re-link from the web UI."

// _ ensures *db.Store can act as the autopilot Store: GetOrCreate,
// UpdateConversationID, SetAutopilotEnabled, DeactivateLink all exist on the
// concrete store.
var _ Store = (*db.Store)(nil)
