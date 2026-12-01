package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A failed request puts the request URL into the Go error, and the Bot API URL
// carries the bot token (/bot<token>/method). Errors are logged by the poll
// loop, so the token must never survive in the error text.
func TestAPIClient_TransportErrorsDoNotLeakTheBotToken(t *testing.T) {
	const token = "123456:FAKE-TOKEN-FOR-TEST"
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // connection refused

	c := NewAPIClient(token, nil)
	c.baseURL = url

	_, err := c.GetMe(context.Background())
	if err == nil {
		t.Fatal("expected a transport error")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "FAKE-TOKEN") {
		t.Fatalf("bot token leaked into error text: %v", err)
	}
	if !strings.Contains(err.Error(), "getMe") {
		t.Fatalf("error should still name the method: %v", err)
	}
}
