// Package autopilot implements the `/autopilot start|stop|status` slash
// commands under the decoupled-autopilot model.
//
// Autopilot is auto-approval of Moses Manager's own platform MCP calls,
// scoped per MM CONVERSATION (not per tenant — that was the old, broken
// tenant-singleton session model). Each linked provider chat binds one
// Moses conversation (provider_chat_state.moses_conversation_id); turning
// autopilot on flips that conversation's autopilot_enabled flag on the
// platform so MM auto-approves its own actions there. Autopilot LAUNCHES
// NOTHING on its own — the user just tells Moses Manager what to build and
// MM plans and launches it (bounded lanes+depth) from inside the
// conversation. There is no session, no concurrency budget to report, and
// no terminal state to poll: completion notices arrive via the workspace
// push surface (notifyLink / pushMessage), which MM calls on the
// event-driven no-gap finishing path. That is why this package no longer
// runs a background sweeper.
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

	// UpdateConversationID persists the bound Moses conversation id when
	// /autopilot start has to create one before it can flip the flag.
	UpdateConversationID(ctx context.Context, linkID uuid.UUID, providerChatID string, conversationID uuid.UUID) error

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
	CreateConversation(ctx context.Context, opts mosesclient.CreateConversationOpts) (*mosesclient.Conversation, error)

	// SetConversationAutopilot flips the per-conversation auto-approve flag
	// and returns the persisted value.
	SetConversationAutopilot(ctx context.Context, conversationID uuid.UUID, enabled bool) (bool, error)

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

// Start handles `/autopilot start`: turn auto-approval ON for this chat's
// bound Moses conversation. Returns the reply text.
//
// Flow:
//  1. Decrypt the link's API key and build a per-user platform client.
//  2. Resolve (or create) the bound conversation — autopilot is per
//     conversation, so we need one to flag.
//  3. PATCH the conversation's autopilot flag to true. 403 → friendly RBAC
//     message; 401 → deactivate link + re-link prompt.
//  4. Mirror the flag locally.
func (s *Service) Start(ctx context.Context, link *db.ChatRelayLink, providerChatID string) (string, error) {
	if link == nil {
		return "", errors.New("autopilot: nil link")
	}

	client, err := s.clientFor(link)
	if err != nil {
		return "", err
	}

	convID, err := s.ensureConversation(ctx, client, link, providerChatID)
	if err != nil {
		if reply, handled := s.friendlyClientError(ctx, link, err); handled {
			return reply, nil
		}
		return "", fmt.Errorf("autopilot: ensure conversation: %w", err)
	}

	if _, err := client.SetConversationAutopilot(ctx, convID, true); err != nil {
		if reply, handled := s.friendlyClientError(ctx, link, err); handled {
			return reply, nil
		}
		return "", fmt.Errorf("autopilot: enable: %w", err)
	}

	if err := s.Store.SetAutopilotEnabled(ctx, link.ID, providerChatID, true); err != nil {
		return "", fmt.Errorf("autopilot: persist enabled: %w", err)
	}

	return "Autopilot is ON for this chat. I'll auto-approve Moses Manager's actions here — " +
		"just tell me what to build and Moses Manager will plan it and launch the work. " +
		"Say /autopilot stop to turn it off.", nil
}

