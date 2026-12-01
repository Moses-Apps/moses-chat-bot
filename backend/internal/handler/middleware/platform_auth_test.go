package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func serve(t *testing.T, key, auth string) int {
	t.Helper()
	h := RequirePlatformAPIKey(key)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/workspace/links", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestDevBypassIsIgnoredOnADeployedPod(t *testing.T) {
	t.Setenv("BOT_PLATFORM_AUTH_DISABLED", "true")
	t.Setenv("MOSES_DEPLOYED", "1")
	if got := serve(t, "platform-key", ""); got != http.StatusUnauthorized {
		t.Fatalf("a deployed pod must keep the bearer gate even if the dev flag is set, got %d", got)
	}
	if got := serve(t, "", ""); got != http.StatusServiceUnavailable {
		t.Fatalf("a deployed pod without the platform key must fail closed, got %d", got)
	}
	if got := serve(t, "platform-key", "Bearer platform-key"); got != http.StatusNoContent {
		t.Fatalf("the right bearer still works, got %d", got)
	}
}

func TestDevBypassStillWorksOnALaptop(t *testing.T) {
	t.Setenv("BOT_PLATFORM_AUTH_DISABLED", "true")
	t.Setenv("MOSES_DEPLOYED", "")
	if got := serve(t, "", ""); got != http.StatusNoContent {
		t.Fatalf("local dev bypass should still work off-cluster, got %d", got)
	}
}
