package handler

import (
	"net/http"
	"testing"

	"moses-chat-bot/backend/internal/mosesclient"
)

func TestKeyProbeAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"ok", nil, 0, ""},
		{"revoked", mosesclient.ErrUnauthorized, http.StatusBadRequest, "key_rejected"},
		{"cannot chat", mosesclient.ErrForbidden, http.StatusBadRequest, "key_cannot_chat"},
		{"restarting", mosesclient.NewServerRestartingError(true, 5), http.StatusServiceUnavailable, "moses_updating"},
		{"unavailable", mosesclient.ErrServerError, http.StatusBadGateway, "moses_unavailable"},
	} {
		status, code, msg := keyProbeAnswer(tc.err)
		if status != tc.status || code != tc.code {
			t.Errorf("%s: got %d %q, want %d %q", tc.name, status, code, tc.status, tc.code)
		}
		if tc.err != nil && msg == "" {
			t.Errorf("%s: the person must be told what to do", tc.name)
		}
	}
}
