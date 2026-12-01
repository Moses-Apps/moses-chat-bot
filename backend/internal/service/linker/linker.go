// Package linker implements the link handshake between a Moses person and a
// chat-provider account.
//
// The person creates a code in the bot's UI. The bot has verified the pasted
// key is THEIRS (key owner == the gateway-identified viewer), stores it
// encrypted with the Moses account and workspace names, and shows a short code.
// A provider account CLAIMS the code with /link; nothing is bound yet. The link
// becomes active only when BOTH sides have confirmed:
//
//   - the provider account, after being told whose Moses account and workspace
//     it is about to join ("Reply YES"), and
//   - the Moses user who created the code, after seeing which provider account
//     claimed it.
//
// That closes the login-CSRF where an attacker mints a code in their own Moses
// and asks a victim to send it: the victim is shown the attacker's account, and
// the attacker alone cannot finish without the victim's own "yes".
package linker

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/service/crypto"
)

// Sentinel errors. Callers match these with errors.Is.
var (
	ErrInvalidCode      = errors.New("linker: invalid code")
	ErrExpired          = errors.New("linker: code expired")
	ErrLockedOut        = errors.New("linker: too many failed attempts; try again later")
	ErrUnknownUser      = errors.New("linker: provider user has not registered via /start")
	ErrAlreadyLinked    = errors.New("linker: provider user already has an active link")
	ErrLinkNotFound     = errors.New("linker: link not found")
	ErrEmptyAPIKey      = errors.New("linker: api key required")
	ErrOwnerMismatch    = errors.New("linker: the key does not belong to the person creating the code")
	ErrNotClaimed       = errors.New("linker: no chat account has claimed this code yet")
	ErrNothingToConfirm = errors.New("linker: nothing to confirm")
)

const (
	defaultCodeTTL = 60 * time.Second
	ttlMax         = 5 * time.Minute
	// confirmWindow is how long both sides have to confirm after a claim.
	confirmWindow = 5 * time.Minute
	cleanupTick   = 30 * time.Second

	lockoutThreshold = 3
	lockoutWindow    = 15 * time.Minute
	lockoutDuration  = 15 * time.Minute
)

// Store is the persistence the linker needs; *db.Store satisfies it and tests
// use an in-memory fake, so the ownership rules are testable without a database.
type Store interface {
	CreatePendingLink(ctx context.Context, p db.NewPendingLink) error
	GetPendingLinkByCode(ctx context.Context, tenantID uuid.UUID, code string) (*db.PendingLink, error)
	GetPendingLinkByCodeAnyTenant(ctx context.Context, code string) (*db.PendingLink, error)
	GetPendingLinkByClaimant(ctx context.Context, provider, providerUserID string) (*db.PendingLink, error)
	ClaimPendingLink(ctx context.Context, code, provider, providerUserID, providerName string, confirmUntil time.Time) (bool, error)
	MarkPendingProviderConfirmed(ctx context.Context, code string, now time.Time) (bool, error)
	MarkPendingMosesConfirmed(ctx context.Context, tenantID, mosesUserID uuid.UUID, code string, now time.Time) (bool, error)
	DeletePendingLink(ctx context.Context, tenantID uuid.UUID, code string) error
	PromotePendingLink(ctx context.Context, code string) (*db.ChatRelayLink, error)
	CleanupExpiredPendingLinks(ctx context.Context, now time.Time) (int64, error)
	GetActiveLinkByProviderUser(ctx context.Context, provider, providerUserID string) (*db.ChatRelayLink, error)
	ListActiveLinksByMosesUser(ctx context.Context, tenantID, mosesUserID uuid.UUID) ([]db.ChatRelayLink, error)
	DeactivateLink(ctx context.Context, tenantID uuid.UUID, id uuid.UUID, reason string) error
}

var _ Store = (*db.Store)(nil)

// Linker holds the dependencies required for the linking flow.
type Linker struct {
	store    Store
	envelope *crypto.Envelope

	// Now is the clock (tests inject one).
	Now func() time.Time

	lockout *lockoutTable
	known   *knownTable
}

