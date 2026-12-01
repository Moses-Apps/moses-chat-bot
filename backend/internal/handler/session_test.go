package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"moses-chat-bot/backend/internal/handler/middleware"
)

func TestSession_ReportsViewerAndAdminFromGatewayIdentity(t *testing.T) {
	user, tenant := uuid.New(), uuid.New()
	for role, wantAdmin := range map[string]bool{"admin": true, "none": false} {
		fake := &fakeAuthValidator{userID: user, tenantID: tenant, role: "x"}
		if role == "admin" {
			fake.role = "TenantAdmin"
		}
		h := fake.gateway(middleware.RequireViewer(middleware.ViewerConfig{})(http.HandlerFunc(HandleSession)))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/session", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("role %s: got %d", role, rec.Code)
		}
		var out struct {
			UserID  string `json:"userId"`
			IsAdmin bool   `json:"isAdmin"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.UserID != user.String() || out.IsAdmin != wantAdmin {
			t.Errorf("role %s: %+v", role, out)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("session answer must not be cached")
		}
	}
}
