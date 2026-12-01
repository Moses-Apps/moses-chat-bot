package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			buf := make([]byte, 4096)
			for {
				if _, err := r.Body.Read(buf); err != nil {
					if strings.Contains(err.Error(), "too large") {
						http.Error(w, "too large", http.StatusRequestEntityTooLarge)
						return
					}
					break
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func TestRejectCrossSite(t *testing.T) {
	for _, tc := range []struct {
		method, site string
		want         int
	}{
		{"POST", "", http.StatusNoContent},            // server-to-server (Telegram, platform proxy)
		{"POST", "same-origin", http.StatusNoContent}, // the app's own page
		{"POST", "none", http.StatusNoContent},
		{"POST", "cross-site", http.StatusForbidden},
		{"DELETE", "same-site", http.StatusForbidden}, // a sibling app on the apps origin
		{"PATCH", "cross-site", http.StatusForbidden},
		{"GET", "cross-site", http.StatusNoContent}, // safe methods are not state changes
	} {
		req := httptest.NewRequest(tc.method, "/x", nil)
		if tc.site != "" {
			req.Header.Set("Sec-Fetch-Site", tc.site)
		}
		rec := httptest.NewRecorder()
		RejectCrossSite(okHandler()).ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %q: got %d want %d", tc.method, tc.site, rec.Code, tc.want)
		}
	}
}

func TestLimitRequestBody(t *testing.T) {
	t.Setenv("MOSES_MAX_BODY_BYTES", "10")
	h := LimitRequestBody(okHandler())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/x", strings.NewReader("12345678901234567890")))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body: got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/x", strings.NewReader("123")))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("small body: got %d", rec.Code)
	}
}