// New constructs a Linker.
func New(store Store, envelope *crypto.Envelope) *Linker {
	return &Linker{
		store:    store,
		envelope: envelope,
		Now:      time.Now,
		lockout:  newLockoutTable(),
		known:    newKnownTable(),
	}
}

// RegisterKnown records that a provider user has sent /start, a prerequisite for /link.
func (l *Linker) RegisterKnown(provider, providerUserID string) {
	l.known.set(provider, providerUserID)
}

// IsKnown reports whether the provider user has sent /start in this process.
func (l *Linker) IsKnown(provider, providerUserID string) bool {
	return l.known.has(provider, providerUserID)
}

// NewCode is one code to mint.
type NewCode struct {
	TenantID uuid.UUID
	// UserID is the viewer the gateway identified; OwnerID is whose key the bot
	// verified the pasted key is. They must be equal.
	UserID        uuid.UUID
	OwnerID       uuid.UUID
	OwnerName     string
	WorkspaceName string
	APIKey        string
	Hint          *uuid.UUID
	ExpiresIn     time.Duration
}

// CreateCode stores the key encrypted with the account names and returns a code.
func (l *Linker) CreateCode(ctx context.Context, n NewCode) (string, time.Time, error) {
	if n.APIKey == "" {
		return "", time.Time{}, ErrEmptyAPIKey
	}
	if n.OwnerID == uuid.Nil || n.OwnerID != n.UserID {
		return "", time.Time{}, ErrOwnerMismatch
	}
	expiresIn := n.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = defaultCodeTTL
	}
	if expiresIn > ttlMax {
		expiresIn = ttlMax
	}
	code, err := generateCode()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("linker: generate code: %w", err)
	}
	ciphertext, keyID, err := l.envelope.Encrypt(n.TenantID, []byte(n.APIKey))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("linker: encrypt: %w", err)
	}
	expiresAt := l.Now().Add(expiresIn)
	if err := l.store.CreatePendingLink(ctx, db.NewPendingLink{
		TenantID: n.TenantID, MosesUserID: n.UserID, Code: code,
		EncryptedAPIKey: ciphertext, EncryptionKeyID: keyID, APIKeyIDHint: n.Hint,
		ExpiresAt: expiresAt, KeyOwnerID: n.OwnerID, MosesUserName: n.OwnerName, WorkspaceName: n.WorkspaceName,
	}); err != nil {
		return "", time.Time{}, fmt.Errorf("linker: store pending: %w", err)
	}
	return code, expiresAt, nil
}

// PollStatus is what the Moses UI is told about a code.
type PollStatus string

const (
	StatusPending   PollStatus = "pending" // not claimed yet
	StatusClaimed   PollStatus = "claimed" // a chat account claimed it; the Moses user must confirm
	StatusWaiting   PollStatus = "waiting" // Moses confirmed; waiting for the chat account's yes
	StatusCompleted PollStatus = "completed"
	StatusExpired   PollStatus = "expired"
	StatusUnknown   PollStatus = "unknown"
)

// Claim is the chat account that claimed a code, shown to the code's owner.
type Claim struct {
	Provider       string
	ProviderUserID string
	ProviderName   string
}

// PollResult is the answer to a poll.
type PollResult struct {
	Status PollStatus
	LinkID *uuid.UUID
	Claim  *Claim
}