// Stop handles `/autopilot stop`: turn auto-approval OFF for this chat's
// bound conversation. Returns the reply text.
func (s *Service) Stop(ctx context.Context, link *db.ChatRelayLink, providerChatID string) (string, error) {
	if link == nil {
		return "", errors.New("autopilot: nil link")
	}

	state, err := s.Store.GetOrCreate(ctx, link.ID, providerChatID)
	if err != nil {
		return "", fmt.Errorf("autopilot: load state: %w", err)
	}
	if state.MosesConversationID == nil {
		// No bound conversation → autopilot was never on for this chat.
		_ = s.Store.SetAutopilotEnabled(ctx, link.ID, providerChatID, false)
		return "Autopilot is already off for this chat.", nil
	}
	convID := *state.MosesConversationID

	client, err := s.clientFor(link)
	if err != nil {
		return "", err
	}

	if _, err := client.SetConversationAutopilot(ctx, convID, false); err != nil {
		switch {
		case errors.Is(err, mosesclient.ErrNotFound):
			// Conversation gone on the platform → autopilot is moot. Clear
			// the local mirror and report success rather than confusing the
			// user with "not found".
			_ = s.Store.SetAutopilotEnabled(ctx, link.ID, providerChatID, false)
			return "Autopilot is off for this chat.", nil
		case errors.Is(err, mosesclient.ErrUnauthorized):
			_ = s.Store.DeactivateLink(ctx, link.TenantID, link.ID, "platform_401")
			return revokedKeyReply, nil
		default:
			return "", fmt.Errorf("autopilot: disable: %w", err)
		}
	}

	if err := s.Store.SetAutopilotEnabled(ctx, link.ID, providerChatID, false); err != nil {
		return "", fmt.Errorf("autopilot: persist disabled: %w", err)
	}
	return "Autopilot is OFF for this chat. Moses Manager will ask for your approval before acting.", nil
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
		return "Autopilot is off for this chat. Turn it on with /autopilot start.", nil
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
			return "Autopilot is off for this chat (the conversation no longer exists). Send a message or /autopilot start to begin a new one.", nil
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
		return "Autopilot is ON for this chat — Moses Manager auto-approves its own actions here. " +
			"Tell it what to build and it will plan and launch the work.", nil
	}
	return "Autopilot is OFF for this chat. Moses Manager will ask for approval before acting. " +
		"Turn it on with /autopilot start.", nil
}

// ensureConversation returns the chat's bound Moses conversation id,
// creating and persisting one when the chat has not opened a thread yet.
func (s *Service) ensureConversation(
	ctx context.Context,
	client MosesClient,
	link *db.ChatRelayLink,
	providerChatID string,
) (uuid.UUID, error) {
	state, err := s.Store.GetOrCreate(ctx, link.ID, providerChatID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("autopilot: load state: %w", err)
	}
	if state.MosesConversationID != nil {
		return *state.MosesConversationID, nil
	}

	title := fmt.Sprintf("%s: %s", link.Provider, link.ProviderUserID)
	conv, err := client.CreateConversation(ctx, mosesclient.CreateConversationOpts{
		Title:  &title,
		Source: "chat-bot-bridge",
	})
	if err != nil {
		return uuid.Nil, err
	}
	if err := s.Store.UpdateConversationID(ctx, link.ID, providerChatID, conv.ID); err != nil {
		s.Logger.Warn("autopilot: persist conversation id",
			slog.String("link_id", link.ID.String()),
			slog.String("err", err.Error()),
		)
	}
	return conv.ID, nil
}

// clientFor decrypts the link's API key and builds a per-user platform
// client.
func (s *Service) clientFor(link *db.ChatRelayLink) (MosesClient, error) {
	plaintext, err := s.Envelope.Decrypt(link.TenantID, link.EncryptedAPIKey, link.EncryptionKeyID)
	if err != nil {
		return nil, fmt.Errorf("autopilot: decrypt api key: %w", err)
	}
	return s.Factory(string(plaintext)), nil
}

// friendlyClientError maps the two platform errors that warrant a canned
// user-facing reply (403 RBAC, 401 revoked key) into reply text, performing
// the link deactivation side-effect on 401. handled=false for everything
// else, leaving the caller to wrap and propagate.
func (s *Service) friendlyClientError(ctx context.Context, link *db.ChatRelayLink, err error) (string, bool) {
	switch {
	case errors.Is(err, mosesclient.ErrForbidden):
		return "You don't have permission to enable autopilot in this workspace (USE AI is required).", true
	case errors.Is(err, mosesclient.ErrUnauthorized):
		_ = s.Store.DeactivateLink(ctx, link.TenantID, link.ID, "platform_401")
		return revokedKeyReply, true
	default:
		return "", false
	}
}

const revokedKeyReply = "Your Moses key was revoked — please /unlink and re-link from the web UI."

// _ ensures *db.Store can act as the autopilot Store: GetOrCreate,
// UpdateConversationID, SetAutopilotEnabled, DeactivateLink all exist on the
// concrete store.
var _ Store = (*db.Store)(nil)
