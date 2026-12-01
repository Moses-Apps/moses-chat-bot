package handler

import (
	"net/http"

	"moses-chat-bot/backend/internal/handler/middleware"
)

// HandleSession tells the admin UI who is looking, from the identity the app
// gateway delivered (RequireViewer). The browser cannot ask the Moses API: the
// app lives on its own origin with no Moses session.
func HandleSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"userId":   middleware.UserID(r.Context()).String(),
		"tenantId": middleware.TenantID(r.Context()).String(),
		"isAdmin":  middleware.IsAdmin(r.Context()),
	})
}
