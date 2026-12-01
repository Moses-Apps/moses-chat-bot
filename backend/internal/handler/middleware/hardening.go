package middleware

import (
	"net/http"
	"os"
	"strconv"
)

// RejectCrossSite refuses state-changing requests the browser itself marks as
// coming from another site (Sec-Fetch-Site cross-site / same-site). The app is
// served from the apps origin where sibling apps and other sites share the
// viewer's cookies; this is the app's own CSRF defence. Server-to-server calls
// (Telegram, the platform proxy) send no Sec-Fetch-Site and pass.
func RejectCrossSite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			switch r.Header.Get("Sec-Fetch-Site") {
			case "", "same-origin", "none":
			default:
				writeJSONError(w, http.StatusForbidden, "cross_site_blocked", "cross-site requests are not allowed")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// LimitRequestBody caps every request body at MOSES_MAX_BODY_BYTES (default
// 1 MiB), the same value the frontend proxy enforces.
func LimitRequestBody(next http.Handler) http.Handler {
	limit := int64(1 << 20)
	if n, err := strconv.ParseInt(os.Getenv("MOSES_MAX_BODY_BYTES"), 10, 64); err == nil && n > 0 {
		limit = n
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > limit {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}