// Poll reports a code's state to the Moses user who created it (and to nobody else).
func (l *Linker) Poll(ctx context.Context, tenantID, mosesUserID uuid.UUID, code string) (PollResult, error) {
	if !isValidCode(code) {
		return PollResult{Status: StatusUnknown}, nil
	}
	pl, err := l.store.GetPendingLinkByCode(ctx, tenantID, code)
	if err != nil && !db.IsNoRows(err) {
		return PollResult{}, fmt.Errorf("linker: poll: %w", err)
	}
	if err == nil {
		if pl.MosesUserID != mosesUserID {
			return PollResult{Status: StatusUnknown}, nil
		}
		if l.Now().After(pl.ExpiresAt) {
			return PollResult{Status: StatusExpired}, nil
		}
		res := PollResult{Status: StatusPending}
		if pl.ClaimedProviderUserID != nil {
			res.Claim = &Claim{
				Provider:       deref(pl.ClaimedProvider),
				ProviderUserID: *pl.ClaimedProviderUserID,
				ProviderName:   deref(pl.ClaimedProviderName),
			}
			res.Status = StatusClaimed
			if pl.MosesConfirmedAt != nil {
				res.Status = StatusWaiting
			}
		}
		return res, nil
	}

	links, err := l.store.ListActiveLinksByMosesUser(ctx, tenantID, mosesUserID)
	if err != nil {
		return PollResult{}, fmt.Errorf("linker: list user links: %w", err)
	}
	if len(links) > 0 {
		id := links[0].ID
		return PollResult{Status: StatusCompleted, LinkID: &id}, nil
	}
	return PollResult{Status: StatusUnknown}, nil
}

