// Package linkertest is an in-memory linker.Store with the same contract as db.Store,
// so link-ownership rules can be tested without a database.
package linkertest

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"moses-chat-bot/backend/internal/db"
)

// Store is an in-memory store with the same contract as db.Store, so the
// link-ownership rules are tested without a database.
type Store struct {
	mu      sync.Mutex
	pending map[string]*db.PendingLink
	links   []db.ChatRelayLink
	msgs    []db.ChatRelayMessage
}

// PendingCount is for tests.
func (f *Store) PendingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending)
}

func New() *Store { return &Store{pending: map[string]*db.PendingLink{}} }

func (f *Store) CreatePendingLink(_ context.Context, p db.NewPendingLink) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.pending[p.Code]; dup {
		return pgx.ErrNoRows // stands in for the unique violation
	}
	name, ws := p.MosesUserName, p.WorkspaceName
	owner := p.KeyOwnerID
	f.pending[p.Code] = &db.PendingLink{
		Code: p.Code, MosesUserID: p.MosesUserID, TenantID: p.TenantID,
		EncryptedAPIKey: p.EncryptedAPIKey, EncryptionKeyID: p.EncryptionKeyID, APIKeyIDHint: p.APIKeyIDHint,
		ExpiresAt: p.ExpiresAt, KeyOwnerID: &owner, MosesUserName: &name, WorkspaceName: &ws,
	}
	return nil
}

func (f *Store) get(code string) (*db.PendingLink, error) {
	p, ok := f.pending[code]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	cp := *p
	return &cp, nil
}

func (f *Store) GetPendingLinkByCode(_ context.Context, tenant uuid.UUID, code string) (*db.PendingLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.get(code)
	if err != nil || p.TenantID != tenant {
		return nil, pgx.ErrNoRows
	}
	return p, nil
}

func (f *Store) GetPendingLinkByCodeAnyTenant(_ context.Context, code string) (*db.PendingLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.get(code)
}

func (f *Store) GetPendingLinkByClaimant(_ context.Context, provider, puid string) (*db.PendingLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pending {
		if p.ClaimedProvider != nil && *p.ClaimedProvider == provider && *p.ClaimedProviderUserID == puid {
			cp := *p
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (f *Store) ClaimPendingLink(_ context.Context, code, provider, puid, pname string, confirmUntil time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[code]
	if !ok {
		return false, nil
	}
	if p.ClaimedProviderUserID != nil && (*p.ClaimedProvider != provider || *p.ClaimedProviderUserID != puid) {
		return false, nil // single claimant
	}
	p.ClaimedProvider, p.ClaimedProviderUserID, p.ClaimedProviderName = &provider, &puid, &pname
	p.ExpiresAt = confirmUntil
	return true, nil
}

func (f *Store) MarkPendingProviderConfirmed(_ context.Context, code string, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[code]
	if !ok || p.ClaimedProviderUserID == nil || now.After(p.ExpiresAt) {
		return false, nil
	}
	p.ProviderConfirmedAt = &now
	return true, nil
}

func (f *Store) MarkPendingMosesConfirmed(_ context.Context, tenant, user uuid.UUID, code string, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[code]
	if !ok || p.TenantID != tenant || p.MosesUserID != user || p.ClaimedProviderUserID == nil || now.After(p.ExpiresAt) {
		return false, nil
	}
	p.MosesConfirmedAt = &now
	return true, nil
}

func (f *Store) DeletePendingLink(_ context.Context, tenant uuid.UUID, code string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.pending[code]; ok && p.TenantID == tenant {
		delete(f.pending, code)
	}
	return nil
}

func (f *Store) PromotePendingLink(_ context.Context, code string) (*db.ChatRelayLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[code]
	if !ok || p.ProviderConfirmedAt == nil || p.MosesConfirmedAt == nil {
		return nil, db.ErrNotConfirmed
	}
	l := db.ChatRelayLink{
		ID: uuid.New(), MosesUserID: p.MosesUserID, TenantID: p.TenantID,
		Provider: *p.ClaimedProvider, ProviderUserID: *p.ClaimedProviderUserID,
		EncryptedAPIKey: p.EncryptedAPIKey, EncryptionKeyID: p.EncryptionKeyID, APIKeyIDHint: p.APIKeyIDHint,
		KeyOwnerID: p.KeyOwnerID, IsActive: true, CreatedAt: time.Now(),
	}
	f.links = append(f.links, l)
	delete(f.pending, code)
	return &l, nil
}

func (f *Store) CleanupExpiredPendingLinks(_ context.Context, now time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for c, p := range f.pending {
		if p.ExpiresAt.Before(now) {
			delete(f.pending, c)
			n++
		}
	}
	return n, nil
}

func (f *Store) GetActiveLinkByProviderUser(_ context.Context, provider, puid string) (*db.ChatRelayLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.links {
		if f.links[i].IsActive && f.links[i].Provider == provider && f.links[i].ProviderUserID == puid {
			cp := f.links[i]
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (f *Store) ListActiveLinksByMosesUser(_ context.Context, tenant, user uuid.UUID) ([]db.ChatRelayLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []db.ChatRelayLink
	for _, l := range f.links {
		if l.IsActive && l.TenantID == tenant && l.MosesUserID == user {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *Store) DeactivateLink(_ context.Context, tenant, id uuid.UUID, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.links {
		if f.links[i].ID == id && f.links[i].TenantID == tenant {
			f.links[i].IsActive = false
			f.links[i].EncryptedAPIKey = nil
		}
	}
	return nil
}

// TenantOf returns the tenant of a pending code (tests).
func (f *Store) TenantOf(code string) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.pending[code]; ok {
		return p.TenantID
	}
	return uuid.Nil
}

// SeedLink adds an active link directly (tests).
func (f *Store) SeedLink(tenant, user uuid.UUID, provider, puid string) db.ChatRelayLink {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := db.ChatRelayLink{ID: uuid.New(), TenantID: tenant, MosesUserID: user, Provider: provider, ProviderUserID: puid, IsActive: true, CreatedAt: time.Now()}
	f.links = append(f.links, l)
	return l
}

// AddMessage records a relay row for a link (tests).
func (f *Store) AddMessage(linkID uuid.UUID, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, db.ChatRelayMessage{ID: uuid.New(), LinkID: linkID, Direction: "in", Text: text, OccurredAt: time.Now()})
}

func (f *Store) GetLinkByID(_ context.Context, tenant, id uuid.UUID) (*db.ChatRelayLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.links {
		if f.links[i].TenantID == tenant && f.links[i].ID == id {
			cp := f.links[i]
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (f *Store) ListRecentByLink(_ context.Context, linkID uuid.UUID, _ int) ([]db.ChatRelayMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []db.ChatRelayMessage
	for _, m := range f.msgs {
		if m.LinkID == linkID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *Store) ListRecentByMosesUser(_ context.Context, tenant, user uuid.UUID, _ int) ([]db.ChatRelayMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	own := map[uuid.UUID]bool{}
	for _, l := range f.links {
		if l.TenantID == tenant && l.MosesUserID == user {
			own[l.ID] = true
		}
	}
	var out []db.ChatRelayMessage
	for _, m := range f.msgs {
		if own[m.LinkID] {
			out = append(out, m)
		}
	}
	return out, nil
}
