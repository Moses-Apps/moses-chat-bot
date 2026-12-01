package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

const (
	testUser   = "11111111-1111-4111-8111-111111111111"
	testTenant = "22222222-2222-4222-8222-222222222222"
	otherTen   = "33333333-3333-4333-8333-333333333333"
)

type seen struct {
	called bool
	user   uuid.UUID
	tenant uuid.UUID
	role   string
	admin  bool
}

func run(t *testing.T, cfg ViewerConfig, h map[string]string) (*httptest.ResponseRecorder, *seen) {
	t.Helper()
	s := &seen{}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.called = true
		s.user = UserID(r.Context())
		s.tenant = TenantID(r.Context())
		s.role = Role(r.Context())
		s.admin = IsAdmin(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	RequireViewer(cfg)(next).ServeHTTP(rec, req)
	return rec, s
}

func identity() map[string]string {
	return map[string]string{"X-Moses-User-ID": testUser, "X-Moses-Tenant-ID": testTenant}
}

func TestRequireViewer_AcceptsGatewayIdentity(t *testing.T) {
	h := identity()
	h["X-Moses-App-Role"] = "admin"
	rec, s := run(t, ViewerConfig{TenantID: uuid.MustParse(testTenant)}, h)
	if rec.Code != http.StatusNoContent || !s.called {
		t.Fatalf("want pass-through, got %d", rec.Code)
	}
	if s.user.String() != testUser || s.tenant.String() != testTenant || s.role != "admin" || !s.admin {
		t.Fatalf("identity not stamped: %+v", s)
	}
}

func TestRequireViewer_NoIdentityFailsClosed(t *testing.T) {
	for name, h := range map[string]map[string]string{
		"nothing":        {},
		"no tenant":      {"X-Moses-User-ID": testUser},
		"no user":        {"X-Moses-Tenant-ID": testTenant},
		"bad user":       {"X-Moses-User-ID": "nope", "X-Moses-Tenant-ID": testTenant},
		"nil user":       {"X-Moses-User-ID": uuid.Nil.String(), "X-Moses-Tenant-ID": testTenant},
		"cookie only":    {"Cookie": "access_token=abc"},
		"bearer only":    {"Authorization": "Bearer abc"},
		"legacy headers": {"X-User-ID": testUser, "X-Tenant-ID": testTenant},
	} {
		rec, s := run(t, ViewerConfig{}, h)
		if rec.Code != http.StatusUnauthorized || s.called {
			t.Errorf("%s: want 401 and no handler, got %d called=%v", name, rec.Code, s.called)
		}
	}
}

func TestRequireViewer_RefusesAgentMarkedCalls(t *testing.T) {
	for _, marker := range []string{
		"X-Moses-MCP-Source", "X-Moses-Tool-ID", "X-Moses-API-Key-ID", "X-Moses-Gateway-Auth", "X-Moses-Roles",
	} {
		h := identity()
		h[marker] = "x"
		rec, s := run(t, ViewerConfig{}, h)
		if rec.Code != http.StatusForbidden || s.called {
			t.Errorf("%s: want 403 agent_forbidden, got %d", marker, rec.Code)
		}
	}
}

func TestRequireViewer_PinnedTenantMustMatch(t *testing.T) {
	h := identity()
	h["X-Moses-Tenant-ID"] = otherTen
	rec, s := run(t, ViewerConfig{TenantID: uuid.MustParse(testTenant)}, h)
	if rec.Code != http.StatusForbidden || s.called {
		t.Fatalf("foreign tenant must be refused, got %d", rec.Code)
	}
}

func TestRequireViewer_IgnoresClientChosenTenantHeader(t *testing.T) {
	h := identity()
	h["X-Tenant-ID"] = otherTen
	_, s := run(t, ViewerConfig{}, h)
	if s.tenant.String() != testTenant {
		t.Fatalf("tenant must come only from the gateway header, got %s", s.tenant)
	}
}

func TestRequireViewer_AdminOnlyForConfiguredRole(t *testing.T) {
	for role, want := range map[string]bool{"admin": true, "Admin": true, "none": false, "": false, "operator": false} {
		h := identity()
		if role != "" {
			h["X-Moses-App-Role"] = role
		}
		_, s := run(t, ViewerConfig{}, h)
		if s.admin != want {
			t.Errorf("role %q: admin=%v want %v", role, s.admin, want)
		}
	}
	h := identity()
	h["X-Moses-App-Role"] = "owner"
	_, s := run(t, ViewerConfig{AdminRole: "owner"}, h)
	if !s.admin {
		t.Errorf("configured admin role not honoured")
	}
}

func TestRequireAdmin(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for role, code := range map[string]int{"admin": http.StatusNoContent, "none": http.StatusForbidden, "": http.StatusForbidden} {
		h := identity()
		if role != "" {
			h["X-Moses-App-Role"] = role
		}
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		RequireViewer(ViewerConfig{})(RequireAdmin(ok)).ServeHTTP(rec, req)
		if rec.Code != code {
			t.Errorf("role %q: got %d want %d", role, rec.Code, code)
		}
	}
	rec := httptest.NewRecorder()
	RequireAdmin(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("RequireAdmin without RequireViewer must fail closed, got %d", rec.Code)
	}
}
