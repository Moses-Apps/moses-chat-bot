// Package testlink gives tests a short way through the two-sided link flow.
package testlink

import (
	"context"
	"time"

	"github.com/google/uuid"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/service/linker"
)

// Code mints a code for a user whose key is (by construction) their own.
func Code(ctx context.Context, l *linker.Linker, tenant, user uuid.UUID, key string, ttl time.Duration) (string, time.Time, error) {
	return l.CreateCode(ctx, linker.NewCode{
		TenantID: tenant, UserID: user, OwnerID: user, OwnerName: "Test User", WorkspaceName: "Test Workspace",
		APIKey: key, ExpiresIn: ttl,
	})
}

// Complete claims the code as the provider account and confirms from both sides.
// It returns the claim error as is (unknown user, lockout, invalid, expired, ...).
func Complete(ctx context.Context, l *linker.Linker, code, provider, providerUserID string) (*db.ChatRelayLink, error) {
	pl, err := l.ClaimCode(ctx, code, provider, providerUserID, "Test Chat")
	if err != nil {
		return nil, err
	}
	if _, err := l.ConfirmFromProvider(ctx, provider, providerUserID); err != nil {
		return nil, err
	}
	out, err := l.ConfirmFromMoses(ctx, pl.TenantID, pl.MosesUserID, code)
	if err != nil {
		return nil, err
	}
	return out.Linked, nil
}
