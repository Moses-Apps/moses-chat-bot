// Package handler holds the bot's stdlib-http user-scoped endpoints.
//
// SPEC §4 — these endpoints are reachable through the iframe under
// /apps/<tenant>/moses-chat-bot/api/v1/links/* via cookie auth. The
// internal CompleteLink path is NOT exposed over HTTP; the inbound
// provider webhook (T-RELAY-1) calls linker.CompleteLink directly.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/handler/middleware"
	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/service/linker"
)

// Links wires the linker service into HTTP. Mount under /api/v1.
type Links struct {
	linker  *linker.Linker
	store   *db.Store
	limiter *rateLimiter

	// ProbeKey checks that a pasted Moses key can use chat before it is
	// stored. nil skips the check (tests).
	ProbeKey func(ctx context.Context, key string) error
}

// NewLinks constructs the handler. Rate limit is 5 code-mints / min / user
// — generous enough for a normal user retrying the wizard, tight enough
// to keep an authenticated-but-malicious caller from flooding the
// pending_links table.
func NewLinks(l *linker.Linker, store *db.Store) *Links {
	return &Links{
		linker:  l,
		store:   store,
		limiter: newRateLimiter(5, time.Minute),
	}
}

// Register mounts the routes on the given mux. Caller wraps everything
// with the RequireUser middleware before reaching here.
func (h *Links) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/links/codes", h.handleCreateCode)
	mux.HandleFunc("GET /api/v1/links/codes/{code}", h.handlePollCode)
	mux.HandleFunc("GET /api/v1/links", h.handleListLinks)
	mux.HandleFunc("DELETE /api/v1/links/{id}", h.handleDeleteLink)
}

// RegisterMessages mounts the global cross-link message endpoint. It lives on
// its own mux because /api/v1/messages is outside the /api/v1/links prefix the
// Register routes share. Caller wraps it with RequireUser.
func (h *Links) RegisterMessages(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/messages", h.handleSearchMessages)
}

// ============================================================================
// POST /api/v1/links/codes
// ============================================================================

type createCodeRequest struct {
	APIKey           string `json:"apiKey"`
	APIKeyIDHint     string `json:"apiKeyIdHint,omitempty"`
	ExpiresInSeconds int    `json:"expiresInSeconds,omitempty"`
}

type createCodeResponse struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (h *Links) handleCreateCode(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r.Context())
	tenantID := middleware.TenantID(r.Context())
	if userID == uuid.Nil || tenantID == uuid.Nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}

	if !h.limiter.allow(userID) {
		writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	var req createCodeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(req.APIKey) == "" {
		writeError(w, http.StatusBadRequest, "apiKey is required")
		return
	}

	if h.ProbeKey != nil {
		if perr := h.ProbeKey(r.Context(), strings.TrimSpace(req.APIKey)); perr != nil {
			status, code, msg := keyProbeAnswer(perr)
			writeJSON(w, status, map[string]string{"error": msg, "code": code})
			return
		}
	}

	var hint *uuid.UUID
	if req.APIKeyIDHint != "" {
		parsed, err := uuid.Parse(req.APIKeyIDHint)
		if err != nil {
			writeError(w, http.StatusBadRequest, "apiKeyIdHint must be a UUID")
			return
		}
		hint = &parsed
	}

	expiresIn := time.Duration(req.ExpiresInSeconds) * time.Second
	code, expiresAt, err := h.linker.CreateCode(r.Context(), tenantID, userID, req.APIKey, hint, expiresIn)
	if err != nil {
		if errors.Is(err, linker.ErrEmptyAPIKey) {
			writeError(w, http.StatusBadRequest, "apiKey is required")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to mint code")
		return
	}

	writeJSON(w, http.StatusCreated, createCodeResponse{Code: code, ExpiresAt: expiresAt})
}

// ============================================================================
// GET /api/v1/links/codes/:code
// ============================================================================

type pollCodeResponse struct {
	Status string     `json:"status"`
	LinkID *uuid.UUID `json:"linkId,omitempty"`
}

func (h *Links) handlePollCode(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r.Context())
	tenantID := middleware.TenantID(r.Context())
	if userID == uuid.Nil || tenantID == uuid.Nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}

	code := r.PathValue("code")
	status, linkID, err := h.linker.PollCode(r.Context(), tenantID, userID, code)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to poll code")
		return
	}

	switch status {
	case linker.StatusPending, linker.StatusCompleted:
		writeJSON(w, http.StatusOK, pollCodeResponse{Status: string(status), LinkID: linkID})
	case linker.StatusExpired:
		writeJSON(w, http.StatusGone, pollCodeResponse{Status: string(status)})
	default:
		writeError(w, http.StatusNotFound, "unknown code")
	}
}

