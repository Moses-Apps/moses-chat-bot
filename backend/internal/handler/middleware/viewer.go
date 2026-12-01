// Package middleware holds the stdlib-http middleware shared by the bot's
// handlers.
//
// Who is calling is decided from the identity the Moses app gateway puts on a
// browser request, never from anything the browser sends. The app runs on the
// apps origin, where there is no Moses session cookie by design, so the old
// "forward the cookie to /auth/me" check could never succeed there.
//
// The gateway removes the whole X-Moses-* family from browser traffic and then
// sets exactly four headers on an allowed request: X-Moses-User-ID (the viewer),
// X-Moses-Tenant-ID (the app's tenant), X-Moses-App-Role (a role granted for
// this app, or "none") and X-Moses-Viewer-Assertion. The workspace-tool proxy
// (agents) calls the Service in-cluster and marks its calls with
// X-Moses-MCP-Source / Tool-ID / API-Key-ID (+ Gateway-Auth / Roles); those
// markers never appear on browser traffic, so a request that carries one is an
// agent call and is refused on every person-facing route.
//
// Known platform gap: any pod that can reach this Service can still send these
// headers itself, because the app has no key to verify the gateway's signature.
// The README states this residual risk.
package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// ContextKey is the typed key used to stamp identity into request context.
type ContextKey string

const (
	UserIDKey   ContextKey = "moses_user_id"
	TenantIDKey ContextKey = "tenant_id"
	RoleKey     ContextKey = "app_role"
	AdminKey    ContextKey = "is_admin"
)

// DefaultAdminRole is the app role (declared in moses-app.config.json
// access.roles and granted in the app access panel) that may configure the bot.
const DefaultAdminRole = "admin"

// agentMarkerHeaders are set only by the in-cluster workspace-tool proxy.
var agentMarkerHeaders = []string{
	"X-Moses-MCP-Source",
	"X-Moses-Tool-ID",
	"X-Moses-API-Key-ID",
	"X-Moses-Gateway-Auth",
	"X-Moses-Roles",
}

// ViewerConfig configures RequireViewer.
type ViewerConfig struct {
	// TenantID pins the pod's own tenant (MOSES_TENANT_ID). Zero = not pinned.
	TenantID uuid.UUID
	// AdminRole is the app role that counts as bot administrator.
	AdminRole string
}

// RequireViewer admits a person the gateway identified and stamps UserID,
// TenantID and the app role into the request context. It fails closed.
func RequireViewer(cfg ViewerConfig) func(http.Handler) http.Handler {
	adminRole := strings.ToLower(strings.TrimSpace(cfg.AdminRole))
	if adminRole == "" {
		adminRole = DefaultAdminRole
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if HasAgentMarker(r) {
				writeJSONError(w, http.StatusForbidden, "agent_forbidden", "this route is for people, not agents")
				return
			}
			userID, err := uuid.Parse(strings.TrimSpace(r.Header.Get("X-Moses-User-ID")))
			if err != nil || userID == uuid.Nil {
				writeJSONError(w, http.StatusUnauthorized, "unauthenticated", "missing viewer identity")
				return
			}
			tenantID, err := uuid.Parse(strings.TrimSpace(r.Header.Get("X-Moses-Tenant-ID")))
			if err != nil || tenantID == uuid.Nil {
				writeJSONError(w, http.StatusUnauthorized, "unauthenticated", "missing tenant identity")
				return
			}
			if cfg.TenantID != uuid.Nil && tenantID != cfg.TenantID {
				writeJSONError(w, http.StatusForbidden, "tenant_mismatch", "request is for another workspace")
				return
			}
			role := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Moses-App-Role")))
			if role == "none" {
				role = ""
			}
			ctx := context.WithValue(r.Context(), UserIDKey, userID)
			ctx = context.WithValue(ctx, TenantIDKey, tenantID)
			ctx = context.WithValue(ctx, RoleKey, role)
			ctx = context.WithValue(ctx, AdminKey, role != "" && role == adminRole)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// HasAgentMarker reports whether the request carries a header only the
// workspace-tool proxy sets.
func HasAgentMarker(r *http.Request) bool {
	for _, h := range agentMarkerHeaders {
		if len(r.Header.Values(h)) > 0 {
			return true
		}
	}
	return false
}

// RequireAdmin gates a handler to bot administrators. It MUST run after
// RequireViewer and fails closed when it did not.
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if UserID(r.Context()) == uuid.Nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthenticated", "unauthenticated")
			return
		}
		if !IsAdmin(r.Context()) {
			writeJSONError(w, http.StatusForbidden, "admin_role_required",
				"ask a workspace administrator to grant you the admin role for this app")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// UserID returns the viewer stamped by RequireViewer (uuid.Nil if absent).
func UserID(ctx context.Context) uuid.UUID {
	v, _ := ctx.Value(UserIDKey).(uuid.UUID)
	return v
}

// TenantID returns the tenant stamped by RequireViewer (uuid.Nil if absent).
func TenantID(ctx context.Context) uuid.UUID {
	v, _ := ctx.Value(TenantIDKey).(uuid.UUID)
	return v
}

// Role returns the app role stamped by RequireViewer ("" when none).
func Role(ctx context.Context) string {
	v, _ := ctx.Value(RoleKey).(string)
	return v
}

// IsAdmin reports whether the viewer holds the bot administrator role.
func IsAdmin(ctx context.Context) bool {
	v, _ := ctx.Value(AdminKey).(bool)
	return v
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
}