// ClaimCode is the provider side of /link <code>. It binds NOTHING: it records
// the claim, locks the code to this account, opens a 5 minute confirmation
// window and returns the code's Moses account and workspace names so the chat
// reply can show them before asking for "yes".
func (l *Linker) ClaimCode(ctx context.Context, code, provider, providerUserID, providerName string) (*db.PendingLink, error) {
	provider = strings.TrimSpace(provider)
	providerUserID = strings.TrimSpace(providerUserID)
	if provider == "" || providerUserID == "" {
		return nil, ErrInvalidCode
	}
	now := l.Now()
	if !l.IsKnown(provider, providerUserID) {
		return nil, ErrUnknownUser
	}
	if l.lockout.isLocked(provider, providerUserID, now) {
		return nil, ErrLockedOut
	}
	if !isValidCode(code) {
		l.lockout.recordFailure(provider, providerUserID, now)
		return nil, ErrInvalidCode
	}
	pl, err := l.store.GetPendingLinkByCodeAnyTenant(ctx, code)
	if err != nil {
		if db.IsNoRows(err) {
			l.lockout.recordFailure(provider, providerUserID, now)
			return nil, ErrInvalidCode
		}
		return nil, fmt.Errorf("linker: lookup code: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(pl.Code), []byte(code)) != 1 {
		l.lockout.recordFailure(provider, providerUserID, now)
		return nil, ErrInvalidCode
	}
	if now.After(pl.ExpiresAt) {
		_ = l.store.DeletePendingLink(ctx, pl.TenantID, pl.Code)
		return nil, ErrExpired
	}
	existing, err := l.store.GetActiveLinkByProviderUser(ctx, provider, providerUserID)
	if err != nil && !db.IsNoRows(err) {
		return nil, fmt.Errorf("linker: check existing link: %w", err)
	}
	if existing != nil {
		return nil, ErrAlreadyLinked
	}
	ok, err := l.store.ClaimPendingLink(ctx, code, provider, providerUserID, providerName, now.Add(confirmWindow))
	if err != nil {
		return nil, fmt.Errorf("linker: claim: %w", err)
	}
	if !ok {
		// Already claimed by another account: indistinguishable from a bad code.
		l.lockout.recordFailure(provider, providerUserID, now)
		return nil, ErrInvalidCode
	}
	l.lockout.clear(provider, providerUserID)
	claimed, err := l.store.GetPendingLinkByCodeAnyTenant(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("linker: reload claim: %w", err)
	}
	return claimed, nil
}

// Waiting says which side a confirmation is still waiting for.
type Waiting string

const (
	WaitingForMoses    Waiting = "moses"
	WaitingForProvider Waiting = "provider"
)

// ConfirmOutcome is the result of one side confirming.
type ConfirmOutcome struct {
	// Linked is set when both sides have confirmed and the link is active.
	Linked *db.ChatRelayLink
	// Waiting is set otherwise.
	Waiting Waiting
	// Pending is the code's record (names for the reply).
	Pending *db.PendingLink
}

// ConfirmFromProvider is the chat account's own "yes". It only counts for the
// account that claimed a code, inside the confirmation window.
func (l *Linker) ConfirmFromProvider(ctx context.Context, provider, providerUserID string) (ConfirmOutcome, error) {
	pl, err := l.store.GetPendingLinkByClaimant(ctx, provider, providerUserID)
	if err != nil {
		if db.IsNoRows(err) {
			return ConfirmOutcome{}, ErrNothingToConfirm
		}
		return ConfirmOutcome{}, fmt.Errorf("linker: find claim: %w", err)
	}
	now := l.Now()
	if now.After(pl.ExpiresAt) {
		_ = l.store.DeletePendingLink(ctx, pl.TenantID, pl.Code)
		return ConfirmOutcome{}, ErrExpired
	}
	ok, err := l.store.MarkPendingProviderConfirmed(ctx, pl.Code, now)
	if err != nil {
		return ConfirmOutcome{}, fmt.Errorf("linker: confirm: %w", err)
	}
	if !ok {
		return ConfirmOutcome{}, ErrNothingToConfirm
	}
	return l.finish(ctx, pl.Code, pl)
}

// ConfirmFromMoses is the code owner's confirmation in Moses. It only counts for
// the Moses user the code was created for, after a chat account claimed it.
func (l *Linker) ConfirmFromMoses(ctx context.Context, tenantID, mosesUserID uuid.UUID, code string) (ConfirmOutcome, error) {
	if !isValidCode(code) {
		return ConfirmOutcome{}, ErrInvalidCode
	}
	pl, err := l.store.GetPendingLinkByCode(ctx, tenantID, code)
	if err != nil {
		if db.IsNoRows(err) {
			return ConfirmOutcome{}, ErrInvalidCode
		}
		return ConfirmOutcome{}, fmt.Errorf("linker: find code: %w", err)
	}
	if pl.MosesUserID != mosesUserID {
		return ConfirmOutcome{}, ErrInvalidCode
	}
	if pl.ClaimedProviderUserID == nil {
		return ConfirmOutcome{}, ErrNotClaimed
	}
	now := l.Now()
	if now.After(pl.ExpiresAt) {
		_ = l.store.DeletePendingLink(ctx, tenantID, code)
		return ConfirmOutcome{}, ErrExpired
	}
	ok, err := l.store.MarkPendingMosesConfirmed(ctx, tenantID, mosesUserID, code, now)
	if err != nil {
		return ConfirmOutcome{}, fmt.Errorf("linker: confirm: %w", err)
	}
	if !ok {
		return ConfirmOutcome{}, ErrInvalidCode
	}
	return l.finish(ctx, code, pl)
}

// DiscardClaim is the chat account's own "no" (or a cancelled claim): the code and
// its claim are deleted, so neither side can complete it.
func (l *Linker) DiscardClaim(ctx context.Context, provider, providerUserID string) error {
	pl, err := l.store.GetPendingLinkByClaimant(ctx, provider, providerUserID)
	if err != nil {
		if db.IsNoRows(err) {
			return ErrNothingToConfirm
		}
		return fmt.Errorf("linker: find claim: %w", err)
	}
	return l.store.DeletePendingLink(ctx, pl.TenantID, pl.Code)
}

// RejectFromMoses drops a claimed (or unclaimed) code: "that is not me".
func (l *Linker) RejectFromMoses(ctx context.Context, tenantID, mosesUserID uuid.UUID, code string) error {
	pl, err := l.store.GetPendingLinkByCode(ctx, tenantID, code)
	if err != nil {
		if db.IsNoRows(err) {
			return ErrInvalidCode
		}
		return fmt.Errorf("linker: find code: %w", err)
	}
	if pl.MosesUserID != mosesUserID {
		return ErrInvalidCode
	}
	return l.store.DeletePendingLink(ctx, tenantID, code)
}

// finish activates the link when both sides confirmed; otherwise says who is awaited.
func (l *Linker) finish(ctx context.Context, code string, before *db.PendingLink) (ConfirmOutcome, error) {
	link, err := l.store.PromotePendingLink(ctx, code)
	if err == nil {
		l.lockout.clear(deref(before.ClaimedProvider), deref(before.ClaimedProviderUserID))
		return ConfirmOutcome{Linked: link, Pending: before}, nil
	}
	if !errors.Is(err, db.ErrNotConfirmed) {
		return ConfirmOutcome{}, fmt.Errorf("linker: promote: %w", err)
	}
	cur, gerr := l.store.GetPendingLinkByCodeAnyTenant(ctx, code)
	if gerr != nil {
		return ConfirmOutcome{}, fmt.Errorf("linker: reload: %w", gerr)
	}
	out := ConfirmOutcome{Pending: cur, Waiting: WaitingForMoses}
	if cur.MosesConfirmedAt != nil {
		out.Waiting = WaitingForProvider
	}
	return out, nil
}

// Unlink deactivates the link and wipes the stored key. The platform key itself
// is NOT revoked here: only a signed-in person can revoke it (Moses, Settings,
// API keys), and the bot never holds the key's id.
func (l *Linker) Unlink(ctx context.Context, tenantID uuid.UUID, mosesUserID uuid.UUID, linkID uuid.UUID) error {
	if linkID == uuid.Nil {
		return ErrLinkNotFound
	}
	if _, err := l.findOwnedLink(ctx, tenantID, mosesUserID, linkID); err != nil {
		return err
	}
	if err := l.store.DeactivateLink(ctx, tenantID, linkID, "user_unlink"); err != nil {
		return fmt.Errorf("linker: deactivate: %w", err)
	}
	return nil
}

// findOwnedLink confirms (linkID) belongs to (tenantID, mosesUserID) before
// any privileged op; ErrLinkNotFound hides other people's links.
func (l *Linker) findOwnedLink(ctx context.Context, tenantID, mosesUserID, linkID uuid.UUID) (*db.ChatRelayLink, error) {
	links, err := l.store.ListActiveLinksByMosesUser(ctx, tenantID, mosesUserID)
	if err != nil {
		return nil, fmt.Errorf("linker: list user links: %w", err)
	}
	for i := range links {
		if links[i].ID == linkID {
			return &links[i], nil
		}
	}
	return nil, ErrLinkNotFound
}

// StartCleanupSweeper purges pending_links past their deadline every cleanupTick.
func (l *Linker) StartCleanupSweeper(ctx context.Context) {
	go func() {
		t := time.NewTicker(cleanupTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if n, err := l.store.CleanupExpiredPendingLinks(ctx, l.Now()); err != nil {
					log.Printf("linker: cleanup sweep failed: %v", err)
				} else if n > 0 {
					log.Printf("linker: cleaned %d expired pending link(s)", n)
				}
			}
		}
	}()
}

// SweepOnce runs one cleanup pass (tests).
func (l *Linker) SweepOnce(ctx context.Context) (int64, error) {
	return l.store.CleanupExpiredPendingLinks(ctx, l.Now())
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func generateCode() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// isValidCode rejects malformed codes early so they don't burn a lockout
// strike and don't hit the DB.
func isValidCode(code string) bool {
	if len(code) != 6 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ============================================================================
// knownTable — per-(provider, provider_user_id) "/start has been received" set.
// ============================================================================

type knownTable struct{ m sync.Map } // key string → time.Time

func newKnownTable() *knownTable { return &knownTable{} }

func keyOf(provider, providerUserID string) string {
	return provider + "/" + providerUserID
}

func (k *knownTable) set(provider, providerUserID string) {
	k.m.Store(keyOf(provider, providerUserID), time.Now())
}

func (k *knownTable) has(provider, providerUserID string) bool {
	_, ok := k.m.Load(keyOf(provider, providerUserID))
	return ok
}