// ============================================================================
// GET /api/v1/links
// ============================================================================

type linkSummary struct {
	ID             uuid.UUID  `json:"id"`
	Provider       string     `json:"provider"`
	ProviderUserID string     `json:"providerUserId"`
	IsActive       bool       `json:"isActive"`
	LastUsedAt     *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
}

func (h *Links) handleListLinks(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r.Context())
	tenantID := middleware.TenantID(r.Context())
	if userID == uuid.Nil || tenantID == uuid.Nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}

	links, err := h.store.ListActiveLinksByMosesUser(r.Context(), tenantID, userID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list links")
		return
	}
	out := make([]linkSummary, 0, len(links))
	for _, l := range links {
		out = append(out, linkSummary{
			ID:             l.ID,
			Provider:       l.Provider,
			ProviderUserID: l.ProviderUserID,
			IsActive:       l.IsActive,
			LastUsedAt:     l.LastUsedAt,
			CreatedAt:      l.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// ============================================================================
// DELETE /api/v1/links/:id
// ============================================================================

func (h *Links) handleDeleteLink(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r.Context())
	tenantID := middleware.TenantID(r.Context())
	if userID == uuid.Nil || tenantID == uuid.Nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}

	idStr := r.PathValue("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	if err := h.linker.Unlink(r.Context(), tenantID, userID, id); err != nil {
		if errors.Is(err, linker.ErrLinkNotFound) {
			writeError(w, http.StatusNotFound, "link not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to unlink")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ============================================================================
// GET /api/v1/messages   (optionally scoped with ?link_id=)
// ============================================================================

// keyProbeAnswer maps the platform's answer about a pasted key to what the
// person is told. A refused key is the person's to fix; an unavailable or
// restarting platform is not their fault and is not called a bad key.
func keyProbeAnswer(err error) (status int, code, msg string) {
	switch {
	case err == nil:
		return 0, "", ""
	case errors.Is(err, mosesclient.ErrUnauthorized):
		return http.StatusBadRequest, "key_rejected",
			"Moses did not accept that key. Copy it again from Moses, Settings, API keys (it is shown once, when you create it), and check it has not expired or been revoked."
	case errors.Is(err, mosesclient.ErrForbidden):
		return http.StatusBadRequest, "key_cannot_chat",
			"That key cannot use chat. Create a new key with the profile moses-manager-full in Moses, Settings, API keys."
	case errors.Is(err, mosesclient.ErrServerRestarting):
		return http.StatusServiceUnavailable, "moses_updating",
			"Moses is restarting for an update. Try again in a minute."
	default:
		return http.StatusBadGateway, "moses_unavailable",
			"Moses did not answer just now, so the key could not be checked. Try again in a moment."
	}
}

const (
	defaultMessageLimit = 100
	maxMessageLimit     = 200
)

// messageDTO is the user-facing message shape. Field names mirror the
// frontend Message interface in bot-api.ts (camelCase) — this endpoint's
// contract is owned by the in-app Messages page, not the workspace-tool
// surface in push.go (which has its own snake_case shape).
type messageDTO struct {
	ID         uuid.UUID       `json:"id"`
	LinkID     uuid.UUID       `json:"linkId"`
	Direction  string          `json:"direction"`
	Text       string          `json:"text"`
	OccurredAt time.Time       `json:"occurredAt"`
	Error      *string         `json:"error,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
}

type messagesEnvelope struct {
	Messages []messageDTO `json:"messages"`
}

func toMessageDTOs(msgs []db.ChatRelayMessage) []messageDTO {
	out := make([]messageDTO, 0, len(msgs))
	for _, m := range msgs {
		dto := messageDTO{
			ID:         m.ID,
			LinkID:     m.LinkID,
			Direction:  m.Direction,
			Text:       m.Text,
			OccurredAt: m.OccurredAt,
			Error:      m.Error,
		}
		if len(m.Metadata) > 0 {
			dto.Metadata = json.RawMessage(m.Metadata)
		}
		out = append(out, dto)
	}
	return out
}

// parseLimit reads ?limit, clamps to [1, maxMessageLimit], and falls back to
// defaultMessageLimit on absence or a malformed value.
func parseLimit(r *http.Request) int {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return defaultMessageLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return defaultMessageLimit
	}
	if n > maxMessageLimit {
		return maxMessageLimit
	}
	return n
}

// ownedLink resolves a link the caller is allowed to read. The link must
// belong to the caller's tenant AND to the caller themselves — a tenant
// member must not read another member's relayed messages. A missing link
// and a foreign-owned link both surface as 404 so existence is not leaked.
// Returns false when a response has already been written.
func (h *Links) ownedLink(w http.ResponseWriter, r *http.Request, tenantID, userID, linkID uuid.UUID) (*db.ChatRelayLink, bool) {
	link, err := h.store.GetLinkByID(r.Context(), tenantID, linkID)
	if err != nil {
		if db.IsNoRows(err) {
			writeError(w, http.StatusNotFound, "link not found")
			return nil, false
		}
		writeError(w, http.StatusInternalServerError, "failed to load link")
		return nil, false
	}
	if link.MosesUserID != userID {
		writeError(w, http.StatusNotFound, "link not found")
		return nil, false
	}
	return link, true
}

// handleSearchMessages serves GET /api/v1/messages — messages across every
// link the caller owns, or scoped to one link via ?link_id (the per-link
// history view uses that form). Filtering by direction / free-text is
// applied client-side today (see bot-api.ts).
func (h *Links) handleSearchMessages(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r.Context())
	tenantID := middleware.TenantID(r.Context())
	if userID == uuid.Nil || tenantID == uuid.Nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	limit := parseLimit(r)

	if raw := r.URL.Query().Get("link_id"); raw != "" {
		linkID, err := uuid.Parse(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "link_id must be a UUID")
			return
		}
		if _, ok := h.ownedLink(w, r, tenantID, userID, linkID); !ok {
			return
		}
		msgs, err := h.store.ListRecentByLink(r.Context(), linkID, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list messages")
			return
		}
		writeJSON(w, http.StatusOK, messagesEnvelope{Messages: toMessageDTOs(msgs)})
		return
	}

	msgs, err := h.store.ListRecentByMosesUser(r.Context(), tenantID, userID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list messages")
		return
	}
	writeJSON(w, http.StatusOK, messagesEnvelope{Messages: toMessageDTOs(msgs)})
}

// ============================================================================
// helpers
// ============================================================================

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// ============================================================================
// rateLimiter — per-user token bucket. Tiny enough to inline.
// ============================================================================

type rateLimiter struct {
	mu      sync.Mutex
	buckets map[uuid.UUID]*rlBucket
	limit   int
	window  time.Duration
}

type rlBucket struct {
	count       int
	windowStart time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		buckets: make(map[uuid.UUID]*rlBucket),
		limit:   limit,
		window:  window,
	}
}

func (r *rateLimiter) allow(userID uuid.UUID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	b, ok := r.buckets[userID]
	if !ok || now.Sub(b.windowStart) > r.window {
		r.buckets[userID] = &rlBucket{count: 1, windowStart: now}
		return true
	}
	if b.count >= r.limit {
		return false
	}
	b.count++
	return true
}
